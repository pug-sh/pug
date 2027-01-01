package insights

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// countedConn counts the queries that reach ClickHouse.
type countedConn struct {
	driver.Conn
	n atomic.Int64
}

func (c *countedConn) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	c.n.Add(1)
	return c.Conn.Query(ctx, sql, args...)
}

func newStoredOnClickHouse(t *testing.T) (*Service, *countedConn) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	conn := &countedConn{Conn: testutil.SetupClickHouse(t).Conn}
	svc := NewService(NewExecutor(conn), testutil.SetupRedis(t).Client)
	svc.pace = longRuns
	return svc, conn
}

func view(user, country, session string, at time.Time) testutil.Event {
	return testutil.Event{
		EventID: uuid.NewString(), ProjectID: "proj", DistinctID: user, Kind: "view", SessionID: session,
		Auto: map[string]string{"$country": country}, OccurTime: at,
	}
}

func eventQueries(kinds ...string) []*insightsv1.EventQuery {
	var out []*insightsv1.EventQuery
	for _, kind := range kinds {
		out = append(out, insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build())
	}
	return out
}

// askAt is total with another spec.
func askAt(now time.Time, spec *insightsv1.InsightQuerySpec) *insightsv1.QueryRequest {
	req := total(now, 0)
	req.SetSpec(spec)
	return req
}

// everyInsight is a question of each insight type, by its name, and one of each other way that trends and retention run.
func everyInsight() map[string]*insightsv1.InsightQuerySpec {
	specs := map[insightsv1.InsightType]*insightsv1.InsightQuerySpec{
		insightsv1.InsightType_INSIGHT_TYPE_TRENDS: insightsv1.InsightQuerySpec_builder{
			Events:     eventQueries("view", "buy"),
			Breakdowns: []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()},
		}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION: insightsv1.InsightQuerySpec_builder{Events: eventQueries("view")}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL: insightsv1.InsightQuerySpec_builder{
			Events: eventQueries("view", "buy"), IncludeStepTiming: proto.Bool(true),
		}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION: insightsv1.InsightQuerySpec_builder{Events: eventQueries("view", "view")}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW: insightsv1.InsightQuerySpec_builder{UserFlow: &insightsv1.UserFlowQuery{}}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_TOP_K: insightsv1.InsightQuerySpec_builder{
			TopK: insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum()}.Build(),
		}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_MAP: insightsv1.InsightQuerySpec_builder{Map: &insightsv1.MapQuery{}}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS: insightsv1.InsightQuerySpec_builder{Session: insightsv1.SessionQuery_builder{
			Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS, insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION},
		}.Build()}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE:  insightsv1.InsightQuerySpec_builder{Events: eventQueries("view")}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN:    insightsv1.InsightQuerySpec_builder{Events: eventQueries("view")}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR: insightsv1.InsightQuerySpec_builder{Events: eventQueries("view")}.Build(),
		insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST: insightsv1.InsightQuerySpec_builder{Events: eventQueries("view")}.Build(),
	}
	spent := eventQueries("view", "buy")
	spent[1].SetAggregation(insightsv1.AggregationType_AGGREGATION_TYPE_SUM)
	spent[1].SetAggregationProperty("amount")
	asks := map[string]*insightsv1.InsightQuerySpec{
		"a split funnel": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(), Events: eventQueries("view", "buy"),
			Breakdowns: []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()}, IncludeStepTiming: proto.Bool(true),
		}.Build(),
		"a funnel by try": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(), Events: eventQueries("view", "buy"),
			SameProperties: []string{"$country"}, IncludeStepTiming: proto.Bool(true),
		}.Build(),
		"a funnel over time": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_FUNNEL.Enum(), Events: eventQueries("view", "buy"), IncludePoints: proto.Bool(true),
		}.Build(),
		"nested totals": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: eventQueries("view"),
			Breakdowns: []*insightsv1.Breakdown{
				insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build(),
				insightsv1.Breakdown_builder{Property: proto.String("$os")}.Build(),
			},
			NestBreakdowns: proto.Bool(true),
		}.Build(),
		"a usual range": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: eventQueries("view"), IncludeUsualRange: proto.Bool(true),
		}.Build(),
		"lifetime value": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(), Events: spent,
			RetentionMeasure: insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON.Enum(),
		}.Build(),
		"return on ad spend": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(), Events: spent,
			RetentionMeasure: insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND.Enum(),
			RetentionSpend:   insightsv1.RetentionSpend_builder{Event: spent[1].GetEvent(), AmountProperty: proto.String("amount")}.Build(),
		}.Build(),
		"who came back since the first time ever": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(), Events: eventQueries("view", "view"),
			RetentionJoin: insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER.Enum(),
		}.Build(),
		"who came back on some days": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(), Events: eventQueries("view", "view"),
			RetentionDayRanges: []*insightsv1.RetentionDayRange{insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(1), LastDay: proto.Int32(3)}.Build()},
		}.Build(),
	}
	for typ, spec := range specs {
		spec.SetInsightType(typ)
		asks[typ.String()] = spec
	}
	return asks
}

