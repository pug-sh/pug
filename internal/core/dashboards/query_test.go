package dashboards

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"buf.build/go/protovalidate"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/redis/go-redis/v9"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// errQueryConn is a driver.Conn whose Query always returns a fixed error,
// simulating e.g. a client disconnect / deadline mid-query (the ClickHouse driver
// surfaces those as context errors). Only Query is exercised; the embedded nil
// Conn satisfies the rest of the interface.
type errQueryConn struct {
	driver.Conn
	queryErr error
}

func (c errQueryConn) Query(_ context.Context, _ string, _ ...any) (driver.Rows, error) {
	return nil, c.queryErr
}

// insightsOver is an insights service whose queries go to conn. Its Redis isn't there: a
// render without MaxAge never calls it.
func insightsOver(conn driver.Conn) *coreinsights.Service {
	return coreinsights.NewService(coreinsights.NewExecutor(conn), redis.NewClient(&redis.Options{}))
}

// scalarConn is a driver.Conn whose Query returns a single-row result carrying a
// fixed float64, enough to drive a segmentation tile to a real Result without
// ClickHouse.
type scalarConn struct {
	driver.Conn
	value float64
}

func (c scalarConn) Query(_ context.Context, _ string, _ ...any) (driver.Rows, error) {
	return &scalarRows{value: c.value}, nil
}

type scalarRows struct {
	driver.Rows
	value float64
	done  bool
}

func (r *scalarRows) Next() bool {
	if r.done {
		return false
	}
	r.done = true
	return true
}

func (r *scalarRows) Scan(dest ...any) error {
	if len(dest) > 0 {
		if p, ok := dest[0].(*float64); ok {
			*p = r.value
		}
	}
	return nil
}

func (r *scalarRows) Err() error   { return nil }
func (r *scalarRows) Close() error { return nil }

// recordingConn is a driver.Conn that keeps each query it is sent and answers it
// with one scalar row.
type recordingConn struct {
	driver.Conn
	sent []sentQuery
}

type sentQuery struct {
	sql  string
	args []any
}

func (c *recordingConn) Query(_ context.Context, sql string, args ...any) (driver.Rows, error) {
	c.sent = append(c.sent, sentQuery{sql: sql, args: args})
	return &scalarRows{value: 1}, nil
}

// userFlowConn answers a flow's two queries: how many went from which step to which, by number, and what the steps with
// these numbers are called.
type userFlowConn struct {
	driver.Conn
	moves [][]any // column, from, to, sessions
	names [][]any // number, name
}

func (c userFlowConn) Query(_ context.Context, sql string, _ ...any) (driver.Rows, error) {
	if strings.Contains(sql, "WITH walks") {
		return &anyRows{rows: c.moves}, nil
	}
	return &anyRows{rows: c.names}, nil
}

// anyRows has rows of values of the very types they are scanned into.
type anyRows struct {
	driver.Rows
	rows [][]any
	row  []any
}

func (r *anyRows) Next() bool {
	if len(r.rows) == 0 {
		return false
	}
	r.row, r.rows = r.rows[0], r.rows[1:]
	return true
}

func (r *anyRows) Scan(dest ...any) error {
	for i := range dest {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(r.row[i]))
	}
	return nil
}

func (r *anyRows) Err() error   { return nil }
func (r *anyRows) Close() error { return nil }

func TestDashboardDefaultTimeRangePresetFromDB(t *testing.T) {
	ctx := context.Background()
	if got := DashboardDefaultTimeRangePresetFromDB(ctx, "TIME_RANGE_PRESET_LAST_7_DAYS"); got != commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS {
		t.Fatalf("got %v, want LAST_7_DAYS", got)
	}
	if got := DashboardDefaultTimeRangePresetFromDB(ctx, "unknown"); got != commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS {
		t.Fatalf("unknown got %v, want LAST_30_DAYS", got)
	}
	if got := DashboardDefaultTimeRangePresetFromDB(ctx, ""); got != commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS {
		t.Fatalf("empty got %v, want LAST_30_DAYS", got)
	}
	if got := DashboardDefaultTimeRangePresetFromDB(ctx, "TIME_RANGE_PRESET_UNSPECIFIED"); got != commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS {
		t.Fatalf("unspecified got %v, want LAST_30_DAYS", got)
	}
}

func TestDashboardGranularityFromDB(t *testing.T) {
	ctx := context.Background()
	if got := DashboardGranularityFromDB(ctx, "GRANULARITY_WEEK"); got != insightsv1.Granularity_GRANULARITY_WEEK {
		t.Fatalf("got %v, want WEEK", got)
	}
	if got := DashboardGranularityFromDB(ctx, "unknown"); got != insightsv1.Granularity_GRANULARITY_DAY {
		t.Fatalf("unknown got %v, want DAY", got)
	}
	if got := DashboardGranularityFromDB(ctx, ""); got != insightsv1.Granularity_GRANULARITY_DAY {
		t.Fatalf("empty got %v, want DAY", got)
	}
}

func TestValidAbsoluteTimeRange(t *testing.T) {
	now := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	if validAbsoluteTimeRange(nil) {
		t.Fatal("nil range should be invalid")
	}
	if validAbsoluteTimeRange(commonv1.TimeRange_builder{
		From: timestamppb.New(now),
		To:   timestamppb.New(now),
	}.Build()) {
		t.Fatal("equal bounds should be invalid")
	}
	if !validAbsoluteTimeRange(commonv1.TimeRange_builder{
		From: timestamppb.New(now.Add(-time.Hour)),
		To:   timestamppb.New(now),
	}.Build()) {
		t.Fatal("expected valid range")
	}
}

