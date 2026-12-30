package insights_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// A chart of 10 events, one of any kind, filtered by a list of 1,000 ids, runs under the
// server's default max_query_size, and answers as the list of the 3 ids that have events does.
func TestIntegrationTrendsUnionLongFilterList(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_union_long_list"

	var maxQuerySize uint64
	if err := ch.Conn.QueryRow(ctx, "SELECT toUInt64(getSetting('max_query_size'))").Scan(&maxQuerySize); err != nil {
		t.Fatalf("read max_query_size: %v", err)
	}
	if maxQuerySize != 262144 {
		t.Fatalf("max_query_size is %d, want ClickHouse's default 262144", maxQuerySize)
	}

	ids := orderIDs(1000)
	matching := []string{ids[0], ids[500], ids[999]}
	start := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)
	var events []testutil.Event
	for k := 1; k < 10; k++ {
		for j, id := range append(slices.Clone(matching), "other-1", "other-2") {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: fmt.Sprintf("u%d", j),
				Kind: fmt.Sprintf("k%d", k), SessionID: uuid.NewString(), Custom: map[string]string{"order_id": id},
				OccurTime: start.Add(time.Duration(j%2)*24*time.Hour + time.Duration(k)*time.Minute),
			})
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	chart := func(values []string) []string {
		t.Helper()
		resp, err := insights.ExecuteQuery(ctx, executor, projectID, trendsChart(unionEvents(10), inFilter("order_id", values)), time.Now())
		if err != nil {
			t.Fatalf("ExecuteQuery with %d ids: %v", len(values), err)
		}
		return seriesPoints(resp.GetTrends().GetSeries())
	}
	long, short := chart(ids), chart(matching)
	if len(short) != 18 {
		t.Fatalf("the 3 ids' chart has %d series, want 18, two per kind:\n%v", len(short), short)
	}
	if !reflect.DeepEqual(long, short) {
		t.Errorf("series:\n1,000 ids %v\n3 ids     %v", long, short)
	}
}

// eventPoints maps each event index of series to its points other than 0, named by kind,
// breakdown and time.
func eventPoints(series []*insightsv1.TrendSeries) map[int32][]string {
	out := map[int32][]string{}
	for _, s := range series {
		var breakdown []string
		for k, v := range s.GetBreakdown() {
			breakdown = append(breakdown, k+"="+v)
		}
		slices.Sort(breakdown)
		for _, p := range s.GetPoints() {
			if p.GetValue() == 0 {
				continue
			}
			out[s.GetEventIndex()] = append(out[s.GetEventIndex()], fmt.Sprintf("%s|%s|%s=%v",
				s.GetEventKind(), strings.Join(breakdown, ","), p.GetTime().AsTime().UTC().Format("01-02T15"), p.GetValue()))
		}
	}
	for _, points := range out {
		slices.Sort(points)
	}
	return out
}