func TestIntegration_AStoredAnswerIsTheRunsAnswer(t *testing.T) {
	svc, conn := newStoredOnClickHouse(t)
	ctx := t.Context()
	for i, user := range []string{"ada", "bo", "cy"} {
		for n := range i + 1 {
			at := storedNow.AddDate(0, 0, -n-1)
			session := uuid.NewString()
			seen := view(user, []string{"IN", "US", "DE"}[i], session, at)
			bought := seen
			bought.EventID, bought.Kind, bought.OccurTime = uuid.NewString(), "buy", at.Add(time.Minute)
			testutil.InsertEvents(ctx, t, conn.Conn, seen, bought)
		}
	}

	asks := everyInsight()
	for value, name := range insightsv1.InsightType_name {
		if asks[name] == nil && insightsv1.InsightType(value) != insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED {
			t.Errorf("this test asks nothing of %s", name)
		}
	}
	for name, spec := range asks {
		t.Run(name, func(t *testing.T) {
			req := askAt(storedNow, spec)
			made, err := svc.Query(ctx, "proj", req, storedNow)
			if err != nil {
				t.Fatal(err)
			}

			before := conn.n.Load()
			req.SetMaxAge(durationpb.New(24 * time.Hour))
			stored, err := svc.Query(ctx, "proj", req, storedNow)
			if err != nil {
				t.Fatal(err)
			}
			if n := conn.n.Load() - before; n != 0 || !stored.HasComputedAt() {
				t.Fatalf("the stored answer took %d queries, made at %s", n, stored.GetComputedAt().AsTime())
			}
			if !proto.Equal(stored, made) {
				t.Errorf("stored = %v\nmade = %v", stored, made)
			}

			req.ClearMaxAge()
			live, err := svc.Query(ctx, "proj", req, storedNow)
			if err != nil {
				t.Fatal(err)
			}
			stored.ClearComputedAt()
			if !proto.Equal(stored, live) || proto.Size(live) == 0 {
				t.Errorf("stored = %v\nlive = %v", stored, live)
			}
		})
	}
}

// counted asks for the views with a country. The filter keeps it off the rollup.
func counted(now time.Time) *insightsv1.QueryRequest {
	return askAt(now, insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events:      eventQueries("view"),
		FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{
			Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IS_SET.Enum(),
			}.Build()},
		}.Build()},
	}.Build())
}

