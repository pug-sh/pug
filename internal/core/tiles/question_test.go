package tiles

import (
	"bytes"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	"github.com/pug-sh/pug/internal/core/savedevents"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	hour  = insightsv1.Granularity_GRANULARITY_HOUR
	day   = insightsv1.Granularity_GRANULARITY_DAY
	week  = insightsv1.Granularity_GRANULARITY_WEEK
	month = insightsv1.Granularity_GRANULARITY_MONTH

	last30 = commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS
	prior  = dashboardsv1.ComparePeriod_COMPARE_PERIOD_PRIOR

	zone = "America/New_York"
)

// start is a Wednesday afternoon in zone.
var start = time.Date(2026, 12, 16, 20, 30, 15, 0, time.UTC)

// trends is what a tile that counts kind asks, with a filter and a breakdown as the app saves
// them.
func trends(kind string) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()},
		FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
			Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("pro"),
			}.Build()},
		}.Build()},
		Breakdowns:     []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()},
		BreakdownLimit: proto.Int32(25),
		IncludeBots:    proto.Bool(false),
	}.Build()
}

type env struct {
	t        *testing.T
	pg       *testutil.TestPostgres
	boards   *dashboards.Service
	store    *tilecache.Store
	insights *fakeInsights
	svc      *Service
	orgID    string
	at       time.Time // the test's clock
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg := testutil.SetupPostgres(t)
	e := &env{
		t: t, pg: pg, boards: dashboards.NewService(pg.PgRO, pg.PgW),
		store: tilecache.NewStore(testutil.SetupRedis(t).Client), orgID: xid.New().String(), at: start,
	}
	e.insights = &fakeInsights{env: e}
	e.svc = NewService(pg.PgW, e.insights, savedevents.NewService(pg.PgW, nil), e.store)
	e.svc.now, e.svc.sleep = func() time.Time { return e.at }, e.sleep
	e.exec("insert into orgs (id, display_name) values ($1, 'Org')", e.orgID)
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pg.PgW.Exec(e.t.Context(), sql, args...)
	e.must(err)
}

func (e *env) project() string {
	e.t.Helper()
	id := xid.New().String()
	e.exec("insert into projects (id, org_id, display_name, reporting_timezone) values ($1, $2, $3, $4)", id, e.orgID, "Project "+id, zone)
	return id
}

// board saves a board by day with a tile for each of specs, and returns its id and what the
// app reads back of each tile.
func (e *env) board(projectID string, preset commonv1.TimeRangePreset, compare dashboardsv1.ComparePeriod, specs ...*insightsv1.InsightQuerySpec) (string, []*insightsv1.InsightQuerySpec) {
	e.t.Helper()
	ctx := e.t.Context()
	board, err := e.boards.CreateDashboard(ctx, projectID, "Board", "", preset, day)
	e.must(err)
	in := dashboards.UpsertDashboardInput{DisplayName: "Board", DefaultTimeRange: preset, DefaultGranularity: day}
	for i, spec := range specs {
		in.Tiles = append(in.Tiles, dashboards.UpsertTileInput{Payload: dashboards.TilePayload{
			DisplayName: fmt.Sprint("Tile ", i), Content: dashboards.InsightTile{Spec: spec}, Compare: compare,
		}})
	}
	saved, err := e.boards.UpsertDashboard(ctx, projectID, board.ID, in)
	e.must(err)
	out := make([]*insightsv1.InsightQuerySpec, len(saved.Tiles))
	for i, tile := range saved.Tiles {
		out[i], err = dashboards.MapToSpecMessage(tile.InsightQuery)
		e.must(err)
	}
	return board.ID, out
}

