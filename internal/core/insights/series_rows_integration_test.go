package insights_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// trendsPath is one way ExecuteQuery can answer a trends request.
type trendsPath struct {
	name     string
	executor *insights.Executor
	gran     insightsv1.Granularity
	timezone string
	served   func(*insightsv1.QueryRequest, time.Time) bool
}

func trendsPaths(ch *testutil.TestClickHouse) []trendsPath {
	daily := insights.NewExecutor(ch.Conn)
	halfHour := insights.NewExecutor(ch.Conn, insights.WithRollup30m(true))
	raw := func(req *insightsv1.QueryRequest, now time.Time) bool { return !insights.DailyRollupServes(req, now) }
	return []trendsPath{
		{"daily rollup", daily, insightsv1.Granularity_GRANULARITY_DAY, "", insights.DailyRollupServes},
		{"30m rollup", halfHour, insightsv1.Granularity_GRANULARITY_DAY, "UTC", insights.Rollup30mServes},
		// Hours are finer than the daily rollup, so the raw builders answer.
		{"raw", daily, insightsv1.Granularity_GRANULARITY_HOUR, "", raw},
	}
}

func eventRow(kind string, agg insightsv1.AggregationType) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{
		Event:       commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build(),
		Aggregation: agg.Enum(),
	}.Build()
}

// together has ev, an event of any kind, count every kind in one series.
func together(ev *insightsv1.EventQuery) *insightsv1.EventQuery {
	ev.SetCombineKinds(true)
	return ev
}

// withoutEmptyFilters is req with its events of any kind written the other way: with no filter, in place of an empty one.
func withoutEmptyFilters(req *insightsv1.QueryRequest) *insightsv1.QueryRequest {
	out := proto.CloneOf(req)
	for _, ev := range out.GetSpec().GetEvents() {
		if ev.GetEvent().GetKind() == "" && len(ev.GetEvent().GetFilters()) == 0 {
			ev.ClearEvent()
		}
	}
	return out
}

func rowsReq(p trendsPath, breakdown string, limit int32, rows ...*insightsv1.EventQuery) *insightsv1.QueryRequest {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      rows,
	}.Build()
	if breakdown != "" {
		spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String(breakdown)}.Build()})
		spec.SetBreakdownLimit(limit)
	}
	return insightsv1.QueryRequest_builder{
		Spec: spec,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
			To:   timestamppb.New(time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)),
		}.Build(),
		Granularity: p.gran.Enum(),
		Timezone:    proto.String(p.timezone),
	}.Build()
}

// seriesName is a series' event index, kind and breakdown value, and "-" for
// an index the series doesn't carry.
func seriesName(s *insightsv1.TrendSeries) string {
	index := "-"
	if s.HasEventIndex() {
		index = strconv.Itoa(int(s.GetEventIndex()))
	}
	return fmt.Sprintf("%s:%s|%s", index, s.GetEventKind(), s.GetBreakdown()["$country"])
}

// seriesPoints names each series with its points in time order, sorted so the
// comparison ignores series order.
func seriesPoints(series []*insightsv1.TrendSeries) []string {
	out := make([]string, 0, len(series))
	for _, s := range series {
		points := make([]string, 0, len(s.GetPoints()))
		for _, p := range s.GetPoints() {
			points = append(points, fmt.Sprintf("%s=%v", p.GetTime().AsTime().UTC().Format("01-02T15"), p.GetValue()))
		}
		out = append(out, seriesName(s)+"|"+strings.Join(points, ","))
	}
	slices.Sort(out)
	return out
}

// seriesTotals sums each series' points under its name.
func seriesTotals(series []*insightsv1.TrendSeries) map[string]float64 {
	out := map[string]float64{}
	for _, s := range series {
		for _, p := range s.GetPoints() {
			out[seriesName(s)] += p.GetValue()
		}
	}
	return out
}

func queryTrends(ctx context.Context, t *testing.T, p trendsPath, projectID string, req *insightsv1.QueryRequest) []*insightsv1.TrendSeries {
	t.Helper()
	now := time.Now()
	if !p.served(req, now) {
		t.Fatalf("%s doesn't serve this request", p.name)
	}
	resp, err := insights.ExecuteQuery(ctx, p.executor, projectID, req, now)
	if err != nil {
		t.Fatalf("ExecuteQuery: %v", err)
	}
	return resp.GetTrends().GetSeries()
}

