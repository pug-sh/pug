package notes

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

const (
	// launchMinVisitors is the visitors a page must draw on one of the
	// project's days for a page launch note: the bar a client value passes
	// before a note prints it.
	launchMinVisitors = 15
	// launchWindowDays is the days a page has to draw them, counting the day of
	// its first view.
	launchWindowDays = 7
	// launchMinProjectDays is how many days after the project's first day, of
	// its first events or of its creation, whichever is later, a page's first
	// view must come: a page viewed in a project's first days was there
	// before pug saw it.
	launchMinProjectDays = 14
	// launchScreenDays is how far back a pass first looks for a busy page's
	// earlier views, before it reads a page's whole history.
	launchScreenDays = 28
	// launchMaxPages is the most new pages the pass judges for a project on one
	// day, those with the most visitors, so that one project can't use up the
	// time every project's notes share.
	launchMaxPages = 20
	// launchReadPages is how many pages a read names at most. A path can take
	// 4 KiB, and ClickHouse takes 256 KiB of query text by default.
	launchReadPages = 20
)

// pathnameDim is the rollup's dimension of page paths.
const pathnameDim = "$pathname"

// launchEmoji is a rocket.
var launchEmoji = string(rune(0x1F680))

// pageKey is the group key of a page's launch note: "page:" and the first 32
// hex digits of its path's sha256, since a path can be longer than the group
// key's index takes.
func pageKey(path string) string {
	sum := sha256.Sum256([]byte(path))
	return "page:" + hex.EncodeToString(sum[:16])
}

// projectPage is one page of one project.
type projectPage struct{ projectID, path string }

// pageDay is a page's visitors over a window, each counted once, and the
// starts of its first and last half hours with any.
type pageDay struct {
	visitors    int64
	first, last time.Time
}

// pathViews holds every read of pages to the views over [from, to) that ingest
// didn't tag as a bot's.
func pathViews(from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("kind", "page_view"),
		chq.Eq("dim_name", pathnameDim),
		chq.BotFilter(false, ""),
		chq.Gte("bucket", from.UTC()),
		chq.Lt("bucket", to.UTC()),
		chq.Neq("dim_value", ""),
	}, more...)
}

// pageDays selects each page of projectIDs viewed over [from, to), under more
// conditions, and its pageDay.
func pageDays(projectIDs []string, from, to time.Time, more ...chq.Condition) *chq.Query {
	return chq.NewQuery().
		Select("project_id", "dim_value", "uniqMerge(uniq_state) AS visitors", "min(bucket) AS first_half", "max(bucket) AS last_half").
		From(rollup30m.Table).
		Where(pathViews(from, to, chq.In("project_id", projectIDs))...).
		Where(more...).
		GroupBy("project_id", "dim_value")
}

// newPages returns pageDay over [day, until) for each page of projectIDs that
// drew launchMinVisitors visitors then and has no view over [from, before).
// ClickHouse matches the two itself: a site can have more busy pages than a
// query's text can name.
func (r reader) newPages(ctx context.Context, projectIDs []string, from, before, day, until time.Time) (map[projectPage]pageDay, error) {
	return r.readPages(ctx, chq.NewQuery().
		With("busy", pageDays(projectIDs, day, until).HavingExpr("visitors >= ?", int64(launchMinVisitors))).
		With("old", chq.NewQuery().
			Select("project_id", "dim_value").
			From(rollup30m.Table).
			Where(pathViews(from, before, chq.In("project_id", projectIDs),
				chq.RawCond("(project_id, dim_value) IN (SELECT project_id, dim_value FROM busy)"))...)).
		Select("project_id", "dim_value", "visitors", "first_half", "last_half").
		From("busy").
		Where(chq.RawCond("(project_id, dim_value) NOT IN (SELECT project_id, dim_value FROM old)")))
}