// asks is the question that reaches the server at now for spec over [from, to), or none when
// that is too long for g.
func (e *env) asks(projectID string, spec *insightsv1.InsightQuerySpec, from, to time.Time, g insightsv1.Granularity, now time.Time) (tilecache.Question, bool) {
	e.t.Helper()
	wire, err := proto.Marshal(insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
		Granularity: g.Enum(),
	}.Build())
	e.must(err)
	req := &insightsv1.QueryRequest{}
	e.must(proto.Unmarshal(wire, req))
	req.SetTimezone(zone) // as the insights handler does
	if err := protovalidate.Validate(req); err != nil {
		if !strings.Contains(err.Error(), "requires a time range of at most") {
			e.t.Fatal(err)
		}
		return tilecache.Question{}, false
	}
	q, ok := tilecache.NewQuestion(projectID, req, now)
	if !ok || !q.Warmable() {
		e.t.Fatalf("%s to %s by %s can't be kept warm", from, to, g)
	}
	return q, true
}

// appWindow is what the app asks at now on a board that goes back days: from a midnight, or
// the first day of its week or month, to the last full minute.
func appWindow(days int, g insightsv1.Granularity, now time.Time) (from, to time.Time) {
	loc, _ := time.LoadLocation(zone)
	y, m, d := now.In(loc).Date()
	from = time.Date(y, m, d-days, 0, 0, 0, 0, loc)
	switch g {
	case week:
		from = from.AddDate(0, 0, -(int(from.Weekday())+6)%7)
	case month:
		from = from.AddDate(0, 0, 1-from.Day())
	case insightsv1.Granularity_GRANULARITY_MINUTE, hour, day:
	}
	return from, now.Truncate(time.Minute)
}

// app is the question the app asks at now for a tile on a board that goes back days.
func (e *env) app(projectID string, spec *insightsv1.InsightQuerySpec, days int, g insightsv1.Granularity, now time.Time) (tilecache.Question, bool) {
	e.t.Helper()
	from, to := appWindow(days, g, now)
	return e.asks(projectID, spec, from, to, g, now)
}

// comparison is the one it asks for the tile's comparison, whose usual range it wouldn't draw.
func (e *env) comparison(projectID string, spec *insightsv1.InsightQuerySpec, days int, g insightsv1.Granularity, now time.Time) (tilecache.Question, bool) {
	e.t.Helper()
	from, to := appWindow(days, g, now)
	spec = proto.CloneOf(spec)
	spec.ClearIncludeUsualRange()
	return e.asks(projectID, spec, from.Add(from.Sub(to)), from, g, now)
}

// public is the one a public link asks.
func (e *env) public(projectID string, spec *insightsv1.InsightQuerySpec, preset commonv1.TimeRangePreset, g insightsv1.Granularity, now time.Time) (tilecache.Question, bool) {
	e.t.Helper()
	loc, err := time.LoadLocation(zone)
	e.must(err)
	window := dashboards.ResolveDashboardTimeRangePreset(preset, nil, now, loc)
	return e.asks(projectID, spec, window.GetFrom().AsTime(), window.GetTo().AsTime(), g, now)
}

// view puts a question on the cron's list, as a slow run of it at viewed does.
func (e *env) view(q tilecache.Question, viewed time.Time) {
	e.t.Helper()
	e.must(e.store.Add(e.t.Context(), q, viewed))
}

func (e *env) list(projectID string) []tilecache.Entry {
	e.t.Helper()
	lists, err := e.store.List(e.t.Context(), []string{projectID}, e.at)
	e.must(err)
	return lists[projectID]
}