func TestResolveDashboardTimeRangePreset(t *testing.T) {
	now := time.Date(2026, 5, 23, 15, 30, 0, 0, time.UTC)

	got := ResolveDashboardTimeRangePreset(commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS, nil, now, time.UTC)
	if got.GetFrom().AsTime().After(got.GetTo().AsTime()) {
		t.Fatal("expected from before to")
	}
	if got.GetTo().AsTime() != now {
		t.Fatalf("to = %v, want %v", got.GetTo().AsTime(), now)
	}

	fallback := commonv1.TimeRange_builder{
		From: timestamppb.New(now.Add(-2 * time.Hour)),
		To:   timestamppb.New(now.Add(-time.Hour)),
	}.Build()
	got = ResolveDashboardTimeRangePreset(commonv1.TimeRangePreset_TIME_RANGE_PRESET_UNSPECIFIED, fallback, now, time.UTC)
	if !got.GetFrom().AsTime().Equal(fallback.GetFrom().AsTime()) || !got.GetTo().AsTime().Equal(fallback.GetTo().AsTime()) {
		t.Fatalf("got fallback range %v-%v, want %v-%v", got.GetFrom().AsTime(), got.GetTo().AsTime(), fallback.GetFrom().AsTime(), fallback.GetTo().AsTime())
	}
}

// TestResolveDashboardTimeRangePreset_DayPresetsAreMidnightUTC pins that day-grain
// presets resolve to a midnight-UTC `from` even when the reference clock is in a
// non-UTC zone. The day-keyed rollup's eligibility guard
// (insights.rollupWindowAligned) accepts only midnight-UTC `from`; a midnight-local
// `from` silently disqualifies every default-window tile and forces a raw scan.
func TestResolveDashboardTimeRangePreset_DayPresetsAreMidnightUTC(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tz data unavailable: %v", err)
	}
	now := time.Date(2026, 4, 26, 14, 0, 0, 0, loc) // 14:00 EDT == 18:00 UTC

	for _, preset := range []commonv1.TimeRangePreset{
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS,
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS,
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_365_DAYS,
	} {
		from := ResolveDashboardTimeRangePreset(preset, nil, now, time.UTC).GetFrom().AsTime().UTC()
		midnight := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		if !from.Equal(midnight) {
			t.Errorf("%v: from = %v, want midnight UTC (%v)", preset, from, midnight)
		}
	}
}

// With a non-UTC location, day presets align `from` to LOCAL midnight so the leading
// bucket is a full local day (the fix for the left-edge dip). Asia/Kolkata is UTC+05:30,
// so local midnight lands at 18:30 UTC the previous day.
func TestResolveDashboardTimeRangePreset_NonUTCAlignsToLocalMidnight(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Skipf("tz data unavailable: %v", err)
	}
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC) // 17:30 IST

	from := ResolveDashboardTimeRangePreset(
		commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_7_DAYS, nil, now, loc,
	).GetFrom().AsTime()

	// LAST_7_DAYS = today + 6 prior days, from local midnight of 2026-06-04 IST,
	// which is 2026-06-03 18:30:00 UTC.
	want := time.Date(2026, 6, 3, 18, 30, 0, 0, time.UTC)
	if !from.Equal(want) {
		t.Errorf("from = %v, want %v (local midnight in Asia/Kolkata)", from.UTC(), want)
	}

	// It must NOT be midnight UTC; that was the bug.
	if from.UTC().Hour() == 0 && from.UTC().Minute() == 0 {
		t.Error("from aligned to midnight UTC, want local midnight")
	}
}

func TestResolveEffectiveWindow_OverrideWins(t *testing.T) {
	now := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	override := commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-2 * time.Hour)), To: timestamppb.New(now)}.Build()
	dash := dbread.Dashboard{DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_WEEK"}

	tr, gran := resolveEffectiveWindow(context.Background(), dash, DashboardQueryOverrides{TimeRange: override, Granularity: insightsv1.Granularity_GRANULARITY_HOUR}, now)
	if tr != override {
		t.Fatal("expected override time range to win")
	}
	if gran != insightsv1.Granularity_GRANULARITY_HOUR {
		t.Fatalf("granularity = %v, want HOUR", gran)
	}
}

