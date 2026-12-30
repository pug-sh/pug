// Package notes runs the pass behind `pug cron notes`, which writes chart
// notes about a project's own traffic, such as a referrer that brought far
// more visitors than usual. Each kind of note is a source with its own
// switch. A source switched off reads and judges as it would on, and logs
// each note it would write. docs/architecture/notes-pass.md has the rules.
package notes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/core/releases"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// Config holds a switch for each source.
type Config struct {
	TrafficSources   bool `env:"PUG_TRAFFIC_SOURCE_NOTES_ENABLED,default=false"`
	TrafficGaps      bool `env:"PUG_TRAFFIC_GAP_NOTES_ENABLED,default=false"`
	Milestones       bool `env:"PUG_MILESTONE_NOTES_ENABLED,default=false"`
	PageLaunches     bool `env:"PUG_PAGE_LAUNCH_NOTES_ENABLED,default=false"`
	ContentLaunches  bool `env:"PUG_CONTENT_LAUNCH_NOTES_ENABLED,default=false"`
	CookielessShifts bool `env:"PUG_COOKIELESS_SHIFT_NOTES_ENABLED,default=false"`
	Releases         bool `env:"PUG_RELEASE_NOTES_ENABLED,default=false"`
}

// Project is a live project, as the sources judge it.
type Project struct {
	ID string
	// Loc is its reporting zone: UTC for "" and for a zone this server can't
	// load.
	Loc *time.Location
	// Created is when it was created.
	Created time.Time
}

// Result counts what a source did. With its switch off, Written and Extended
// count what it would have written.
type Result struct{ Candidates, Written, Extended, Skipped int }

// source is a part of the pass, which writes one kind of note.
type source struct {
	// name is its log line's and Pass's key: "traffic_source", "traffic_gap",
	// "milestone", "page_launch", "cookieless_shift", "release", "content_launch" or
	// "older_traffic_source".
	name    string
	on      bool // its switch
	repairs bool // it mends notes that older passes wrote, which only a pass does
	run     func(ctx context.Context, projects []Project, now time.Time) (Result, error)
}

// passEvery is how often a pass runs. The CronJob's schedule and the scheduler's table
// (internal/app/scheduler/jobs.go) must match it.
const passEvery = 5 * time.Minute

// Service runs notes passes.
type Service struct {
	ch       *chdb.Conn
	read     *dbread.Queries
	notes    *coreannotations.Service
	goals    *goals.Service
	releases releaseReader
	cfg      Config
	sources  []source
	// places is how many traffic source notes a project gets for a day: sourceMaxPerProject, or fewer in a test.
	places int
	// build is the 30-minute rollup's build the running pass reads, by its id, and
	// past whether that pass is a look at a past day. Pass and Look set both, so a
	// Service runs one of them at a time.
	build string
	past  bool
}

func NewService(ch *chdb.Conn, pg *pgxpool.Pool, notes *coreannotations.Service, cfg Config) *Service {
	s := &Service{
		ch:       ch,
		read:     dbread.New(pg),
		notes:    notes,
		goals:    goals.NewService(pg, nil),
		releases: releases.NewService(ch, pg),
		cfg:      cfg,
		places:   sourceMaxPerProject,
	}
	s.sources = []source{
		{name: "traffic_source", on: cfg.TrafficSources, run: s.trafficSources},
		{name: "traffic_gap", on: cfg.TrafficGaps, run: s.trafficGaps},
		{name: "milestone", on: cfg.Milestones, run: s.milestones},
		{name: "page_launch", on: cfg.PageLaunches, run: s.pageLaunches},
		{name: "cookieless_shift", on: cfg.CookielessShifts, run: s.cookielessShifts},
		{name: "release", on: cfg.Releases, run: s.newVersions},
		// Behind the others that write new notes, since its reads are the heaviest, also with its switch off.
		{name: "content_launch", on: cfg.ContentLaunches, run: s.contentLaunches},
		// Last, so its reads can't keep any source from a new note.
		{name: "older_traffic_source", on: cfg.TrafficSources, repairs: true, run: s.olderSources},
	}
	return s
}