// TestIntegrationTrendsRowsOfOneEvent asks for one event twice, counted two
// ways, on every path that answers trends.
func TestIntegrationTrendsRowsOfOneEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_rows_one_event"
	at := func(day, hour, minute int) time.Time { return time.Date(2024, 1, day, hour, minute, 0, 0, time.UTC) }
	var events []testutil.Event
	for _, e := range []struct {
		user string
		at   time.Time
	}{
		{"alice", at(1, 10, 0)}, {"alice", at(1, 10, 20)}, {"bob", at(1, 10, 40)}, {"alice", at(2, 10, 0)},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: e.user, Kind: "page_view",
			SessionID: uuid.NewString(), OccurTime: e.at,
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	unique := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	for _, p := range trendsPaths(ch) {
		t.Run(p.name, func(t *testing.T) {
			req := rowsReq(p, "", 0, eventRow("page_view", total), eventRow("page_view", unique))
			bucket := "01-01T00"
			later := "01-02T00"
			if p.gran == insightsv1.Granularity_GRANULARITY_HOUR {
				bucket, later = "01-01T10", "01-02T10"
			}
			want := []string{
				fmt.Sprintf("0:page_view||%s=3,%s=1", bucket, later),
				fmt.Sprintf("1:page_view||%s=2,%s=1", bucket, later),
			}
			if got := seriesPoints(queryTrends(ctx, t, p, projectID, req)); !reflect.DeepEqual(got, want) {
				t.Errorf("series:\n got %v\nwant %v", got, want)
			}
		})
	}

	// The paths left: an event with no kind (raw, one branch per event), one
	// event, and a session metric.
	daily := trendsPaths(ch)[0]
	for _, c := range []struct {
		name string
		req  *insightsv1.QueryRequest
		want []string
	}{
		{
			"all events and one of them",
			rowsReq(daily, "", 0, eventRow("", total), eventRow("page_view", unique)),
			[]string{"0:page_view||01-01T00=3,01-02T00=1", "1:page_view||01-01T00=2,01-02T00=1"},
		},
		{
			"one event",
			rowsReq(trendsPaths(ch)[2], "", 0, eventRow("page_view", unique)),
			[]string{"0:page_view||01-01T10=2,01-02T10=1"},
		},
		{
			"sessions",
			func() *insightsv1.QueryRequest {
				req := rowsReq(daily, "", 0)
				req.GetSpec().SetSession(insightsv1.SessionQuery_builder{
					Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum(),
				}.Build())
				return req
			}(),
			[]string{"0:$session||01-01T00=3,01-02T00=1"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, err := insights.ExecuteQuery(ctx, daily.executor, projectID, c.req, time.Now())
			if err != nil {
				t.Fatalf("ExecuteQuery: %v", err)
			}
			if got := seriesPoints(resp.GetTrends().GetSeries()); !reflect.DeepEqual(got, c.want) {
				t.Errorf("series:\n got %v\nwant %v", got, c.want)
			}
		})
	}
}