func TestResolveEffectiveWindow_FallsBackToDashboardDefault(t *testing.T) {
	now := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	dash := dbread.Dashboard{DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_WEEK"}

	tr, gran := resolveEffectiveWindow(context.Background(), dash, DashboardQueryOverrides{}, now)
	if gran != insightsv1.Granularity_GRANULARITY_WEEK {
		t.Fatalf("granularity = %v, want WEEK", gran)
	}
	wantFrom := startOfDayIn(now.AddDate(0, 0, -6), time.UTC) // LAST_7_DAYS = today + 6 prior days
	if !tr.GetFrom().AsTime().Equal(wantFrom) {
		t.Fatalf("from = %v, want %v", tr.GetFrom().AsTime(), wantFrom)
	}
	if !tr.GetTo().AsTime().Equal(now) {
		t.Fatalf("to = %v, want %v", tr.GetTo().AsTime(), now)
	}
}

// The project's reporting_timezone (threaded as DashboardQueryOverrides.Timezone)
// must align the resolved default-preset window to local midnight, confirming the
// overrides.Timezone, tzx.Load and preset wiring. Asia/Kolkata is UTC+05:30, so local
// midnight lands at 18:30 UTC the previous day, not midnight UTC.
func TestResolveEffectiveWindow_AppliesProjectTimezone(t *testing.T) {
	if _, err := time.LoadLocation("Asia/Kolkata"); err != nil {
		t.Skipf("tz data unavailable: %v", err)
	}
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC) // 17:30 IST
	dash := dbread.Dashboard{DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"}

	tr, _ := resolveEffectiveWindow(context.Background(), dash, DashboardQueryOverrides{Timezone: "Asia/Kolkata"}, now)

	// LAST_7_DAYS = today + 6 prior days, from local midnight of 2026-06-04 IST = 2026-06-03 18:30 UTC.
	want := time.Date(2026, 6, 3, 18, 30, 0, 0, time.UTC)
	if !tr.GetFrom().AsTime().Equal(want) {
		t.Fatalf("from = %v, want %v (local midnight Asia/Kolkata)", tr.GetFrom().AsTime().UTC(), want)
	}
	if h, m := tr.GetFrom().AsTime().UTC().Hour(), tr.GetFrom().AsTime().UTC().Minute(); h == 0 && m == 0 {
		t.Error("from aligned to midnight UTC; project timezone was not applied")
	}
}

// A corrupt/legacy stored reporting_timezone (charset-valid but not loadable, so it
// slips past the proto pattern yet fails tzx.Load) must not fail the render:
// resolveEffectiveWindow logs + records telemetry and falls back to a UTC-aligned
// window. This pins the degrade-don't-fail contract a refactor could silently break.
func TestResolveEffectiveWindow_InvalidTimezoneFallsBackToUTC(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	dash := dbread.Dashboard{DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"}

	tr, _ := resolveEffectiveWindow(context.Background(), dash, DashboardQueryOverrides{Timezone: "Not/A/Zone"}, now)

	// UTC fallback: LAST_7_DAYS = today + 6 prior days, from midnight UTC of 2026-06-04.
	want := startOfDayIn(now.AddDate(0, 0, -6), time.UTC)
	if !tr.GetFrom().AsTime().Equal(want) {
		t.Fatalf("from = %v, want %v (UTC fallback)", tr.GetFrom().AsTime().UTC(), want)
	}
}

func TestResolveEffectiveWindow_UnknownDefaultsNormalize(t *testing.T) {
	now := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	dash := dbread.Dashboard{DefaultTimeRange: "", DefaultGranularity: ""}

	tr, gran := resolveEffectiveWindow(context.Background(), dash, DashboardQueryOverrides{}, now)
	if gran != insightsv1.Granularity_GRANULARITY_DAY {
		t.Fatalf("granularity = %v, want DAY", gran)
	}
	wantFrom := startOfDayIn(now.AddDate(0, 0, -29), time.UTC) // LAST_30_DAYS fallback = today + 29 prior days
	if !tr.GetFrom().AsTime().Equal(wantFrom) {
		t.Fatalf("from = %v, want %v (LAST_30_DAYS)", tr.GetFrom().AsTime(), wantFrom)
	}
}

// New and lost has a bar for each day at least, so on a dashboard by the hour it is asked by day.
func TestTileQuery_NewAndLostByTheHour(t *testing.T) {
	const minute, hour, day = insightsv1.Granularity_GRANULARITY_MINUTE, insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY
	const week, month = insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH
	now := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	window := commonv1.TimeRange_builder{From: timestamppb.New(now.Add(-time.Hour)), To: timestamppb.New(now)}.Build()
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST.Enum(),
		Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build()},
	}.Build()
	for board, want := range map[insightsv1.Granularity]insightsv1.Granularity{minute: day, hour: day, day: day, week: week, month: month} {
		req := TileQuery(spec, window, board, "UTC")
		if got := req.GetGranularity(); got != want {
			t.Errorf("on a dashboard by %s it is asked by %s, want %s", board, got, want)
		}
		if err := protovalidate.Validate(req); err != nil {
			t.Errorf("on a dashboard by %s: %v", board, err)
		}
	}
	spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
	if got := TileQuery(spec, window, hour, "UTC").GetGranularity(); got != hour {
		t.Errorf("a trends chart on a dashboard by the hour is asked by %s", got)
	}
}

func TestRenderDashboard_PreservesOrderAndIncludesMarkdown(t *testing.T) {
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "markdown", Kind: int16(TileKindMarkdown)},
			{ID: "insight-a", Kind: int16(TileKindInsight)},
			{ID: "insight-b", Kind: int16(TileKindInsight)},
		},
	}

	// A nil service is safe: insight tiles have empty InsightQuery, so each fails
	// before its query would run.
	rendered, err := RenderDashboard(context.Background(), nil, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}

	if len(rendered.Tiles) != 3 {
		t.Fatalf("tiles = %d, want 3 (markdown included)", len(rendered.Tiles))
	}
	gotOrder := []string{rendered.Tiles[0].Tile.ID, rendered.Tiles[1].Tile.ID, rendered.Tiles[2].Tile.ID}
	wantOrder := []string{"markdown", "insight-a", "insight-b"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("tile order = %v, want %v", gotOrder, wantOrder)
		}
	}
	if rendered.Tiles[0].Result != nil || rendered.Tiles[0].ErrorMessage != "" {
		t.Fatalf("markdown tile must have no outcome: result=%v err=%q", rendered.Tiles[0].Result, rendered.Tiles[0].ErrorMessage)
	}
	for _, idx := range []int{1, 2} {
		if rendered.Tiles[idx].ErrorMessage == "" {
			t.Fatalf("insight tile %q expected per-tile error message", rendered.Tiles[idx].Tile.ID)
		}
	}
}

