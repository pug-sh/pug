package bursts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// Config is the switch on burst notes, and the memory cap on each project's
// baseline scan. Off, a pass reads and judges as it would on, and logs the
// notes it would write.
type Config struct {
	Enabled bool `env:"PUG_BURST_NOTES_ENABLED,default=false"`
	// ScanMaxMemoryUsage is the max_memory_usage, in bytes, of each project's
	// baseline scan. 0 means defaultScanMaxMemory: envconfig decodes a set but
	// empty variable to 0, and that must not lift the cap.
	ScanMaxMemoryUsage uint64 `env:"PUG_BURST_SCAN_MAX_MEMORY_USAGE"`
}

// defaultScanMaxMemory is the scan's cap unless PUG_BURST_SCAN_MAX_MEMORY_USAGE
// sets another: the budget the rollup backfill gives its INSERT. The doc's cost
// section has what the scan took at each size measured.
const defaultScanMaxMemory uint64 = 4 << 30

const (
	// window is how far back a pass looks for new visitors.
	window = 30 * time.Minute
	// liveGap is how long before a pass's window starts a burst note's last
	// new visitor can fall, and the note still be extended. A visitor late in
	// the window can so join a note after a gap of up to window plus liveGap.
	liveGap = 30 * time.Minute
	// NotedWithin is how long after a visitor came the last pass can start that
	// is the first to count them in a note: one who came after a live note's last
	// new visitor, when too few came to extend it, joins it if more come while it
	// is still live.
	NotedWithin = window + liveGap
	// maxSpan is the longest a burst note grows: a note whose window began
	// longer ago isn't extended, and a burst still going after that starts a
	// second note.
	maxSpan = 24 * time.Hour
	// baselineHalfHours is the 7 days of half hours a setup's usual peak and
	// the project's median are read over.
	baselineHalfHours = 336
)

// Service runs burst passes.
type Service struct {
	read  reader
	notes *coreannotations.Service
	cfg   Config
	// hook, when set, runs before a step of the pass on a project: "qualify"
	// before a candidate is qualified, "note" before a new note is written.
	// Tests use it to cut a pass short or race two passes.
	hook func(step, projectID string)
}

func NewService(ch *chdb.Conn, notes *coreannotations.Service, cfg Config) *Service {
	scanMaxMemory := cfg.ScanMaxMemoryUsage
	if scanMaxMemory == 0 {
		scanMaxMemory = defaultScanMaxMemory
	}
	return &Service{read: reader{ch: ch, scanMaxMemory: scanMaxMemory}, notes: notes, cfg: cfg}
}

// PassResult counts what a pass did. With the switch off, Noted and Extended
// count what it would have written.
type PassResult struct{ Candidates, Noted, Extended, Skipped int }

// found is a candidate that still has MinVisitors new visitors, with its live
// burst note, if it has one.
type found struct {
	candidate
	key string
	nv  newVisitors
	// window is how recent a note must be to be live, and live is the note
	// the pass found by it, if any.
	window coreannotations.Live
	live   *coreannotations.BurstNote
}

// Pass looks for bursts of new visitors from one setup over the half hour
// before now, and notes each, or extends the note a recent pass wrote for the
// same setup. A failure on one setup is logged and the pass goes on to the
// next; the pass returns every such failure.
func (s *Service) Pass(ctx context.Context, now time.Time) (PassResult, error) {
	var res PassResult
	from := now.Add(-window)
	cands, err := s.read.candidates(ctx, from, now)
	if err != nil {
		return res, failed(ctx, "read candidates", err)
	}
	res.Candidates = len(cands)
	var projectIDs []string
	seen := make(map[string]bool)
	for _, c := range cands {
		if !seen[c.projectID] {
			seen[c.projectID] = true
			projectIDs = append(projectIDs, c.projectID)
		}
	}
	visitors, err := s.read.projectVisitors(ctx, projectIDs, from, now)
	if err != nil {
		return res, failed(ctx, "read project visitors", err)
	}

	// A project is qualified and judged before the next one is read, so a
	// project with many candidates can't use up the pass's deadline before any
	// project is judged: the projects done by then keep their notes.
	byProject := make(map[string][]candidate, len(projectIDs))
	for _, c := range cands {
		byProject[c.projectID] = append(byProject[c.projectID], c)
	}
	var errs []error
	for _, projectID := range projectIDs {
		fs, qerrs, cut := s.qualify(ctx, byProject[projectID], from, now)
		errs = append(errs, qerrs...)
		if cut != nil {
			return res, errors.Join(append(errs, cut)...)
		}
		if err := ctx.Err(); err != nil {
			return res, errors.Join(append(errs, failed(ctx, "cut short", err))...)
		}
		if err := s.judgeProject(ctx, &res, projectID, fs, visitors[projectID], from, now); err != nil {
			errs = append(errs, err)
		}
	}
	slog.InfoContext(ctx, "burst pass", slog.Bool("enabled", s.cfg.Enabled), slog.Int("candidates", res.Candidates),
		slog.Int("noted", res.Noted), slog.Int("extended", res.Extended), slog.Int("skipped", res.Skipped))
	return res, errors.Join(errs...)
}