// An event of any kind that combines its kinds has one series, whichever path answers. Whoever did two kinds counts
// once in it, where the series per kind, added up, would count them twice.
func TestIntegrationTrendsOfEveryKindTogether(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_every_kind"
	var events []testutil.Event
	for i, e := range []struct {
		day                 int
		user, kind, country string
	}{
		{1, "alice", "page_view", "IN"}, {1, "alice", "page_view", "IN"}, {1, "alice", "page_view", "IN"},
		{1, "alice", "signup", "US"}, {1, "alice", "click", "US"},
		{1, "bob", "signup", "US"}, {1, "bob", "click", "US"}, {1, "bob", "click", "US"},
		{1, "carol", "signup", "DE"}, {1, "carol", "click", "DE"},
		{1, "carol", "signup", "FR"}, {1, "carol", "click", "FR"},
		{1, "cookieless-1", "page_view", "DE"},
		{1, "bot", "page_view", "FR"},
		{2, "alice", "click", "IN"},
	} {
		auto := map[string]string{"$country": e.country}
		if e.user == "bot" {
			auto["$bot"] = "true"
		}
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: e.user, Kind: e.kind, SessionID: uuid.NewString(),
			Auto: auto, OccurTime: time.Date(2024, 1, e.day, 10, i, 0, 0, time.UTC),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	unique := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	perUser := insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG
	for _, c := range []struct {
		name   string
		by     string
		events []*insightsv1.EventQuery
		want   []string // d1 and d2 are the two days
	}{
		{"events", "", []*insightsv1.EventQuery{together(eventRow("", total))}, []string{"0:||d1=13,d2=1"}},
		{"people", "", []*insightsv1.EventQuery{together(eventRow("", unique))}, []string{"0:||d1=3,d2=1"}},
		{"events per person", "", []*insightsv1.EventQuery{together(eventRow("", perUser))}, []string{"0:||d1=4,d2=1"}},
		{
			"events by country", "$country", []*insightsv1.EventQuery{together(eventRow("", total))},
			[]string{"0:|$others|d1=8,d2=1", "0:|US|d1=5"},
		},
		{
			// Two people came from the US on one day and one from India on each day. By kind, the US would have four.
			// Behind India are three people, one of whom, carol, came from two countries.
			"people by country", "$country", []*insightsv1.EventQuery{together(eventRow("", unique))},
			[]string{"0:|$others|d1=3", "0:|IN|d1=1,d2=1"},
		},
		{
			"events per person by country", "$country", []*insightsv1.EventQuery{together(eventRow("", perUser))},
			[]string{"0:|$others|d1=3", "0:|IN|d1=3,d2=1"},
		},
		{
			"before an event", "", []*insightsv1.EventQuery{together(eventRow("", total)), eventRow("signup", total)},
			[]string{"0:||d1=13,d2=1", "1:signup||d1=4,d2=0"},
		},
		{
			"after an event", "", []*insightsv1.EventQuery{eventRow("signup", unique), together(eventRow("", unique))},
			[]string{"0:signup||d1=3,d2=0", "1:||d1=3,d2=1"},
		},
		{
			"before an event, by country", "$country", []*insightsv1.EventQuery{together(eventRow("", total)), eventRow("signup", total)},
			[]string{"0:|$others|d1=8,d2=1", "0:|US|d1=5", "1:signup|$others|d1=2,d2=0", "1:signup|US|d1=2"},
		},
		{
			"after an event, by country", "$country", []*insightsv1.EventQuery{eventRow("page_view", total), together(eventRow("", unique))},
			[]string{"0:page_view|$others|d1=1", "0:page_view|IN|d1=3,d2=0", "1:|$others|d1=3", "1:|IN|d1=1,d2=1"},
		},
		{
			"twice", "", []*insightsv1.EventQuery{together(eventRow("", total)), together(eventRow("", unique))},
			[]string{"0:||d1=13,d2=1", "1:||d1=3,d2=1"},
		},
		{"an event with a kind", "", []*insightsv1.EventQuery{together(eventRow("signup", total))}, []string{"0:signup||d1=4"}},
	} {
		for _, p := range trendsPaths(ch) {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				days := strings.NewReplacer("d1", "01-01T00", "d2", "01-02T00")
				if p.gran == insightsv1.Granularity_GRANULARITY_HOUR {
					days = strings.NewReplacer("d1", "01-01T10", "d2", "01-02T10")
				}
				want := make([]string, len(c.want))
				for i, s := range c.want {
					want[i] = days.Replace(s)
				}
				req := rowsReq(p, c.by, 1, c.events...)
				if got := seriesPoints(queryTrends(ctx, t, p, projectID, req)); !reflect.DeepEqual(got, want) {
					t.Errorf("series:\n got %v\nwant %v", got, want)
				}
				if got := seriesPoints(queryTrends(ctx, t, p, projectID, withoutEmptyFilters(req))); !reflect.DeepEqual(got, want) {
					t.Errorf("series without the empty filters:\n got %v\nwant %v", got, want)
				}
			})
		}
	}
}

// countryEvents is n events of kind from country, each by its own user.
func countryEvents(projectID, kind, country string, n int) []testutil.Event {
	events := make([]testutil.Event, n)
	for i := range events {
		events[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: fmt.Sprintf("%s-%s-%d", kind, country, i),
			Kind: kind, SessionID: uuid.NewString(), Auto: map[string]string{"$country": country},
			OccurTime: time.Date(2024, 1, 1, 12, i, 0, 0, time.UTC),
		}
	}
	return events
}