// The cron builds a question from a saved tile. It has to be the very one the app and a public
// link ask, that day and the next, or its answers are stored where nobody looks.
func TestTheCronAsksWhatTheBoardDoes(t *testing.T) {
	e := newEnv(t)
	later := start.Add(27 * time.Hour)
	ratio := trends("view")
	ratio.SetBreakdowns(nil)
	ratio.ClearBreakdownLimit()
	ratio.SetEvents(append(ratio.GetEvents(), proto.CloneOf(ratio.GetEvents()[0])))
	for _, event := range ratio.GetEvents() {
		event.SetHidden(true)
	}
	ratio.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("B / A")}.Build()})
	ratio.SetIncludeUsualRange(true)
	test := func(preset commonv1.TimeRangePreset, days int, saved *insightsv1.InsightQuerySpec) {
		t.Run(fmt.Sprintf("%s, usual range %t", preset, saved.GetIncludeUsualRange()), func(t *testing.T) {
			e.t = t
			projectID := e.project()
			_, specs := e.board(projectID, preset, prior, saved)
			spec := specs[0]
			askedAt := func(now time.Time) map[string]string {
				out := map[string]string{}
				for _, g := range []insightsv1.Granularity{hour, day, week, month} {
					if q, ok := e.app(projectID, spec, days, g, now); ok {
						out["app by "+g.String()] = q.ID()
						e.view(q, now)
					}
					if q, ok := e.comparison(projectID, spec, days, g, now); ok {
						out["comparison by "+g.String()] = q.ID()
						e.view(q, now)
					}
					if q, ok := e.public(projectID, spec, preset, g, now); ok {
						out["public link by "+g.String()] = q.ID()
						e.view(q, now)
					}
				}
				return out
			}
			today := askedAt(start)
			if len(today) < 6 {
				t.Fatalf("only %d questions asked: %v", len(today), today)
			}

			warm, err := e.svc.warm(t.Context(), start)
			e.must(err)
			for _, tc := range []struct {
				day  string
				now  time.Time
				want map[string]string
			}{{"today", start, today}, {"tomorrow", later, askedAt(later)}} {
				var got []string
				for _, q := range warm[projectID] {
					got = append(got, q.stored(tc.now).ID())
				}
				for who, id := range tc.want {
					if !slices.Contains(got, id) {
						t.Errorf("%s, the cron doesn't ask what the %s does: %s", tc.day, who, id)
					}
				}
			}
		})
	}
	for preset, days := range boardDays {
		test(preset, days, trends("view"))
		test(preset, days, ratio)
	}
}

// Every range a board can have is one the cron knows, or too short to store.
func TestEveryPresetIsKnown(t *testing.T) {
	for n, name := range commonv1.TimeRangePreset_name {
		preset := commonv1.TimeRangePreset(n)
		if preset == commonv1.TimeRangePreset_TIME_RANGE_PRESET_UNSPECIFIED {
			continue
		}
		window := dashboards.ResolveDashboardTimeRangePreset(preset, nil, start, time.UTC)
		q, stored := tilecache.NewQuestion("p", dashboards.TileQuery(trends("view"), window, day, ""), start)
		if _, known := boardDays[preset]; known != stored || stored && !q.Warmable() {
			t.Errorf("%s: known = %t, stored = %t, warmable = %t", name, known, stored, q.Warmable())
		}
	}
}

// One look at a filtered board, a picked range or an unsaved edit must not run every day for
// two weeks.
func TestOnlySavedTilesAreKeptWarm(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	projectID, other := e.project(), e.project()
	_, specs := e.board(projectID, last30, 0, trends("view"))
	view := specs[0]
	deletedBoard, specs := e.board(projectID, last30, 0, trends("deleted"))
	deleted := specs[0]
	filtered := proto.CloneOf(view)
	filtered.SetFilterGroups(append(filtered.GetFilterGroups(), insightsv1.FilterGroup_builder{
		Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("IN"),
		}.Build()},
	}.Build()))

	listed := func(q tilecache.Question, ok bool) tilecache.Question {
		t.Helper()
		if !ok {
			t.Fatal("the range is too long")
		}
		e.view(q, start)
		return q
	}
	saved := listed(e.app(projectID, view, 30, day, start))
	savedByWeek := listed(e.app(projectID, view, 30, week, start))
	listed(e.app(projectID, view, 90, day, start))        // a range picked on the board
	listed(e.comparison(projectID, view, 30, day, start)) // the tile doesn't compare any more
	listed(e.app(projectID, filtered, 30, day, start))
	listed(e.app(projectID, trends("unsaved"), 30, day, start))
	listed(e.app(projectID, deleted, 30, day, start))
	listed(e.app(other, view, 30, day, start)) // another project's tile
	e.must(e.boards.DeleteDashboard(ctx, projectID, deletedBoard))

	warm, err := e.svc.warm(ctx, start)
	e.must(err)
	var got []string
	for _, q := range warm[projectID] {
		got = append(got, q.stored(start).ID())
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values([]string{saved.ID(), savedByWeek.ID()}))
	if !slices.Equal(got, want) || len(warm) != 1 {
		t.Errorf("kept warm: %v in %d projects, want %v", got, len(warm), want)
	}
	if got := len(e.list(projectID)); got != 2 {
		t.Errorf("%d questions left on the list, want 2", got)
	}
	if got := len(e.list(other)); got != 0 {
		t.Errorf("%d questions left on the other project's list, want none", got)
	}
}