// A copy of an event counts until ClickHouse merges it away. The next refresh then no longer
// counts it.
func TestIntegration_ARefreshDropsACopiedEvent(t *testing.T) {
	svc, conn := newStoredOnClickHouse(t)
	ctx := t.Context()
	// Or ClickHouse may merge the copy away before the first refresh.
	if err := conn.Exec(ctx, "SYSTEM STOP MERGES events"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Exec(context.Background(), "SYSTEM START MERGES events") })
	event := view("ada", "IN", uuid.NewString(), storedNow.AddDate(0, 0, -1))
	testutil.InsertEvents(ctx, t, conn.Conn, event)
	testutil.InsertEvents(ctx, t, conn.Conn, event)

	refreshed := func(now time.Time) float64 {
		t.Helper()
		if outcome, _, err := svc.Refresh(ctx, "proj", counted(now), 1, now); err != nil || outcome != OutcomeStored {
			t.Fatalf("Refresh = %v, %v", outcome, err)
		}
		req := counted(now)
		req.SetMaxAge(durationpb.New(24 * time.Hour))
		resp, err := svc.Query(ctx, "proj", req, now)
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetSegmentation().GetTotal()
	}
	if got := refreshed(storedNow); got != 2 {
		t.Fatalf("before the merge = %v, want the event and its copy", got)
	}
	for _, sql := range []string{"SYSTEM START MERGES events", "OPTIMIZE TABLE events FINAL"} {
		if err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if got := refreshed(storedNow.Add(time.Minute)); got != 1 {
		t.Errorf("after the merge = %v, want 1", got)
	}
}

// ClickHouse caches a result for a minute too. One from before an erasure must not be stored
// after it.
func TestIntegration_ARunAfterAnErasureReadsNoCachedResult(t *testing.T) {
	svc, conn := newStoredOnClickHouse(t)
	ctx, mark := t.Context(), uuid.NewString()
	// Every package's tests share the server, whose cache takes in nothing new while it holds 1,024 results.
	if err := conn.Exec(ctx, "SYSTEM DROP QUERY CACHE"); err != nil {
		t.Fatal(err)
	}
	svc.executor = marked(svc.executor, mark)
	ask := func() float64 {
		t.Helper()
		resp, err := svc.Query(ctx, "proj", counted(storedNow), storedNow)
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetSegmentation().GetTotal()
	}
	testutil.InsertEvents(ctx, t, conn.Conn, view("ada", "IN", uuid.NewString(), storedNow.AddDate(0, 0, -1)))
	if got := ask(); got != 1 {
		t.Fatalf("count = %v, want 1", got)
	}
	testutil.InsertEvents(ctx, t, conn.Conn, view("bo", "IN", uuid.NewString(), storedNow.AddDate(0, 0, -1)))
	if got := ask(); got != 1 {
		t.Fatalf("count = %v, want ClickHouse's cached 1", got)
	}
	if err := svc.tiles.Erase(ctx, "proj"); err != nil {
		t.Fatal(err)
	}
	if got := ask(); got != 2 {
		t.Errorf("count after an erasure = %v, want 2", got)
	}
	queries := logged(t, conn.Conn, mark)
	if len(queries) != 3 {
		t.Fatalf("ClickHouse ran %d queries, want 3", len(queries))
	}
	wantLimits(t, queries[2], queryTimeout)
}

func TestIntegration_RefreshIsGentle(t *testing.T) {
	svc, conn := newStoredOnClickHouse(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cores, err := svc.Cores(ctx)
	if err != nil || cores < 1 {
		t.Fatalf("Cores = %d, %v", cores, err)
	}
	mark := uuid.NewString()
	svc.executor = marked(svc.executor, mark)
	if outcome, _, err := svc.Refresh(ctx, "proj", counted(storedNow), 3, storedNow); err != nil || outcome != OutcomeStored {
		t.Fatalf("Refresh = %v, %v", outcome, err)
	}

	queries := logged(t, conn.Conn, mark)
	if len(queries) != 1 {
		t.Fatalf("ClickHouse ran %d queries, want 1", len(queries))
	}
	for name, want := range map[string]string{"max_threads": "3", "enable_reads_from_query_cache": "0", "enable_writes_to_query_cache": "0"} {
		if got := queries[0].settings[name]; got != want {
			t.Errorf("%s = %q, want %s", name, got, want)
		}
	}
	wantLimits(t, queries[0], 2*time.Minute)
}