// A chart of several events, one of any kind, reads one branch per event, and each event's
// series match a chart of that event alone, which a statement of its own answers.
func TestIntegrationTrendsUnionMatchesEachEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_union_each_event"

	now := time.Now().UTC()
	for _, p := range []struct{ id, plan string }{{"alice", "pro"}, {"bob", "free"}} {
		if err := ch.Conn.Exec(ctx,
			`INSERT INTO profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			p.id, projectID, p.id+"_ext", `{"plan":"`+p.plan+`"}`, uint8(0), now, now, now,
		); err != nil {
			t.Fatalf("insert profile %s: %v", p.id, err)
		}
	}

	text := func(v string) chcol.Variant { return chcol.NewVariantWithType(v, "String") }
	seed := []struct {
		distinctID, kind, screen, version string
		bot                               bool
	}{
		{"alice", "view", "Home", "2.0", false},
		{"alice", "view", "Cart", "2.0", false},
		{"alice", "buy", "", "2.0", false},
		{"bob", "view", "Home", "1.9", false},
		{"bob", "view", "Settings", "2.0", false},
		{"bob", "buy", "", "1.9", false},
		{"cookieless-c1", "view", "Home", "2.0", false},
		{"cookieless-c1", "view", "Cart", "2.0", false},
		{"botty", "view", "Home", "2.0", true},
		{"botty", "buy", "", "2.0", true},
		{"carol", "signup", "", "2.0", false},
	}
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	start := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC)
	for i, e := range seed {
		auto := map[string]chcol.Variant{"$appVersion": text(e.version)}
		if e.bot {
			auto["$bot"] = chcol.NewVariantWithType(true, "Bool")
			auto["$platform"] = text("web")
		}
		custom := map[string]chcol.Variant{}
		if e.screen != "" {
			custom["screenName"] = text(e.screen)
		}
		at := start.Add(time.Duration(i%2)*24*time.Hour + time.Duration(i%3)*time.Hour)
		if err := batch.Append(chq.PrepareEventInsertArgs(
			uuid.NewString(), projectID, e.distinctID, e.kind, auto, custom, at, uuid.NewString(),
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	unique := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	equals := func(property, value string, source commonv1.PropertySource) *commonv1.PropertyFilter {
		return commonv1.PropertyFilter_builder{
			Property: proto.String(property),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String(value),
			Source:   source.Enum(),
		}.Build()
	}
	group := func(f *commonv1.PropertyFilter) []*insightsv1.FilterGroup {
		return []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
			Operator: commonv1.LogicalOperator_LOGICAL_OPERATOR_AND.Enum(),
			Filters:  []*commonv1.PropertyFilter{f},
		}.Build()}
	}
	homeViews := insightsv1.EventQuery_builder{
		Event: commonv1.EventFilter_builder{
			Kind:    proto.String("view"),
			Filters: []*commonv1.PropertyFilter{equals("screenName", "Home", commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED)},
		}.Build(),
		Aggregation: total.Enum(),
	}.Build()

	for _, c := range []struct {
		name      string
		events    []*insightsv1.EventQuery
		groups    []*insightsv1.FilterGroup
		breakdown string
		bots      bool
	}{
		{
			name:      "copied columns",
			events:    []*insightsv1.EventQuery{eventRow("", total), eventRow("view", total)},
			groups:    group(equals("$appVersion", "2.0", commonv1.PropertySource_PROPERTY_SOURCE_UNSPECIFIED)),
			breakdown: "screenName",
		},
		{
			name:   "mixed aggregations",
			events: []*insightsv1.EventQuery{eventRow("", total), eventRow("view", unique), eventRow("buy", unique)},
		},
		{
			name:   "bots included",
			events: []*insightsv1.EventQuery{eventRow("", total), eventRow("buy", total)},
			bots:   true,
		},
		{
			name:   "profile filter",
			events: []*insightsv1.EventQuery{eventRow("", unique), eventRow("view", total)},
			groups: group(equals("plan", "pro", commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)),
		},
		{
			name:   "event filter",
			events: []*insightsv1.EventQuery{eventRow("", total), homeViews, eventRow("buy", total)},
		},
		{
			name:      "every kind apart and together",
			events:    []*insightsv1.EventQuery{eventRow("", unique), together(eventRow("", unique)), eventRow("view", total)},
			breakdown: "screenName",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			chart := func(events ...*insightsv1.EventQuery) map[int32][]string {
				t.Helper()
				spec := insightsv1.InsightQuerySpec_builder{
					InsightType:  insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
					Events:       events,
					FilterGroups: c.groups,
					IncludeBots:  proto.Bool(c.bots),
				}.Build()
				if c.breakdown != "" {
					// Above the number of values, so no value goes to $others.
					spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String(c.breakdown)}.Build()})
					spec.SetBreakdownLimit(10)
				}
				req := insightsv1.QueryRequest_builder{
					Spec: spec,
					TimeRange: commonv1.TimeRange_builder{
						From: timestamppb.New(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
						To:   timestamppb.New(time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)),
					}.Build(),
					// Hours keep every chart off the daily rollup: each reads events.
					Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
				}.Build()
				resp, err := insights.ExecuteQuery(ctx, executor, projectID, req, time.Now())
				if err != nil {
					t.Fatalf("ExecuteQuery of %d events: %v", len(events), err)
				}
				return eventPoints(resp.GetTrends().GetSeries())
			}
			all := chart(c.events...)
			for i, ev := range c.events {
				alone := chart(ev)[0]
				if len(alone) == 0 {
					t.Fatalf("event %d alone has no points", i)
				}
				if got := all[int32(i)]; !reflect.DeepEqual(got, alone) {
					t.Errorf("event %d:\n with the others %v\n alone           %v", i, got, alone)
				}
			}
		})
	}
}

// explainPlan returns ClickHouse's EXPLAIN of the given kind for sql.
func explainPlan(ctx context.Context, t *testing.T, conn driver.Conn, kind, sql string, args []any) string {
	t.Helper()
	rows, err := conn.Query(ctx, "EXPLAIN "+kind+" "+sql, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	return plan.String()
}

// The branches of a chart of 10 events, one of any kind, share their rows, but each reads events
// on its own: by its kind in the table's key where it has one, and passing on only the columns it
// uses, though the rows they share are every column. A change in how ClickHouse plans the shared
// rows could undo either without changing a result.
func TestIntegrationTrendsUnionPrunesByKind(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_union_prunes"
	var events []testutil.Event
	for k := 1; k < 10; k++ {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: "u1", Kind: fmt.Sprintf("k%d", k),
			SessionID: uuid.NewString(), Custom: map[string]string{"order_id": "x"},
			OccurTime: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	q, err := insights.BuildTrendsQuery(trendsChart(unionEvents(10), inFilter("order_id", orderIDs(1000))), projectID)
	if err != nil {
		t.Fatalf("BuildTrendsQuery: %v", err)
	}
	plan := explainPlan(ctx, t, ch.Conn, "indexes = 1", q.SQL(), q.Args())
	if got := strings.Count(plan, "ReadFromMergeTree"); got != 10 {
		t.Errorf("events is read %d times, want 10, once per event:\n%s", got, plan)
	}
	for k := 1; k < 10; k++ {
		if want := fmt.Sprintf("kind in ['k%d', 'k%d']", k, k); !strings.Contains(plan, want) {
			t.Errorf("no read selects granules by %s:\n%s", want, plan)
		}
	}
	// A step's columns follow "Output: ", after the plan's tree drawing.
	outputs := 0
	for line := range strings.Lines(plan) {
		_, columns, ok := strings.Cut(line, "Output: ")
		if !ok {
			continue
		}
		outputs++
		for _, unused := range []string{"auto_properties", "session_id"} {
			if strings.Contains(columns, unused) {
				t.Errorf("a step passes on %s, which no branch uses: %s", unused, line)
			}
		}
	}
	if outputs < 10 {
		t.Errorf("the plan lists the columns of %d steps, want one per read at least:\n%s", outputs, plan)
	}
}