// The cron asks for a saved event by what it stands for now, as the server does.
func TestATileOfASavedEventIsKeptWarm(t *testing.T) {
	e := newEnv(t)
	savedEvents := savedevents.NewService(e.pg.PgW, nil) // no name here is one that an event can have, so it reads no events
	event := func(kind string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()
	}
	projectID := e.project()
	signedUp, err := savedEvents.Create(t.Context(), projectID, "Signed up", []*commonv1.EventFilter{event("signup")})
	e.must(err)
	_, specs := e.board(projectID, last30, 0, trends("@"+signedUp.ID), trends("view"))
	// asked is what the server asks for a tile on a view of the board.
	asked := func(spec *insightsv1.InsightQuerySpec) tilecache.Question {
		t.Helper()
		filled, _, err := savedEvents.Fill(t.Context(), projectID, spec)
		e.must(err)
		from, to := appWindow(30, day, start)
		window := commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build()
		q, ok := tilecache.NewQuestion(projectID, dashboards.TileQuery(filled, window, day, zone), start)
		if !ok {
			t.Fatal("it is never stored")
		}
		return q
	}
	check := func(onList int, want ...tilecache.Question) {
		t.Helper()
		warm, err := e.svc.warm(t.Context(), start)
		e.must(err)
		var got, ids []string
		for _, q := range warm[projectID] {
			got = append(got, q.stored(start).ID())
		}
		for _, q := range want {
			ids = append(ids, q.ID())
		}
		slices.Sort(got)
		slices.Sort(ids)
		if listed := len(e.list(projectID)); !slices.Equal(got, ids) || listed != onList {
			t.Errorf("kept warm: %v, with %d on the list, want %v, with %d", got, listed, ids, onList)
		}
	}

	first, other := asked(specs[0]), asked(specs[1])
	e.view(first, start)
	e.view(other, start)
	check(2, first, other)

	// One that can't be read costs no other tile anything, and its own keep their place on the list until it can be. What reads
	// it records it.
	logs := captureLogs(t)
	e.exec("update saved_events set events = '[1]' where id = $1", signedUp.ID)
	check(2, other)
	if got := strings.Count(logs.String(), "\n"); got != 1 || !strings.Contains(logs.String(), signedUp.ID) {
		t.Errorf("logged %s, want the saved event it can't read, once", logs)
	}

	signedUp, err = savedEvents.Update(t.Context(), projectID, signedUp.ID, signedUp.Version, "", []*commonv1.EventFilter{event("signup"), event("account_created")})
	e.must(err)
	check(1, other) // the first one's answer is of other events
	second := asked(specs[0])
	e.view(second, start)
	check(2, second, other)

	e.must(savedEvents.Delete(t.Context(), projectID, signedUp.ID, signedUp.Version))
	check(1, other)
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func TestATileThatCannotBeReadStopsNoOther(t *testing.T) {
	e := newEnv(t)
	projectID, _ := e.warmBoard("broken", "fine")
	e.exec(`update dashboard_tiles set insight_query = '{"insightType": "INSIGHT_TYPE_GONE"}' where display_name = 'Tile 0'`)
	warm, err := e.svc.warm(t.Context(), start)
	e.must(err)
	if got := len(warm[projectID]); got != 1 {
		t.Errorf("%d kept warm, want the tile that can be read", got)
	}
}

// A tile the server can't read isn't a deleted one: its question stays on the list, and runs
// again once the server can read it. Another project's list is cleaned meanwhile.
func TestATileItCantReadKeepsItsPlace(t *testing.T) {
	e := newEnv(t)
	logs := captureLogs(t)
	projectID, _ := e.warmBoard("later", "fine")
	other, _ := e.warmBoard("kept")
	unsaved, _ := e.app(other, trends("unsaved"), 30, day, start)
	e.view(unsaved, start)
	kind := xid.New().String()
	const change = `update dashboard_tiles set insight_query = insight_query || jsonb_build_object('insightType', $1::text)
		where id = (select dt.id from dashboard_tiles dt join dashboards d on d.id = dt.dashboard_id where d.project_id = $2 and dt.display_name = 'Tile 0')`
	e.exec(change, kind, projectID)
	for range 2 {
		warm, err := e.svc.warm(t.Context(), start)
		e.must(err)
		if len(warm[projectID]) != 1 || len(e.list(projectID)) != 2 || len(e.list(other)) != 1 {
			t.Errorf("kept warm: %d, on the lists: %d and %d; want the tile that can be read, both of its project's, and the other's saved one",
				len(warm[projectID]), len(e.list(projectID)), len(e.list(other)))
		}
	}
	if got := strings.Count(logs.String(), "\n"); got != 1 || !strings.Contains(logs.String(), kind) {
		t.Errorf("logged %s, want the kind it doesn't know, once", logs)
	}

	e.exec(change, "INSIGHT_TYPE_TRENDS", projectID)
	warm, err := e.svc.warm(t.Context(), start)
	e.must(err)
	if got := len(warm[projectID]); got != 2 {
		t.Errorf("%d kept warm once it can be read, want both", got)
	}
}

func TestAProjectKeepsItsLatest50Warm(t *testing.T) {
	e := newEnv(t)
	projectID := e.project()
	specs := make([]*insightsv1.InsightQuerySpec, maxWarm+2)
	for i := range specs {
		specs[i] = trends(fmt.Sprint("kind-", i))
	}
	_, specs = e.board(projectID, last30, 0, specs...)
	for i, spec := range specs {
		q, _ := e.app(projectID, spec, 30, day, start)
		e.view(q, start.Add(-time.Duration(i)*time.Minute))
	}

	warm, err := e.svc.warm(t.Context(), start)
	e.must(err)
	if got := len(warm[projectID]); got != maxWarm {
		t.Fatalf("%d kept warm, want %d", got, maxWarm)
	}
	for i, q := range warm[projectID] {
		if got, want := q.spec.GetEvents()[0].GetEvent().GetKind(), fmt.Sprint("kind-", i); got != want {
			t.Fatalf("question %d is %s, want %s: the latest viewed first", i, got, want)
		}
	}
	if got := len(e.list(projectID)); got != maxWarm+2 {
		t.Errorf("%d questions on the list, want %d: one over the limit stays on it", got, maxWarm+2)
	}
}

func TestDue(t *testing.T) {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	q := question{Hash: "h2", Granularity: day, Range: tilecache.Range{Days: 30}, projectID: "p", loc: loc}
	midnight := time.Date(2026, 12, 16, 0, 0, 0, 0, loc)
	own := midnight.Add(q.ownTime())
	if own.Before(midnight.Add(time.Hour)) || !own.Before(midnight.Add(morning)) {
		t.Fatalf("its own time is %s, want one between 1 and 6 for this test", own)
	}
	noon := midnight.Add(12 * time.Hour)
	never := time.Time{}

	for _, tc := range []struct {
		name                         string
		now, made, viewed, leftUntil time.Time
		granularity                  insightsv1.Granularity
		want                         bool
	}{
		{name: "no answer", now: noon, viewed: noon, want: true},
		{name: "no answer, and it failed today", now: noon, viewed: noon, leftUntil: midnight.AddDate(0, 0, 1)},
		{name: "failed yesterday", now: noon, viewed: noon, leftUntil: midnight, want: true},
		{name: "old, and nobody viewed it since", now: noon, made: midnight.Add(time.Hour), viewed: midnight},
		{name: "old, and viewed since", now: noon, made: midnight.Add(time.Hour), viewed: midnight.Add(90 * time.Minute), want: true},
		{name: "viewed since, but not old", now: noon, made: noon.Add(-time.Hour), viewed: noon},
		{name: "viewed since, and just old", now: noon, made: noon.Add(-time.Hour - time.Millisecond), viewed: noon, want: true},
		{name: "by week, not old for 6 hours", now: noon, made: noon.Add(-6 * time.Hour), viewed: noon, granularity: week},
		{name: "by week, old", now: noon, made: noon.Add(-6*time.Hour - time.Millisecond), viewed: noon, granularity: week, want: true},
		{name: "by hour, old after 15 minutes", now: noon, made: noon.Add(-16 * time.Minute), viewed: noon, granularity: hour, want: true},
		{name: "yesterday's, before its own time", now: own.Add(-time.Second), made: midnight.Add(-time.Minute), viewed: never},
		{name: "yesterday's, at its own time", now: own, made: midnight.Add(-time.Minute), viewed: never, want: true},
		{name: "yesterday's, before its own time but viewed today", now: own.Add(-time.Second), made: midnight.Add(-time.Hour), viewed: midnight, want: true},
		{name: "today's", now: own, made: midnight, viewed: never},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := q
			q.Viewed = tc.viewed
			if tc.granularity != 0 {
				q.Granularity = tc.granularity
			}
			if got := q.due(tilecache.Seen{Made: tc.made, LeftUntil: tc.leftUntil}, tc.now); got != tc.want {
				t.Errorf("due = %t, want %t", got, tc.want)
			}
		})
	}
}