func TestRenderDashboard_PerTileRangeCapErrorIsolation(t *testing.T) {
	// Dashboard window GRANULARITY_MINUTE + LAST_30_DAYS violates the MINUTE 6h
	// range cap. The assembled per-tile QueryRequest fails re-validation, so the
	// insight tile surfaces an error_message while the markdown tile and the
	// overall render are unaffected. This guards the per-tile range-cap
	// re-validation path (query.go) that only runs because the window is attached
	// at render time.
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_30_DAYS", DefaultGranularity: "GRANULARITY_MINUTE"},
		Tiles: []dbread.DashboardTile{
			{ID: "insight", Kind: int16(TileKindInsight), InsightQuery: queryJSON},
			{ID: "markdown", Kind: int16(TileKindMarkdown)},
		},
	}

	// A nil service is safe: the insight tile fails at protovalidate (range cap)
	// before its query would run.
	rendered, err := RenderDashboard(context.Background(), nil, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	if len(rendered.Tiles) != 2 {
		t.Fatalf("tiles = %d, want 2", len(rendered.Tiles))
	}

	insight := rendered.Tiles[0]
	if insight.Result != nil {
		t.Errorf("insight tile should have no result, got %v", insight.Result)
	}
	if !strings.Contains(insight.ErrorMessage, "invalid query parameters") {
		t.Errorf("insight tile error = %q, want range-cap validation error", insight.ErrorMessage)
	}

	markdown := rendered.Tiles[1]
	if markdown.Result != nil || markdown.ErrorMessage != "" {
		t.Errorf("markdown tile must have no outcome: result=%v err=%q", markdown.Result, markdown.ErrorMessage)
	}
}

// A stored spec that breaks several rules renders as the first alone.
func TestRenderDashboard_TileErrorNamesTheFirstBrokenRule(t *testing.T) {
	queryJSON, err := SpecMessageToMap(twoBadKinds())
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_30_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     []dbread.DashboardTile{{ID: "insight", Kind: int16(TileKindInsight), InsightQuery: queryJSON}},
	}

	// A nil service is safe: the tile fails validation before its query would run.
	rendered, err := RenderDashboard(context.Background(), nil, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard: %v", err)
	}
	const want = "invalid query parameters: validation error: spec.events[0].event.kind: "
	if got := rendered.Tiles[0].ErrorMessage; !strings.HasPrefix(got, want) {
		t.Errorf("tile error = %q, want one violation, starting %q", got, want)
	}
}

// A stored spec over the size limit renders as that tile's error, and no query is
// sent.
func TestRenderDashboard_RefusesASpecOverTheSizeLimit(t *testing.T) {
	queryJSON, err := SpecMessageToMap(insightstest.OverMaxSize())
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     []dbread.DashboardTile{{ID: "plans", Kind: int16(TileKindInsight), InsightQuery: queryJSON}},
	}
	conn := &recordingConn{}
	rdb := redis.NewClient(&redis.Options{})
	defer rdb.Close()
	rendered, err := RenderDashboard(context.Background(), coreinsights.NewService(coreinsights.NewExecutor(conn), rdb), dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard: %v", err)
	}
	const want = "invalid query parameters: the query is larger than 256 KiB; use fewer events, filters or values"
	if got := rendered.Tiles[0].ErrorMessage; got != want {
		t.Errorf("tile error = %q, want %q", got, want)
	}
	if len(conn.sent) != 0 {
		t.Errorf("sent %d queries, want none", len(conn.sent))
	}
}

// Each way a stored tile is refused logs its warning with the error under the
// same key.
func TestRenderDashboard_LogsATileRefusalWithItsError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	oversized, err := SpecMessageToMap(insightstest.OverMaxSize())
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	invalid, err := SpecMessageToMap(twoBadKinds())
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "undecodable", Kind: int16(TileKindInsight), InsightQuery: map[string]any{"events": "not a list"}},
			{ID: "oversized", Kind: int16(TileKindInsight), InsightQuery: oversized},
			{ID: "invalid", Kind: int16(TileKindInsight), InsightQuery: invalid},
		},
	}
	// A nil service is safe: every tile is refused before its query would run.
	rendered, err := RenderDashboard(context.Background(), nil, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard: %v", err)
	}
	for _, tile := range rendered.Tiles {
		if tile.ErrorReason != commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY {
			t.Errorf("tile %q: reason = %v, want INVALID_INSIGHT_QUERY", tile.Tile.ID, tile.ErrorReason)
		}
	}

	logged := map[string]bool{}
	for line := range strings.Lines(logs.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		tile, _ := record["tile_id"].(string)
		logged[tile] = true
		if _, ok := record["error"]; !ok {
			t.Errorf("tile %q: warning %q has no error attribute", tile, record["msg"])
		}
		if _, ok := record["reason"]; ok {
			t.Errorf("tile %q: warning %q has a reason attribute", tile, record["msg"])
		}
	}
	for _, tile := range []string{"undecodable", "oversized", "invalid"} {
		if !logged[tile] {
			t.Errorf("no warning for tile %q", tile)
		}
	}
}