// Pass runs each source over the live projects, once the 30-minute rollup the
// sources read is built. A source that fails has logged and recorded its
// failure, and the next one still runs; Pass returns every failure. Its
// results are keyed by source name. A pass that is cut short leaves out the
// projects it didn't get to, so each pass starts at another one.
func (s *Service) Pass(ctx context.Context, now time.Time) (map[string]Result, error) {
	build, err := s.rollupBuild(ctx)
	if err != nil {
		return nil, failed(ctx, "look up the 30-minute rollup", err)
	}
	if build == "" {
		slog.WarnContext(ctx, "the 30-minute rollup is not built, so the notes pass judges nothing until pug migrate builds it, or pug clickhouse rebuild-rollup --truncate after a rebuild that was cut short")
		return map[string]Result{}, nil
	}
	s.build, s.past = build, false
	projects, err := s.projects(ctx)
	if err != nil {
		return nil, failed(ctx, "list projects", err)
	}
	if len(projects) > 0 {
		first := int(now.Unix()/int64(passEvery/time.Second)) % len(projects)
		projects = slices.Concat(projects[first:], projects[:first])
	}

	results := make(map[string]Result, len(s.sources))
	var errs []error
	for _, src := range s.sources {
		res, err := src.run(ctx, projects, now)
		results[src.name] = res
		if err != nil {
			errs = append(errs, err)
		}
		slog.InfoContext(ctx, "notes pass", slog.String("source", src.name), slog.Bool("enabled", src.on),
			slog.Int("candidates", res.Candidates), slog.Int("written", res.Written),
			slog.Int("extended", res.Extended), slog.Int("skipped", res.Skipped), slog.Bool("failed", err != nil))
	}
	return results, errors.Join(errs...)
}