// A day's first runs are spread out, across a project's tiles and across projects.
func TestOwnTimesAreSpread(t *testing.T) {
	hours := map[time.Duration]int{}
	for i := range 600 {
		q := question{Hash: strconv.Itoa(i % 20), Range: tilecache.Range{Days: 30, Before: i%2 == 0}, projectID: strconv.Itoa(i / 20)}
		hours[q.ownTime().Truncate(time.Hour)]++
	}
	for h := range 6 {
		if n := hours[time.Duration(h)*time.Hour]; n < 60 || n > 140 {
			t.Errorf("%d of 600 questions come due in hour %d, want about 100", n, h)
		}
	}
	if len(hours) != 6 {
		t.Errorf("questions come due in hours %v, want the first 6", slices.Collect(maps.Keys(hours)))
	}
}

func TestInTurns(t *testing.T) {
	questions := map[string][]question{}
	for _, name := range []string{"a1", "a2", "a3", "b1", "c1", "c2"} {
		id := name[:1]
		questions[id] = append(questions[id], question{projectID: id, tileID: name})
	}
	questions["d"] = nil
	for last, want := range map[string]string{
		"":   "a1 b1 c1 a2 c2 a3",
		"a":  "b1 c1 a1 c2 a2 a3",
		"c":  "a1 b1 c1 a2 c2 a3",
		"d":  "a1 b1 c1 a2 c2 a3",
		"bb": "c1 a1 b1 c2 a2 a3", // a project that has nothing on the list any more
	} {
		var got []string
		for _, q := range inTurns(questions, last) {
			got = append(got, q.tileID)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("after %q: %v, want %s", last, got, want)
		}
	}
}