// qualify keeps the candidates that still have MinVisitors new visitors, each
// with its live burst note, if it has one. A failure on one candidate is
// logged and returned, and the others go on; cut is set when the pass's
// deadline passed, since every read after it would fail too.
func (s *Service) qualify(ctx context.Context, cands []candidate, from, now time.Time) (fs []found, errs []error, cut error) {
	for _, c := range cands {
		// Else a pass past its deadline reports every candidate left as a failed read.
		if err := ctx.Err(); err != nil {
			return fs, errs, failed(ctx, "cut short", err)
		}
		if s.hook != nil {
			s.hook("qualify", c.projectID)
		}
		nv, err := s.read.newVisitors(ctx, c.projectID, c.setup, from, now)
		if err != nil {
			errs = append(errs, failed(ctx, "read the new visitors of project "+c.projectID, err))
			continue
		}
		if nv.count < MinVisitors {
			continue
		}
		key := c.setup.Key()
		window := coreannotations.Live{EndedAfter: from.Add(-liveGap), NewSinceAfter: now.Add(-maxSpan)}
		live, err := s.notes.LiveBurstNote(ctx, c.projectID, key, window.EndedAfter, window.NewSinceAfter)
		if err != nil {
			errs = append(errs, failed(ctx, "find the live burst note of project "+c.projectID, err))
			continue
		}
		fs = append(fs, found{candidate: c, key: key, nv: nv, window: window, live: live})
	}
	return fs, errs, nil
}