// Look runs the sources over p alone, as a pass at now would have. now can lie in
// the past, and p.Created can be another time than the project's own: a demo's
// history is written at once, and is older than its project. Its caller looks at
// the days in their order, since a look at an earlier day would write over what one
// at a later day counted. Only new content is never found in such a history, since
// that source counts no event that arrived after the day it judges. A source that
// fails has logged and recorded its failure, and the next one still runs. Look also
// fails, where Pass only warns, when the 30-minute rollup isn't built or a rebuild
// of it began meanwhile, since no later pass looks at a past day.
func (s *Service) Look(ctx context.Context, p Project, now time.Time) error {
	build, err := s.rollupBuild(ctx)
	if err == nil && build == "" {
		err = errors.New("it is not built")
	}
	if err != nil {
		return failed(ctx, "look up the 30-minute rollup", err)
	}
	s.build, s.past = build, true
	var errs []error
	for _, src := range s.sources {
		if src.repairs {
			continue
		}
		_, err := src.run(ctx, []Project{p}, now)
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	// A source may have found nothing in a table that was filled only in part.
	after, err := s.rollupBuild(ctx)
	if err == nil && after != build {
		err = errors.New("a rebuild of it began meanwhile")
	}
	if err != nil {
		return failed(ctx, "look up the 30-minute rollup", err)
	}
	return nil
}

// rollupBuild returns the id of the 30-minute rollup's finished build, or ""
// when it has none.
func (s *Service) rollupBuild(ctx context.Context) (string, error) {
	query, args, err := rollup30m.BuildIDQuery().Build()
	if err != nil {
		return "", err
	}
	var id string
	if err := s.ch.QueryRow(ctx, query, args...).Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// rebuilt reports whether a rebuild of the 30-minute rollup has begun since the
// pass did, finished or not, and then warns with attrs: what the pass read may be
// counts of an emptied table, or of one filled only in part.
func (s *Service) rebuilt(ctx context.Context, attrs ...any) (bool, error) {
	build, err := s.rollupBuild(ctx)
	if err != nil {
		return false, failed(ctx, "look up the 30-minute rollup", err, attrs...)
	}
	if build == s.build {
		return false, nil
	}
	slog.WarnContext(ctx, "a rebuild of the 30-minute rollup began during the pass, so a pass after it judges this again", attrs...)
	return true, nil
}

// projects reads the live projects, each in its reporting zone and with when it
// was created. A zone this server can't load is UTC, with a warning.
func (s *Service) projects(ctx context.Context) ([]Project, error) {
	rows, err := s.read.ListLiveProjectTimezones(ctx)
	if err != nil {
		return nil, err
	}
	projects := make([]Project, 0, len(rows))
	for _, r := range rows {
		loc, err := tzx.Load(r.ReportingTimezone)
		if err != nil {
			slog.WarnContext(ctx, "a project's reporting zone doesn't load here, so the notes pass judges it in UTC",
				slog.String("project_id", r.ID), slogx.Error(err))
			loc = time.UTC
		}
		projects = append(projects, Project{ID: r.ID, Loc: loc, Created: r.CreateTime.Time})
	}
	return projects, nil
}

// minSpan is the shortest span annotations_span_length lets a note other than
// a burst note have.
const minSpan = time.Minute

// note writes w when on, and logs it either way by project, origin, span and
// the digest of its group key, never the key: a key can hold what a client sent,
// such as a referrer domain, and a log is out of reach of any erasure. It
// counts the write in res: when on, as the writer answers, and off, as extended
// when the caller found a live note of w's key, w.Live. A project deleted since
// the pass read it is a skip. So is a write that another got ahead of since the
// pass read the notes, for w's key or in w.OnlyIn: the next pass reads them again.
// So is a new note under minSpan, whose first half hour has only begun: the next
// pass writes it. And so is every note once a rebuild of the rollup has begun.
func (s *Service) note(ctx context.Context, on bool, w coreannotations.PugNoteWrite, res *Result) error {
	extending := w.Live != nil
	attrs := []any{
		slog.String("project_id", w.ProjectID),
		slog.String("origin", w.Origin.String()),
		slog.String("group_key_digest", keyDigest(w.GroupKey)),
		slog.Time("start_time", w.Span.Start),
		slog.Time("end_time", w.Span.End),
		slog.Bool("enabled", on),
	}
	if !extending && w.Span.End.Sub(w.Span.Start) < minSpan {
		res.Skipped++
		slog.InfoContext(ctx, "the note would span under a minute, so the next pass writes it", attrs...)
		return nil
	}
	rebuilt, err := s.rebuilt(ctx, attrs...)
	if err != nil {
		return err
	}
	if rebuilt {
		res.Skipped++
		return nil
	}
	if on {
		id, extended, err := s.notes.WritePugNote(ctx, w)
		if errors.Is(err, coreannotations.ErrUnknownProject) {
			res.Skipped++
			slog.InfoContext(ctx, "the project is gone, so pug wrote no note", attrs...)
			return nil
		}
		if errors.Is(err, coreannotations.ErrChanged) {
			res.Skipped++
			slog.InfoContext(ctx, "the project's notes changed since the pass read them, so the next pass looks again", attrs...)
			return nil
		}
		if err != nil {
			return failed(ctx, "write note", err, attrs...)
		}
		extending = extended
		attrs = append(attrs, slog.String("annotation_id", id))
	}
	if extending {
		res.Extended++
	} else {
		res.Written++
	}
	slog.InfoContext(ctx, "pug note", append(attrs, slog.Bool("extended", extending))...)
	return nil
}

// keyDigest names a group key in logs: the first 12 hex digits of its sha256.
func keyDigest(groupKey string) string {
	sum := sha256.Sum256([]byte(groupKey))
	return hex.EncodeToString(sum[:6])
}

// failed wraps a step's error, then logs and records it.
func failed(ctx context.Context, op string, err error, attrs ...any) error {
	err = fmt.Errorf("notes: %s: %w", op, err)
	slog.ErrorContext(ctx, "notes pass step failed", append(attrs, slogx.Error(err))...)
	telemetry.RecordError(ctx, err)
	return err
}

// cutShort returns errs, a source's failures, with one more when the pass's time
// ran out before the source was done. When it ran out during a step, that step's
// failure says so already, and nothing is added.
func cutShort(ctx context.Context, source string, errs []error) []error {
	err := ctx.Err()
	if err == nil || slices.ContainsFunc(errs, timedOut) {
		return errs
	}
	return append(errs, failed(ctx, "cut "+source+" short", err))
}

// timedOut reports whether err comes of the pass's time running out. The
// ClickHouse driver gives its connection the pass's deadline too, and a read can
// fail of that first, which isn't the context's error.
func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, os.ErrDeadlineExceeded)
}