func TestRenderDashboard_PropagatesContextCancellation(t *testing.T) {
	// A context cancellation / deadline arriving during tile execution must fail
	// the whole RenderDashboard call (so the handler maps it to Canceled/
	// DeadlineExceeded) rather than being masked as a per-tile "query failed" in a
	// 200 response. Guards that the executor wraps the context error, and
	// ExecuteQuery must preserve its identity so renderInsightTile can propagate it.
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "insight", Kind: int16(TileKindInsight), InsightQuery: queryJSON},
		},
	}
	insights := insightsOver(errQueryConn{queryErr: context.Canceled})

	_, err = RenderDashboard(context.Background(), insights, dashboard, DashboardQueryOverrides{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RenderDashboard error = %v, want context.Canceled propagated (not masked as a per-tile failure)", err)
	}
}

func TestRenderDashboard_PropagatesDeadlineExceeded(t *testing.T) {
	// Deadline is the other request-lifecycle error that must fail the whole render
	// (not become a per-tile message), mirroring the cancellation path.
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     []dbread.DashboardTile{{ID: "insight", Kind: int16(TileKindInsight), InsightQuery: queryJSON}},
	}
	insights := insightsOver(errQueryConn{queryErr: context.DeadlineExceeded})

	outOfTime, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	_, err = RenderDashboard(outOfTime, insights, dashboard, DashboardQueryOverrides{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RenderDashboard error = %v, want context.DeadlineExceeded propagated", err)
	}
}

func TestRenderDashboard_MixedOutcomes(t *testing.T) {
	// One render with three insight tiles exercising every per-tile path at once:
	// a missing-query tile, an invalid-spec tile (segmentation + breakdown violates
	// the proto CEL at the per-tile re-validation), and a healthy tile, interleaved
	// with markdown. Order is preserved and no tile poisons another.
	okSpec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
	}.Build()
	okJSON, err := SpecMessageToMap(okSpec)
	if err != nil {
		t.Fatalf("SpecMessageToMap(ok): %v", err)
	}
	// Segmentation does not support breakdowns (proto CEL); this stored spec fails
	// the assembled QueryRequest's re-validation at render time.
	invalidSpec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
		Breakdowns: []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()},
	}.Build()
	invalidJSON, err := SpecMessageToMap(invalidSpec)
	if err != nil {
		t.Fatalf("SpecMessageToMap(invalid): %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "missing", Kind: int16(TileKindInsight)},
			{ID: "md", Kind: int16(TileKindMarkdown)},
			{ID: "invalid", Kind: int16(TileKindInsight), InsightQuery: invalidJSON},
			{ID: "ok", Kind: int16(TileKindInsight), InsightQuery: okJSON},
		},
	}
	insights := insightsOver(scalarConn{value: 7})

	rendered, err := RenderDashboard(context.Background(), insights, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	if got := []string{rendered.Tiles[0].Tile.ID, rendered.Tiles[1].Tile.ID, rendered.Tiles[2].Tile.ID, rendered.Tiles[3].Tile.ID}; got[0] != "missing" || got[1] != "md" || got[2] != "invalid" || got[3] != "ok" {
		t.Fatalf("tile order = %v, want [missing md invalid ok]", got)
	}

	const invalidQuery = commonerrorsv1.ErrorReason_ERROR_REASON_INVALID_INSIGHT_QUERY
	missing := rendered.Tiles[0]
	if missing.Result != nil || missing.ErrorMessage == "" || missing.ErrorReason != invalidQuery {
		t.Errorf("missing tile: want error, got result=%v err=%q (%v)", missing.Result, missing.ErrorMessage, missing.ErrorReason)
	}
	if md := rendered.Tiles[1]; md.Result != nil || md.ErrorMessage != "" || md.ErrorReason != 0 {
		t.Errorf("markdown tile: want no outcome, got result=%v err=%q (%v)", md.Result, md.ErrorMessage, md.ErrorReason)
	}
	if invalid := rendered.Tiles[2]; invalid.Result != nil || !strings.Contains(invalid.ErrorMessage, "invalid query parameters") || invalid.ErrorReason != invalidQuery {
		t.Errorf("invalid tile: want 'invalid query parameters', got result=%v err=%q (%v)", invalid.Result, invalid.ErrorMessage, invalid.ErrorReason)
	}
	if ok := rendered.Tiles[3]; ok.ErrorMessage != "" || ok.ErrorReason != 0 || ok.Result.GetSegmentation().GetTotal() != 7 {
		t.Errorf("ok tile: want total=7 no error, got result=%v err=%q (%v)", ok.Result, ok.ErrorMessage, ok.ErrorReason)
	}

	// The request's rules let this zone through, and Query refuses it.
	rendered, err = RenderDashboard(context.Background(), insights, dashboard, DashboardQueryOverrides{Timezone: "Not/A/Zone"})
	if err != nil {
		t.Fatalf("RenderDashboard in an unknown zone: %v", err)
	}
	if ok := rendered.Tiles[3]; !strings.HasPrefix(ok.ErrorMessage, "invalid query parameters: invalid timezone") || ok.ErrorReason != invalidQuery {
		t.Errorf("ok tile in an unknown zone: got result=%v err=%q (%v)", ok.Result, ok.ErrorMessage, ok.ErrorReason)
	}
}