// TestIntegrationTrendsBreakdownSharedAcrossRows breaks two events down by
// country: every event keeps the countries the first event counts most.
func TestIntegrationTrendsBreakdownSharedAcrossRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_shared_breakdown"
	var events []testutil.Event
	add := func(kind, country string, n int) {
		events = append(events, countryEvents(projectID, kind, country, n)...)
	}
	add("page_view", "IN", 6)
	add("page_view", "US", 5)
	add("page_view", "UK", 4)
	add("page_view", "DE", 1)
	add("signup", "US", 3)
	add("signup", "DE", 4)
	add("signup", "IN", 1)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	for _, p := range trendsPaths(ch) {
		t.Run(p.name, func(t *testing.T) {
			req := rowsReq(p, "$country", 3, eventRow("page_view", total), eventRow("signup", total))
			want := map[string]float64{
				"0:page_view|IN": 6, "0:page_view|US": 5, "0:page_view|UK": 4, "0:page_view|$others": 1,
				"1:signup|IN": 1, "1:signup|US": 3, "1:signup|UK": 0, "1:signup|$others": 4,
			}
			if got := seriesTotals(queryTrends(ctx, t, p, projectID, req)); !reflect.DeepEqual(got, want) {
				t.Errorf("totals:\n got %v\nwant %v", got, want)
			}
		})
	}

	// Some edge cases, where every path must still agree.
	for _, c := range []struct {
		name string
		rows []*insightsv1.EventQuery
		want map[string]float64
	}{
		{
			// signup is first now, so page_view keeps signup's DE, US and IN, and
			// its UK goes to $others.
			"order of events",
			[]*insightsv1.EventQuery{eventRow("signup", total), eventRow("page_view", total)},
			map[string]float64{
				"0:signup|US": 3, "0:signup|DE": 4, "0:signup|IN": 1,
				"1:page_view|US": 5, "1:page_view|DE": 1, "1:page_view|IN": 6, "1:page_view|$others": 4,
				"0:signup|$others": 0,
			},
		},
		{
			// The first event has nothing to rank, so everything is $others.
			"first event empty",
			[]*insightsv1.EventQuery{eventRow("purchase", total), eventRow("signup", total)},
			map[string]float64{"0:purchase|$others": 0, "1:signup|$others": 8},
		},
	} {
		for _, p := range trendsPaths(ch) {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				req := rowsReq(p, "$country", 3, c.rows...)
				if got := seriesTotals(queryTrends(ctx, t, p, projectID, req)); !reflect.DeepEqual(got, c.want) {
					t.Errorf("totals:\n got %v\nwant %v", got, c.want)
				}
			})
		}
	}

	t.Run("all events first", func(t *testing.T) {
		// One branch per event, each with only the values it has; the first
		// event's totals add up its kinds: US 8, IN 7, DE 5, UK 4, where
		// page_view alone would rank UK over DE.
		p := trendsPaths(ch)[0]
		req := rowsReq(p, "$country", 3, eventRow("", total), eventRow("signup", total))
		resp, err := insights.ExecuteQuery(ctx, p.executor, projectID, req, time.Now())
		if err != nil {
			t.Fatalf("ExecuteQuery: %v", err)
		}
		want := map[string]float64{
			"0:page_view|US": 5, "0:page_view|IN": 6, "0:page_view|DE": 1, "0:page_view|$others": 4,
			"0:signup|US": 3, "0:signup|IN": 1, "0:signup|DE": 4,
			"1:signup|US": 3, "1:signup|IN": 1, "1:signup|DE": 4,
		}
		if got := seriesTotals(resp.GetTrends().GetSeries()); !reflect.DeepEqual(got, want) {
			t.Errorf("totals:\n got %v\nwant %v", got, want)
		}
	})
}

// TestIntegrationTrendsBreakdownTie cuts between values the first event counts
// alike, and every path keeps the first ones by name.
func TestIntegrationTrendsBreakdownTie(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_breakdown_tie"
	var events []testutil.Event
	for _, country := range []string{"AA", "BB", "CC"} {
		events = append(events, countryEvents(projectID, "view", country, 2)...)
	}
	events = append(events, countryEvents(projectID, "click", "AA", 1)...)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	total := insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	want := map[string]float64{
		"0:view|AA": 2, "0:view|BB": 2, "0:view|$others": 2,
		"1:click|AA": 1, "1:click|BB": 0, "1:click|$others": 0,
	}
	for _, p := range trendsPaths(ch) {
		t.Run(p.name, func(t *testing.T) {
			req := rowsReq(p, "$country", 2, eventRow("view", total), eventRow("click", total))
			if got := seriesTotals(queryTrends(ctx, t, p, projectID, req)); !reflect.DeepEqual(got, want) {
				t.Errorf("totals:\n got %v\nwant %v", got, want)
			}
		})
	}
}
