package tiles

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	"github.com/pug-sh/pug/internal/core/savedevents"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/tzx"
)

// boardDays is how many days back each of a board's ranges starts. One that isn't here is too
// short for its answers to be stored.
var boardDays = map[commonv1.TimeRangePreset]int{
	commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS:   7,
	commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_14_DAYS:  14,
	commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS:  30,
	commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_90_DAYS:  90,
	commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_180_DAYS: 180,
	commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_365_DAYS: 365,
}

// question is a question on the cron's list that a saved tile asks.
type question struct {
	tilecache.Entry
	projectID string
	tileID    string
	spec      *insightsv1.InsightQuerySpec
	timezone  string
	loc       *time.Location
}

// asks is what a saved tile asks by one granularity, over its board's range or the period
// before that.
type asks struct {
	hash   string
	days   int
	before bool
}

// asked adds what a saved tile asks to out. spec is its query, with its saved events filled in.
func asked(ctx context.Context, t dbread.ListInsightTilesByProjectIDsRow, spec *insightsv1.InsightQuerySpec, out map[asks]question) error {
	days, ok := boardDays[dashboards.DashboardDefaultTimeRangePresetFromDB(ctx, t.DefaultTimeRange)]
	if !ok {
		return nil
	}
	loc, err := tzx.Load(t.ReportingTimezone)
	if err != nil {
		return fmt.Errorf("load its project's timezone: %w", err)
	}
	add := func(spec *insightsv1.InsightQuerySpec, before bool) error {
		q := question{projectID: t.ProjectID, tileID: t.ID, spec: spec, timezone: t.ReportingTimezone, loc: loc}
		// Every granularity, because the app can change the board's: it asks a 1-year board that is
		// saved by day by week.
		for n := range insightsv1.Granularity_name {
			g := insightsv1.Granularity(n)
			if tilecache.OldAfter(g) == 0 {
				continue
			}
			hash, err := tilecache.Hash(dashboards.TileQuery(spec, nil, g, t.ReportingTimezone))
			if err != nil {
				return fmt.Errorf("hash its query: %w", err)
			}
			out[asks{hash: hash, days: days, before: before}] = q
		}
		return nil
	}
	if err := add(spec, false); err != nil {
		return err
	}
	if dashboards.ComparePeriodFromDB(ctx, t.Compare) != dashboardsv1.ComparePeriod_COMPARE_PERIOD_PRIOR {
		return nil
	}
	// The chart draws no usual range for the period before, so the app asks for none.
	spec = proto.CloneOf(spec)
	spec.ClearIncludeUsualRange()
	return add(spec, true)
}

// request is what q asks at now.
func (q question) request(now time.Time) *insightsv1.QueryRequest {
	from, to := q.Range.At(now, q.Granularity, q.loc)
	window := commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build()
	return dashboards.TileQuery(q.spec, window, q.Granularity, q.timezone)
}

// stored is q as the tile cache knows it at now. Every range on the list is long enough to
// store, and every granularity too.
func (q question) stored(now time.Time) tilecache.Question {
	out, _ := tilecache.NewQuestion(q.projectID, q.request(now), now)
	return out
}

// ownTime is how far into each day q comes due without a view. It depends on the question, so
// that those of a project, or of every project in a timezone, don't all come due at midnight.
func (q question) ownTime() time.Duration {
	h := fnv.New64a()
	_, _ = fmt.Fprint(h, q.projectID, q.Hash, q.Range)
	return time.Duration(h.Sum64()%uint64(morning/time.Second)) * time.Second
}

// due reports whether q has to run at now for its next viewer to see recent numbers.
func (q question) due(seen tilecache.Seen, now time.Time) bool {
	if now.Before(seen.LeftUntil) {
		return false
	}
	if seen.Made.IsZero() {
		return true
	}
	today := tilecache.Midnight(now, 0, q.loc)
	if seen.Made.Before(today) && !now.Before(today.Add(q.ownTime())) {
		return true
	}
	return now.Sub(seen.Made) > tilecache.OldAfter(q.Granularity) && q.Viewed.After(seen.Made)
}

// warm returns each live project's questions on the cron's list that a saved tile asks, the
// most recently viewed first, and takes the others off the list. It takes none off while a
// tile of the project can't be read, since any of them may be that tile's.
func (s *Service) warm(ctx context.Context, now time.Time) (map[string][]question, error) {
	live, err := s.read.ListLiveProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("list live projects: %w", err)
	}
	ids := make([]string, len(live))
	for i, p := range live {
		ids[i] = p.ID
	}
	lists, err := s.store.List(ctx, ids, now)
	if err != nil {
		return nil, err
	}
	// After the lists: a tile saved and opened in between would lose its question otherwise.
	tiles, err := s.read.ListInsightTilesByProjectIDs(ctx, slices.Collect(maps.Keys(lists)))
	if err != nil {
		return nil, fmt.Errorf("list saved tiles: %w", err)
	}
	saved := map[string]map[asks]question{}
	unreadable := map[string]bool{}
	for _, t := range tiles {
		if saved[t.ProjectID] == nil {
			saved[t.ProjectID] = map[asks]question{}
		}
		spec, err := dashboards.MapToSpecMessage(t.InsightQuery)
		if err == nil {
			spec, _, err = s.savedEvents.Fill(ctx, t.ProjectID, spec)
			if _, missing := errors.AsType[*savedevents.MissingError](err); missing {
				continue // nobody gets an answer to this one
			}
			if errors.Is(err, savedevents.ErrUnreadable) {
				unreadable[t.ProjectID] = true // Fill recorded it
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("fill in a tile's saved events: %w", err)
			}
			err = asked(ctx, t, spec, saved[t.ProjectID])
		}
		if err != nil {
			dashboards.LogUnreadableTileOnce(ctx, t.ID, t.InsightQuery, err)
			unreadable[t.ProjectID] = true
		}
	}

	out := map[string][]question{}
	for id, entries := range lists {
		var gone []tilecache.Entry
		for _, e := range entries {
			q, ok := saved[id][asks{hash: e.Hash, days: e.Range.Days, before: e.Range.Before}]
			if !ok {
				if !unreadable[id] {
					gone = append(gone, e)
				}
				continue
			}
			if len(out[id]) < maxWarm {
				q.Entry = e
				out[id] = append(out[id], q)
			}
		}
		if err := s.store.Remove(ctx, id, gone...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// inTurns puts the projects' questions in the order a pass asks them: one of each project in
// turn, from the project after the one asked last.
func inTurns(questions map[string][]question, last string) []question {
	ids := slices.Sorted(maps.Keys(questions))
	next, found := slices.BinarySearch(ids, last)
	if found {
		next++
	}
	ids = slices.Concat(ids[next:], ids[:next])
	var out []question
	for turn := 0; ; turn++ {
		before := len(out)
		for _, id := range ids {
			if turn < len(questions[id]) {
				out = append(out, questions[id][turn])
			}
		}
		if len(out) == before {
			return out
		}
	}
}