// pageVisits returns pageDay over [from, to) for each of pages viewed then,
// reading launchReadPages of them at a time.
func (r reader) pageVisits(ctx context.Context, pages []projectPage, from, to time.Time) (map[projectPage]pageDay, error) {
	out := make(map[projectPage]pageDay, len(pages))
	for some := range slices.Chunk(pages, launchReadPages) {
		visits, err := r.readPages(ctx, pageDays(pageProjects(some), from, to, chq.In("dim_value", pagePaths(some))))
		if err != nil {
			return nil, err
		}
		maps.Copy(out, visits)
	}
	return out, nil
}

// readPages runs a query that selects what pageDays does. Its groups are the
// pages of a whole zone's projects, so past readSpillThreshold they go to disk:
// one site with very many pages slows the read then, and doesn't fail it for the
// rest.
func (r reader) readPages(ctx context.Context, q *chq.Query) (map[projectPage]pageDay, error) {
	query, args, err := q.WithMaxMemoryUsage(readMaxMemory).WithSpillThreshold(readSpillThreshold).Build()
	if err != nil {
		return nil, fmt.Errorf("build the page visits query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read page visits: %w", err)
	}
	defer rows.Close()
	out := make(map[projectPage]pageDay)
	for rows.Next() {
		var (
			p        projectPage
			visitors uint64
			d        pageDay
		)
		if err := rows.Scan(&p.projectID, &p.path, &visitors, &d.first, &d.last); err != nil {
			return nil, fmt.Errorf("scan a page's visits: %w", err)
		}
		d.visitors = int64(visitors)
		out[p] = d
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read page visits: %w", err)
	}
	return out, nil
}

// judgedPages returns the pages of busy that the pass judges: of those whose
// path a note can print, each project's launchMaxPages with the most visitors.
// Every other page is a skip.
func judgedPages(ctx context.Context, busy map[projectPage]pageDay, res *Result) []projectPage {
	sorted := slices.SortedFunc(maps.Keys(busy), func(a, b projectPage) int {
		return cmp.Or(cmp.Compare(a.projectID, b.projectID), cmp.Compare(busy[b].visitors, busy[a].visitors), cmp.Compare(a.path, b.path))
	})
	var out []projectPage
	judged := make(map[string]int) // each project's so far, the most visitors first
	for _, p := range sorted {
		var why string
		if cleanValue(p.path) == "" {
			why = "its path holds an address"
		} else if judged[p.projectID]++; judged[p.projectID] > launchMaxPages {
			why = "past the project's busiest new pages"
		}
		if why == "" {
			out = append(out, p)
			continue
		}
		res.Candidates++
		res.Skipped++
		slog.DebugContext(ctx, "not judged as a page launch", slog.String("project_id", p.projectID),
			slog.String("group_key_digest", keyDigest(pageKey(p.path))), slog.String("reason", why))
	}
	return out
}

// pageProjects and pagePaths return pages' projects and paths, each once.
func pageProjects(pages []projectPage) []string {
	return uniqueOf(pages, func(p projectPage) string { return p.projectID })
}

func pagePaths(pages []projectPage) []string {
	return uniqueOf(pages, func(p projectPage) string { return p.path })
}