func TestRenderDashboard_AllMarkdownNoExecutorNeeded(t *testing.T) {
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "a", Kind: int16(TileKindMarkdown)},
			{ID: "b", Kind: int16(TileKindMarkdown)},
		},
	}
	// A nil service is safe: no insight tile runs a query.
	rendered, err := RenderDashboard(context.Background(), nil, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	if len(rendered.Tiles) != 2 {
		t.Fatalf("tiles = %d, want 2", len(rendered.Tiles))
	}
	for _, tile := range rendered.Tiles {
		if tile.Result != nil || tile.ErrorMessage != "" {
			t.Errorf("markdown tile %q must have no outcome", tile.Tile.ID)
		}
	}
}

func TestRenderDashboard_EmptyDashboard(t *testing.T) {
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
	}
	rendered, err := RenderDashboard(context.Background(), nil, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	if len(rendered.Tiles) != 0 {
		t.Fatalf("tiles = %d, want 0", len(rendered.Tiles))
	}
}

func TestRenderDashboard_PartialSuccessIsolatesFailure(t *testing.T) {
	// One tile fails (missing query) while a sibling succeeds with a real Result in
	// the same render; proves per-tile isolation doesn't poison healthy siblings.
	// Guards partial-success isolation.
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "broken", Kind: int16(TileKindInsight)}, // empty InsightQuery gives a per-tile error
			{ID: "ok", Kind: int16(TileKindInsight), InsightQuery: queryJSON},
		},
	}
	insights := insightsOver(scalarConn{value: 42})

	rendered, err := RenderDashboard(context.Background(), insights, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	broken := rendered.Tiles[0]
	if broken.Result != nil || broken.ErrorMessage == "" {
		t.Errorf("broken tile: want error message, got result=%v err=%q", broken.Result, broken.ErrorMessage)
	}
	ok := rendered.Tiles[1]
	if ok.ErrorMessage != "" {
		t.Errorf("ok tile: unexpected error %q", ok.ErrorMessage)
	}
	if ok.Result.GetSegmentation().GetTotal() != 42 {
		t.Errorf("ok tile total = %v, want 42 (sibling failure must not poison it)", ok.Result.GetSegmentation().GetTotal())
	}
}

// oneOverMemory is a ClickHouse on which only the queries for kind need too much memory.
type oneOverMemory struct {
	scalarConn
	kind string
}

func (c oneOverMemory) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	if slices.Contains(args, any(c.kind)) {
		return nil, insightstest.ErrOverMemory
	}
	return c.scalarConn.Query(ctx, sql, args...)
}

// The board loads around a tile that hit its limit, and the tile says what to change.
func TestRenderDashboard_ATileAtItsLimit(t *testing.T) {
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
	}
	for _, kind := range []string{"huge", "small"} {
		query, err := SpecMessageToMap(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
			Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: &kind}.Build()}.Build()},
		}.Build())
		if err != nil {
			t.Fatal(err)
		}
		dashboard.Tiles = append(dashboard.Tiles, dbread.DashboardTile{ID: kind, Kind: int16(TileKindInsight), InsightQuery: query})
	}
	rendered, err := RenderDashboard(t.Context(), insightsOver(oneOverMemory{scalarConn{value: 42}, "huge"}), dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	huge, small := rendered.Tiles[0], rendered.Tiles[1]
	if huge.Result != nil || huge.ErrorMessage != insightstest.TooMuchMemory || huge.ErrorReason != commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY {
		t.Errorf("huge = %v, %q (%v); want %q", huge.Result, huge.ErrorMessage, huge.ErrorReason, insightstest.TooMuchMemory)
	}
	if small.ErrorMessage != "" || small.Result.GetSegmentation().GetTotal() != 42 {
		t.Errorf("small = %v, %q; want 42", small.Result, small.ErrorMessage)
	}
}

// A failure of the server's own says nothing of itself.
func TestRenderDashboard_AFailedQuery(t *testing.T) {
	query, err := SpecMessageToMap(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("view")}.Build()}.Build()},
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     []dbread.DashboardTile{{ID: "tile", Kind: int16(TileKindInsight), InsightQuery: query}},
	}
	rendered, err := RenderDashboard(t.Context(), insightsOver(errQueryConn{queryErr: errors.New("dial tcp 10.0.0.1:9000")}), dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if tile := rendered.Tiles[0]; tile.ErrorMessage != "query failed" || tile.ErrorReason != commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL {
		t.Errorf("tile = %q (%v), want query failed", tile.ErrorMessage, tile.ErrorReason)
	}
}

// slowConn answers each query after 25 seconds.
type slowConn struct{ scalarConn }