// judgeProject judges one project's setups: one with a live note against the
// baselines stored on it, the others against one baseline scan.
func (s *Service) judgeProject(ctx context.Context, res *PassResult, projectID string, fs []found, projectVisitors int64, from, now time.Time) error {
	var (
		errs []error
		scan []found
	)
	for _, f := range fs {
		if f.live == nil {
			scan = append(scan, f)
			continue
		}
		d := f.live.Details
		if err := s.judge(ctx, res, f, d.GetSetupPeakVisitorCount(), d.GetProjectMedianVisitorCount(), projectVisitors, now); err != nil {
			errs = append(errs, err)
		}
	}
	if len(scan) == 0 {
		return errors.Join(errs...)
	}
	scan, repeated := firstOfEachHash(scan)
	if repeated > 0 {
		res.Skipped += repeated
		slog.WarnContext(ctx, "burst candidates sharing a setup hash skipped", slog.String("project_id", projectID),
			slog.Int("skipped", repeated))
	}
	baseTo := from.Truncate(halfHour)
	baseFrom := baseTo.Add(-baselineHalfHours * halfHour)
	keys := make([]string, len(scan))
	setups := make([]candidate, len(scan))
	for i, f := range scan {
		keys[i], setups[i] = f.key, f.candidate
	}
	skip, err := s.notes.BurstNoteSpans(ctx, projectID, keys, baseFrom, baseTo)
	if err != nil {
		return errors.Join(append(errs, failed(ctx, "list the burst notes of project "+projectID, err))...)
	}
	started := time.Now()
	b, err := s.read.baselines(ctx, projectID, setups, skip, baseFrom, baseTo)
	if err != nil {
		return errors.Join(append(errs, failed(ctx, "read the baselines of project "+projectID, err))...)
	}
	slog.InfoContext(ctx, "burst baselines read", slog.String("project_id", projectID), slog.Int("setups", len(setups)),
		slog.Duration("took", time.Since(started)))
	for _, f := range scan {
		if err := s.judge(ctx, res, f, b.setupPeak[f.key], b.projectMedian, projectVisitors, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// firstOfEachHash keeps the first of the setups in scan that share a hash, and
// counts the others. The baseline scan gives a shared hash's rows to the first
// setup that has it, so a later one would be judged against a peak of none.
// Two of a project's candidates sharing 64 bits is vanishingly rare.
func firstOfEachHash(scan []found) ([]found, int) {
	kept := make([]found, 0, len(scan))
	seen := make(map[uint64]bool, len(scan))
	for _, f := range scan {
		if !seen[f.hash] {
			seen[f.hash] = true
			kept = append(kept, f)
		}
	}
	return kept, len(scan) - len(kept)
}

// judge notes f's burst when its new visitors make one: it extends f's live
// note, or writes a new one.
func (s *Service) judge(ctx context.Context, res *PassResult, f found, peak, median, projectVisitors int64, now time.Time) error {
	if !holds(f.nv.count, peak, projectVisitors, median) {
		return nil
	}
	if f.live != nil {
		return s.extend(ctx, res, f, peak, median, now)
	}
	return s.note(ctx, res, f, peak, median, now)
}

// note writes f's burst a new note, or, when another pass wrote one since this
// pass looked, extends that note instead.
func (s *Service) note(ctx context.Context, res *PassResult, f found, peak, median int64, now time.Time) error {
	d := details(f.setup, f.nv, peak, median)
	span := coreannotations.Span{Start: f.nv.first, End: f.nv.last}
	text := noteText(d, span.End.Sub(span.Start))
	if !s.cfg.Enabled {
		res.Noted++
		slog.InfoContext(ctx, "burst would be noted", burstAttrs(f, d)...)
		return nil
	}
	if s.hook != nil {
		s.hook("note", f.projectID)
	}
	_, live, err := s.notes.CreateBurstNote(ctx, f.projectID, f.key, text, span, f.nv.since, f.window, d)
	if err != nil {
		if errors.Is(err, coreannotations.ErrUnknownProject) {
			res.Skipped++
			slog.WarnContext(ctx, "burst in a project with no row skipped", slog.String("project_id", f.projectID))
			return nil
		}
		return failed(ctx, "note a burst in project "+f.projectID, err)
	}
	if live != nil {
		f.live = live
		return s.extend(ctx, res, f, peak, median, now)
	}
	res.Noted++
	slog.InfoContext(ctx, "burst noted", burstAttrs(f, d)...)
	return nil
}

// extend grows f's live note to take in its new visitors. It counts the
// visitors new since the window that found the burst, as the pass that wrote
// the note did: a visitor whose first event of any kind came before the
// note's first page view is still one of them.
func (s *Service) extend(ctx context.Context, res *PassResult, f found, peak, median int64, now time.Time) error {
	since, err := s.read.newVisitors(ctx, f.projectID, f.setup, f.live.NewSince, now)
	if err != nil {
		return failed(ctx, "read the new visitors of project "+f.projectID, err)
	}
	// Nobody left to count, as when the burst's visitors were erased after the
	// pass read them: the note stays as it was.
	if since.count == 0 {
		res.Skipped++
		slog.WarnContext(ctx, "burst note with no new visitors left skipped", slog.String("project_id", f.projectID))
		return nil
	}
	// An event that arrives late can move a visitor's first event to either
	// side of the span the last pass wrote, before its start included. The
	// span only grows, so a recount never drops what the note covered.
	span := f.live.Span
	if since.first.Before(span.Start) {
		span.Start = since.first
	}
	if since.last.After(span.End) {
		span.End = since.last
	}
	d := details(f.setup, since, peak, median)
	text := noteText(d, span.End.Sub(span.Start))
	if !s.cfg.Enabled {
		res.Extended++
		slog.InfoContext(ctx, "burst would be extended", burstAttrs(f, d)...)
		return nil
	}
	if err := s.notes.ExtendBurstNote(ctx, f.projectID, f.live.ID, text, span, d); err != nil {
		// The note went after the pass found it: its project was deleted.
		if errors.Is(err, coreannotations.ErrNotFound) {
			res.Skipped++
			slog.WarnContext(ctx, "burst note gone before its extension skipped", slog.String("project_id", f.projectID))
			return nil
		}
		return failed(ctx, "extend a burst note in project "+f.projectID, err)
	}
	res.Extended++
	slog.InfoContext(ctx, "burst extended", burstAttrs(f, d)...)
	return nil
}

func details(s Setup, nv newVisitors, peak, median int64) *annotationsv1.BurstDetails {
	return annotationsv1.BurstDetails_builder{
		NewVisitorCount:           proto.Int64(nv.count),
		PageViewCount:             proto.Int64(nv.pageViews),
		ReferredVisitorCount:      proto.Int64(nv.referred),
		SetupPeakVisitorCount:     proto.Int64(peak),
		ProjectMedianVisitorCount: proto.Int64(median),
		Hostname:                  storedHostname(s.Hostname),
		Browser:                   storedName(s.Browser),
		BrowserVersion:            storedVersion(s.BrowserVersion),
		Os:                        storedName(s.OS),
		OsVersion:                 storedVersion(s.OSVersion),
		ScreenSize:                storedScreen(s.ScreenSize),
		TimeZone:                  storedTimeZone(s.TimeZone),
	}.Build()
}

// burstAttrs names a burst in a log line by its project, its setup's key and
// its counts. The setup's fields are strings a client sent, and a log is out
// of reach of any erasure, so they stay out of it.
func burstAttrs(f found, d *annotationsv1.BurstDetails) []any {
	return []any{
		slog.String("project_id", f.projectID),
		slog.String("setup_key", f.key),
		slog.Int64("new_visitors", d.GetNewVisitorCount()),
		slog.Int64("page_views", d.GetPageViewCount()),
		slog.Int64("referred_visitors", d.GetReferredVisitorCount()),
		slog.Int64("setup_peak", d.GetSetupPeakVisitorCount()),
		slog.Int64("project_median", d.GetProjectMedianVisitorCount()),
	}
}

// failed wraps a step's error, then logs and records it.
func failed(ctx context.Context, op string, err error) error {
	err = fmt.Errorf("bursts: %s: %w", op, err)
	slog.ErrorContext(ctx, "burst pass step failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return err
}