func uniqueOf(pages []projectPage, of func(projectPage) string) []string {
	out := make([]string, 0, len(pages))
	for _, p := range pages {
		out = append(out, of(p))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// pageLaunches runs the page_launch source: it notes a new page that drew
// launchMinVisitors visitors on one of the project's days within
// launchWindowDays of its first view, and extends the note on each later day
// of those that draws as many. Each zone's projects are judged on that zone's
// days, and a zone or a note that fails doesn't stop the rest.
func (s *Service) pageLaunches(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var (
		res  Result
		errs []error
	)
	r, created := reader{ch: s.ch}, createdTimes(projects)
	for _, z := range byZone(projects) {
		if err := s.launchesInZone(ctx, r, z, created, now, &res); err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(errs...)
}

// launchesInZone judges one zone's projects on two days: yesterday, up to its
// end, then today. Yesterday's last pass ran before that day's last visitors
// came, so today's count them.
func (s *Service) launchesInZone(ctx context.Context, r reader, z zoneProjects, created map[string]time.Time, now time.Time,
	res *Result,
) error {
	starts := dayStarts(z.loc, now, launchScreenDays+2)
	today := starts[launchScreenDays+1]
	yesterdayErr := s.launchesOnDay(ctx, r, z, created, starts[:launchScreenDays+1], today, res)
	todayErr := s.launchesOnDay(ctx, r, z, created, starts[1:], now, res)
	return errors.Join(yesterdayErr, todayErr)
}

// launchesOnDay judges one zone's projects on the last of the days that start
// at starts, up to until: that day's end, or now. A page that drew
// launchMinVisitors visitors that day is busy, and a busy page viewed in the
// launchScreenDays days before it, before the window's first day, is old. Of
// the busy pages that aren't old and whose path a note can print, each
// project's launchMaxPages busiest are judged. One with a launch note, dismissed
// or not, extends it while the note's first view is in the window, unless the
// note starts after the day. One with none is a candidate, noted when it has no
// views before the window at all and the project's first day came
// launchMinProjectDays or more days before the page's first view.
func (s *Service) launchesOnDay(ctx context.Context, r reader, z zoneProjects, created map[string]time.Time, starts []time.Time,
	until time.Time, res *Result,
) error {
	day := starts[launchScreenDays]
	windowStart := starts[launchScreenDays-launchWindowDays+1]
	zone := slog.String("time_zone", z.loc.String())
	busy, err := r.newPages(ctx, z.ids, starts[0], windowStart, day, until)
	if err != nil {
		return failed(ctx, "read a day's new pages", err, zone)
	}
	var (
		cands, extending []projectPage
		notes            = make(map[projectPage]*coreannotations.PugNote)
		errs             []error
	)
	for _, p := range judgedPages(ctx, busy, res) {
		n, err := s.notes.LivePugNote(ctx, p.projectID, annotationsv1.Origin_ORIGIN_PAGE_LAUNCH, pageKey(p.path), time.Time{})
		switch {
		case err != nil:
			errs = append(errs, failed(ctx, "look up a page launch note", err, zone,
				slog.String("project_id", p.projectID), slog.String("group_key_digest", keyDigest(pageKey(p.path)))))
		case n == nil:
			cands = append(cands, p)
		default:
			d, _ := n.Details.(*annotationsv1.PageLaunchDetails)
			if !d.GetFirstViewTime().AsTime().Before(windowStart) && n.Span.Start.Before(until) {
				extending = append(extending, p)
				notes[p] = n
			}
		}
	}
	if len(extending) > 0 {
		since, err := r.pageVisits(ctx, extending, windowStart, until)
		if err != nil {
			errs = append(errs, failed(ctx, "read the launched pages' visitors", err, zone))
		} else {
			for _, p := range extending {
				if err := s.extendLaunch(ctx, Project{ID: p.projectID, Loc: z.loc}, p.path, notes[p], busy[p], since[p], day, until, res); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	if len(cands) == 0 {
		return errors.Join(errs...)
	}

	res.Candidates += len(cands)
	history, err := r.pageVisits(ctx, cands, time.Unix(0, 0), until)
	if err != nil {
		return errors.Join(append(errs, failed(ctx, "read the new pages' history", err, zone))...)
	}
	cands = slices.DeleteFunc(cands, func(p projectPage) bool { return history[p].first.Before(windowStart) })
	if len(cands) == 0 {
		return errors.Join(errs...)
	}
	firsts, err := r.firstEvents(ctx, pageProjects(cands), time.Unix(0, 0), until)
	if err != nil {
		return errors.Join(append(errs, failed(ctx, "read the projects' first events", err, zone))...)
	}
	for _, p := range cands {
		h := history[p]
		first := localDate(z.loc, later(created[p.projectID], firsts[p.projectID]))
		if localDate(z.loc, h.first).Sub(first) < launchMinProjectDays*24*time.Hour {
			continue
		}
		b := busy[p]
		d := annotationsv1.PageLaunchDetails_builder{
			Path:                proto.String(cleanValue(p.path)),
			FirstViewTime:       timestamppb.New(h.first),
			VisitorCount:        proto.Int64(h.visitors),
			PeakDayVisitorCount: proto.Int64(b.visitors),
			PeakDayStartTime:    timestamppb.New(day),
		}.Build()
		span := coreannotations.Span{Start: b.first, End: halfEnd(b.last, until)}
		if err := s.writeLaunch(ctx, Project{ID: p.projectID, Loc: z.loc}, nil, p.path, span, d, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// extendLaunch grows a page's launch note to cover the day that starts at day,
// which drew b up to until, with since its visits over the window so far. The
// day becomes its peak day when it drew more than the peak, and a view that came
// late moves its first view back. It is written only when its span, its first
// view or its counts changed.
func (s *Service) extendLaunch(ctx context.Context, p Project, path string, n *coreannotations.PugNote, b, since pageDay,
	day, until time.Time, res *Result,
) error {
	stored, _ := n.Details.(*annotationsv1.PageLaunchDetails)
	peak, peakDay := stored.GetPeakDayVisitorCount(), stored.GetPeakDayStartTime().AsTime()
	switch {
	case peakDay.Equal(day):
		peak = max(peak, b.visitors)
	case b.visitors > peak:
		peak, peakDay = b.visitors, day
	}
	visitors := max(stored.GetVisitorCount(), since.visitors)
	first := stored.GetFirstViewTime().AsTime()
	if !since.first.IsZero() && since.first.Before(first) {
		first = since.first // of a view that came late
	}
	span := coreannotations.Span{Start: n.Span.Start, End: later(n.Span.End, halfEnd(b.last, until))}
	if peak == stored.GetPeakDayVisitorCount() && peakDay.Equal(stored.GetPeakDayStartTime().AsTime()) &&
		visitors == stored.GetVisitorCount() && first.Equal(stored.GetFirstViewTime().AsTime()) && sameSpan(span, n.Span) {
		return nil
	}
	d := annotationsv1.PageLaunchDetails_builder{
		Path:                proto.String(stored.GetPath()),
		FirstViewTime:       timestamppb.New(first),
		VisitorCount:        proto.Int64(visitors),
		PeakDayVisitorCount: proto.Int64(peak),
		PeakDayStartTime:    timestamppb.New(peakDay),
	}.Build()
	return s.writeLaunch(ctx, p, n, path, span, d, res)
}

// writeLaunch writes the launch note of the page at path over span. live is the
// note the pass read for the page, which the write extends, or nil for a new
// note. A page has one, ever, so any note of its key is the one to extend.
func (s *Service) writeLaunch(ctx context.Context, p Project, live *coreannotations.PugNote, path string,
	span coreannotations.Span, d *annotationsv1.PageLaunchDetails, res *Result,
) error {
	return s.note(ctx, s.cfg.PageLaunches, live != nil, coreannotations.PugNoteWrite{
		ProjectID: p.ID,
		Origin:    annotationsv1.Origin_ORIGIN_PAGE_LAUNCH,
		GroupKey:  pageKey(path),
		Live:      live,
		Span:      span,
		Text:      pageLaunchText(d, p.Loc),
		Details:   d,
		Emoji:     launchEmoji,
		Category:  commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}, res)
}

// pageLaunchText words a page launch note: its page, its peak day's visitors
// and, when it came on an earlier day, the day of its first view.
func pageLaunchText(d *annotationsv1.PageLaunchDetails, loc *time.Location) string {
	peakDay := d.GetPeakDayStartTime().AsTime()
	text := fmt.Sprintf("New page %s drew %s visitors on %s", d.GetPath(), thousands(d.GetPeakDayVisitorCount()),
		localDate(loc, peakDay).Format("Jan 2"))
	if first := d.GetFirstViewTime().AsTime(); !localDate(loc, first).Equal(localDate(loc, peakDay)) {
		text += ", first viewed " + dayDate(loc, first, peakDay)
	}
	return text + "."
}