func (c slowConn) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	select {
	case <-time.After(25 * time.Second):
		return c.scalarConn.Query(ctx, sql, args...)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A board with more slow tiles than its request has time for still goes out, with those that are done.
func TestRenderDashboard_AnswersInTime(t *testing.T) {
	query, err := SpecMessageToMap(insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("view")}.Build()}.Build()},
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     slices.Repeat([]dbread.DashboardTile{{Kind: int16(TileKindInsight), InsightQuery: query}}, 20),
	}
	insights := coreinsights.NewService(coreinsights.NewExecutor(slowConn{scalarConn{value: 42}}, coreinsights.WithProjectShare(5)), redis.NewClient(&redis.Options{}))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		began := time.Now()
		rendered, err := RenderDashboard(ctx, insights, dashboard, DashboardQueryOverrides{})
		if took := time.Since(began); err != nil || took != 57*time.Second {
			t.Fatalf("after %s: %v; want the board after 57s", took, err)
		}
		done, late := 0, 0
		for _, tile := range rendered.Tiles {
			switch {
			case tile.Result.GetSegmentation().GetTotal() == 42:
				done++
			case strings.HasSuffix(tile.ErrorMessage, "Try again in a moment."): // it got no turn, or was cut short
				late++
			}
		}
		if done != 10 || late != 10 {
			t.Errorf("%d tiles done and %d late, want 10 and 10", done, late)
		}
	})
}

// oneEndless is a ClickHouse that never answers the queries for kind.
type oneEndless struct {
	scalarConn
	kind string
}

func (c oneEndless) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	if slices.Contains(args, any(c.kind)) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.scalarConn.Query(ctx, sql, args...)
}

// The request's own deadline ends the whole board. A tile's is only that tile's.
func TestRenderDashboard_ATileOutOfTime(t *testing.T) {
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
	}
	for _, kind := range []string{"endless", "small"} {
		query, err := SpecMessageToMap(insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
			Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: &kind}.Build()}.Build()},
		}.Build())
		if err != nil {
			t.Fatal(err)
		}
		dashboard.Tiles = append(dashboard.Tiles, dbread.DashboardTile{ID: kind, Kind: int16(TileKindInsight), InsightQuery: query})
	}
	insights := insightsOver(oneEndless{scalarConn{value: 42}, "endless"}) // out here, since a Redis client keeps goroutines
	synctest.Test(t, func(t *testing.T) {
		rendered, err := RenderDashboard(t.Context(), insights, dashboard, DashboardQueryOverrides{})
		if err != nil {
			t.Fatal(err)
		}
		endless, small := rendered.Tiles[0], rendered.Tiles[1]
		if want := "This query didn't finish in time. Try again in a moment."; endless.Result != nil || endless.ErrorMessage != want || endless.ErrorReason != commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_OUT_OF_TIME {
			t.Errorf("endless = %v, %q (%v); want %q", endless.Result, endless.ErrorMessage, endless.ErrorReason, want)
		}
		if small.ErrorMessage != "" || small.Result.GetSegmentation().GetTotal() != 42 {
			t.Errorf("small = %v, %q; want 42", small.Result, small.ErrorMessage)
		}
	})
}

func TestRenderDashboard_UserFlowTile(t *testing.T) {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(),
		UserFlow:    &insightsv1.UserFlowQuery{},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "uf", Kind: int16(TileKindInsight), InsightQuery: queryJSON},
		},
	}
	const login, dashboardPage, logout, end = uint64(1000), uint64(1001), uint64(1002), uint64(192)
	insights := insightsOver(userFlowConn{
		moves: [][]any{
			{uint32(0), uint64(0), uint64(0), uint64(3)},
			{uint32(1), login, dashboardPage, uint64(2)}, {uint32(1), login, logout, uint64(1)},
			{uint32(2), dashboardPage, end, uint64(2)}, {uint32(2), logout, end, uint64(1)},
		},
		names: [][]any{{login, "login"}, {dashboardPage, "dashboard"}, {logout, "logout"}},
	})

	rendered, err := RenderDashboard(context.Background(), insights, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	if len(rendered.Tiles) != 1 {
		t.Fatalf("tiles = %d, want 1", len(rendered.Tiles))
	}
	tile := rendered.Tiles[0]
	if tile.ErrorMessage != "" {
		t.Fatalf("unexpected error: %q", tile.ErrorMessage)
	}
	result := tile.Result.GetUserFlow()
	if result == nil {
		t.Fatal("expected UserFlow result")
	}
	if len(result.GetLinks()) != 2 || result.GetTotal() != 3 || result.GetNodes()[0].GetLabel() != "login" {
		t.Fatalf("got %v, want two links from login and 3 sessions", result)
	}
}

type topKConn struct {
	driver.Conn
	rows [][3]any // dim_value, is_others, value
}

func (c topKConn) Query(_ context.Context, _ string, _ ...any) (driver.Rows, error) {
	return &topKRows{rows: c.rows}, nil
}

type topKRows struct {
	driver.Rows
	rows [][3]any
	idx  int
}

func (r *topKRows) Next() bool { return r.idx < len(r.rows) }

func (r *topKRows) Scan(dest ...any) error {
	if len(dest) != 3 {
		return errors.New("topKRows: expected 3 scan destinations")
	}
	row := r.rows[r.idx]
	r.idx++
	*dest[0].(*string) = row[0].(string)
	*dest[1].(*uint8) = row[1].(uint8)
	*dest[2].(*float64) = row[2].(float64)
	return nil
}

func (r *topKRows) Err() error   { return nil }
func (r *topKRows) Close() error { return nil }

// A map tile is the one insight type whose stored spec is rewritten before execution,
// so this proves the spec survives the JSONB round-trip and per-tile revalidation, and
// that the unresolved-country row is dropped on the render path too.
func TestRenderDashboard_MapTile(t *testing.T) {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(),
		Map:         &insightsv1.MapQuery{},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles: []dbread.DashboardTile{
			{ID: "map", Kind: int16(TileKindInsight), InsightQuery: queryJSON},
		},
	}
	insights := insightsOver(topKConn{rows: [][3]any{
		{"US", uint8(0), float64(4)},
		{"", uint8(0), float64(3)},
		{"GB", uint8(0), float64(2)},
	}})

	rendered, err := RenderDashboard(context.Background(), insights, dashboard, DashboardQueryOverrides{})
	if err != nil {
		t.Fatalf("RenderDashboard returned error: %v", err)
	}
	tile := rendered.Tiles[0]
	if tile.ErrorMessage != "" {
		t.Fatalf("unexpected error: %q", tile.ErrorMessage)
	}
	rows := tile.Result.GetTopK().GetRows()
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 (the unresolved-country row should be dropped)", len(rows))
	}
	if rows[0].GetDimensionValue() != "US" || rows[1].GetDimensionValue() != "GB" {
		t.Errorf("rows = %v", rows)
	}
}

// sleepUntil moves a synctest bubble's clock, which starts at midnight UTC on
// 2000-01-01, on to a later time that day.
func sleepUntil(hour, minute, second int) {
	time.Sleep(time.Until(time.Date(2000, 1, 1, hour, minute, second, 0, time.UTC)))
}

// pageViewQuery renders a board whose one tile counts page views matching filters
// by day, and returns the query that tile sent.
func pageViewQuery(t *testing.T, overrides DashboardQueryOverrides, filters ...*commonv1.PropertyFilter) sentQuery {
	t.Helper()
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view"), Filters: filters}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
		},
	}.Build()
	queryJSON, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatalf("SpecMessageToMap: %v", err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_7_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     []dbread.DashboardTile{{ID: "page-views", Kind: int16(TileKindInsight), InsightQuery: queryJSON}},
	}
	conn := &recordingConn{}
	// Closed before the synctest bubble ends, which fails on the goroutines go-redis starts.
	rdb := redis.NewClient(&redis.Options{})
	defer rdb.Close()
	insights := coreinsights.NewService(coreinsights.NewExecutor(conn), rdb)
	rendered, err := RenderDashboard(context.Background(), insights, dashboard, overrides)
	if err != nil {
		t.Fatalf("RenderDashboard: %v", err)
	}
	if msg := rendered.Tiles[0].ErrorMessage; msg != "" {
		t.Fatalf("tile error: %s", msg)
	}
	if len(conn.sent) != 1 {
		t.Fatalf("tile sent %d queries, want 1", len(conn.sent))
	}
	return conn.sent[0]
}

// ClickHouse's query cache answers only a repeat of the same query, so views within
// a minute share an answer only if their tiles send the same one.
func TestRenderDashboard_ViewsWithinAMinuteSendTheSameQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// No rollup serves a filter, so the tile reads raw events.
		filter := commonv1.PropertyFilter_builder{
			Property: proto.String("$browser"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String("Chrome"),
		}.Build()

		sleepUntil(12, 34, 5)
		first := pageViewQuery(t, DashboardQueryOverrides{}, filter)
		if !strings.Contains(first.sql, "FROM events") {
			t.Fatalf("tile doesn't read raw events: %s", first.sql)
		}

		sleepUntil(12, 34, 55)
		if again := pageViewQuery(t, DashboardQueryOverrides{}, filter); !reflect.DeepEqual(again, first) {
			t.Errorf("view at 12:34:55 sent %v, want what the one at 12:34:05 sent: %v", again, first)
		}

		sleepUntil(12, 35, 0)
		if next := pageViewQuery(t, DashboardQueryOverrides{}, filter); reflect.DeepEqual(next, first) {
			t.Error("view at 12:35:00 sent the query of 12:34, want a window that has moved on")
		}
	})
}

// The daily rollup holds whole days, so it serves a window ending mid-day only when
// that end isn't before the clock ExecuteQuery is given.
func TestRenderDashboard_DefaultWindowReadsTheDailyRollup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sleepUntil(12, 34, 50)
		if got := pageViewQuery(t, DashboardQueryOverrides{}); !strings.Contains(got.sql, "FROM dashboard_event_rollup_daily") {
			t.Errorf("unfiltered day tile doesn't read the daily rollup: %s", got.sql)
		}
	})
}

// A picked range keeps its own ends, and the exact clock: one that ended 20 seconds
// ago is past, so the daily rollup, whose last day runs on, must not serve it.
func TestRenderDashboard_PickedRangeIsUnchanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sleepUntil(12, 34, 50)
		from := time.Date(1999, 12, 30, 0, 0, 0, 0, time.UTC)
		to := time.Now().Add(-20*time.Second - 250*time.Millisecond)
		got := pageViewQuery(t, DashboardQueryOverrides{
			TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
		})
		if !strings.Contains(got.sql, "FROM events") {
			t.Errorf("a range that has ended doesn't read raw events: %s", got.sql)
		}
		for _, want := range []time.Time{from, to} {
			if !slices.Contains(got.args, any(want.UnixMilli())) {
				t.Errorf("args %v don't hold the picked %s (%d ms)", got.args, want.UTC(), want.UnixMilli())
			}
		}
	})
}
