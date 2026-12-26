package profiles_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// nullsConn runs every query with join_use_nulls on, which a server profile can
// set. The missing side of an outer join then reads as NULL.
type nullsConn struct{ driver.Conn }

func (c nullsConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	return c.Conn.Query(clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"join_use_nulls": 1})), query, args...)
}

// eventLister is a service that can list by event on conn, with the reader the
// server gives it.
func eventLister(conn driver.Conn) *profiles.Service {
	return profiles.NewService(nil, conn).WithLimitedReader(insights.NewExecutor(conn))
}

// TestProfilesList_Event pins who a list by event names, and how often each did
// it: everyone with a matching event in the range, once, with the events of all
// their ids added up. The range includes its start and not its end. Cookieless
// visitors, crawlers and deleted people are never listed, and events tagged as a
// bot's count only when bots are included.
func TestProfilesList_Event(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	noon, to := from.Add(12*time.Hour), from.AddDate(0, 0, 1)

	seedProfile(ctx, t, ch, projectID, "p-b", "b@example.com", `{}`, from)
	seedAlias(ctx, t, ch, projectID, "anon-b", "p-b")
	// As an identify could do before the prefix was reserved. What the crawler
	// did is still not p-b's.
	seedAlias(ctx, t, ch, projectID, "crawler-x", "p-b")
	seedDeletedProfile(ctx, t, ch, projectID, "p-gone", "gone@example.com", from)
	india, bot := map[string]string{"$country": "IN"}, map[string]string{"$bot": "true"}
	var events []testutil.Event
	for _, e := range []struct {
		projectID, distinctID, kind string
		at                          time.Time
		auto                        map[string]string
	}{
		{projectID, "anon-a", "purchase", noon, india},
		{projectID, "anon-a", "purchase", noon, india},
		{projectID, "anon-a", "purchase", noon, nil},
		{projectID, "anon-b", "purchase", noon, nil},
		{projectID, "b@example.com", "purchase", noon, nil},
		{projectID, "b@example.com", "purchase", noon, bot},
		{projectID, "anon-edge", "purchase", from.Add(-time.Millisecond), nil},
		{projectID, "anon-edge", "purchase", from, nil},
		{projectID, "anon-edge", "purchase", to, nil},
		{projectID, "anon-out", "purchase", to, nil},
		{projectID, "anon-other", "page_view", noon, nil},
		{projectID, "cookieless-c", "purchase", noon, nil},
		{projectID, "anon-bot", "purchase", noon, bot},
		{projectID, "crawler-x", "purchase", noon, bot},
		{projectID, "gone@example.com", "purchase", noon, nil},
		{"proj-event-2", "anon-a", "purchase", noon, nil},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: e.projectID, DistinctID: e.distinctID, Kind: e.kind,
			SessionID: uuid.NewString(), Auto: e.auto, OccurTime: e.at,
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	purchase := commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()
	inIndia := commonv1.EventFilter_builder{
		Kind: proto.String("purchase"),
		Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
			Property: proto.String("$country"),
			Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
			Value:    proto.String("IN"),
		}.Build()},
	}.Build()
	buyers := []string{"anon-a 3", "anon-edge 1", "p-b 2"}
	for _, tc := range []struct {
		name   string
		conn   driver.Conn
		event  *commonv1.EventFilter
		filter chq.Condition
		bots   bool
		want   []string
	}{
		{name: "an event", conn: ch.Conn, event: purchase, want: buyers},
		{name: "an event nobody did", conn: ch.Conn, event: commonv1.EventFilter_builder{Kind: proto.String("refund")}.Build()},
		{name: "a filter on the event", conn: ch.Conn, event: inIndia, want: []string{"anon-a 2"}},
		{name: "any event", conn: ch.Conn, event: &commonv1.EventFilter{}, want: []string{"anon-a 3", "anon-edge 1", "anon-other 1", "p-b 2"}},
		{name: "a filter on the person", conn: ch.Conn, event: purchase, filter: chq.Eq("p.external_id", "b@example.com"), want: []string{"p-b 2"}},
		{name: "bots included", conn: ch.Conn, event: purchase, bots: true, want: []string{"anon-a 3", "anon-bot 1", "anon-edge 1", "p-b 3"}},
		{name: "join_use_nulls", conn: nullsConn{ch.Conn}, event: purchase, want: buyers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			where, err := chq.EventCondition([]*commonv1.EventFilter{tc.event}, projectID)
			if err != nil {
				t.Fatalf("EventCondition: %v", err)
			}
			listed, err := eventLister(tc.conn).List(ctx, profiles.ListParams{
				ProjectID: projectID, PageSize: 100, Filter: tc.filter, IncludeBots: tc.bots,
				Event: &profiles.ListEvent{Where: where, From: from, To: to},
			})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			var got []string
			for _, p := range listed {
				if p.Event == nil {
					t.Fatalf("%s has no event summary", p.ID)
				}
				got = append(got, fmt.Sprintf("%s %d", p.ID, p.Event.Count))
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("listed %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProfilesList_EventCountSort pins the order of a list by event with no
// measure: by how often each person did it, with the id breaking ties.
func TestProfilesList_EventCountSort(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event-count"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	var events []testutil.Event
	for id, times := range map[string]int{"anon-a": 3, "anon-b": 1, "anon-c": 3, "anon-d": 2, "anon-e": 1} {
		for i := range times {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: id, Kind: "purchase",
				SessionID: uuid.NewString(), OccurTime: from.Add(time.Duration(i) * time.Hour),
			})
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	most := []string{"anon-c", "anon-a", "anon-d", "anon-e", "anon-b"}
	for _, order := range []profiles.ListOrder{
		{Sort: profiles.ListSortEventCount},
		{Sort: profiles.ListSortEventCount, Ascending: true},
	} {
		want := slices.Clone(most)
		if order.Ascending {
			slices.Reverse(want)
		}
		t.Run(orderName(order), func(t *testing.T) {
			got := listedIDs(walkPages(ctx, t, eventLister(ch.Conn), profiles.ListParams{
				ProjectID: projectID, PageSize: 1, Order: order,
				Event: &profiles.ListEvent{Where: chq.Eq("kind", "purchase"), From: from, To: from.AddDate(0, 0, 1)},
			}, len(want)))
			if !slices.Equal(got, want) {
				t.Errorf("order = %v, want %v", got, want)
			}
		})
	}
}

// measured pages through the people who bought something on the day of from, one
// person a page, by a measure of their amounts. It checks each one's id, count
// and value, "-" for none, against want, which is highest first. Ascending, the
// people with a value come the other way round, and so do those without, who are
// still last.
func measured(ctx context.Context, t *testing.T, conn driver.Conn, projectID string, from time.Time, aggregation profiles.ListEventAggregation, want []string) {
	t.Helper()
	for _, ascending := range []bool{false, true} {
		want := slices.Clone(want)
		if ascending {
			none := slices.IndexFunc(want, func(p string) bool { return strings.HasSuffix(p, " -") })
			slices.Reverse(want[:none])
			slices.Reverse(want[none:])
		}
		t.Run(fmt.Sprintf("%s ascending=%t", aggregation, ascending), func(t *testing.T) {
			listed := walkPages(ctx, t, eventLister(conn), profiles.ListParams{
				ProjectID: projectID, PageSize: 1,
				Order: profiles.ListOrder{Sort: profiles.ListSortEventValue, Ascending: ascending},
				Event: &profiles.ListEvent{
					Where: chq.Eq("kind", "purchase"), From: from, To: from.AddDate(0, 0, 1),
					Measure: &profiles.ListEventMeasure{Aggregation: aggregation, Property: "amount"},
				},
			}, len(want))
			var got []string
			for _, p := range listed {
				value := "-"
				if p.Event.Value != nil {
					value = fmt.Sprint(*p.Event.Value)
				}
				got = append(got, fmt.Sprintf("%s %d %s", p.ID, p.Event.Count, value))
			}
			if !slices.Equal(got, want) {
				t.Errorf("listed %v, want %v", got, want)
			}
		})
	}
}

// TestProfilesList_EventMeasure pins each measure over a person's events, and
// the order by it. p-b's events came under two ids: their average is over all
// three amounts, 4, and not of the ids' averages, 5. A price comes back as it was
// sent. A person with no number in any event keeps their count, has no value, and
// comes last both ways.
func TestProfilesList_EventMeasure(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event-measure"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	seedProfile(ctx, t, ch, projectID, "p-b", "b@example.com", `{}`, from)
	seedAlias(ctx, t, ch, projectID, "anon-b", "p-b")
	var events []testutil.Event
	bought := func(distinctID string, custom map[string]string) {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: distinctID, Kind: "purchase",
			SessionID: uuid.NewString(), Custom: custom, OccurTime: from.Add(time.Hour),
		})
	}
	for _, e := range []struct{ distinctID, amount string }{
		{"anon-a", "10"}, {"anon-a", "2.5"},
		{"anon-b", "1"}, {"anon-b", "3"}, {"b@example.com", "8"},
		{"anon-c", "-4"},
		{"anon-e", "abc"}, {"anon-e", "nan"}, {"anon-e", "inf"}, {"anon-e", "-"}, {"anon-e", ""},
		{"anon-f", "590.31"},
	} {
		bought(e.distinctID, map[string]string{"amount": e.amount})
	}
	bought("anon-d", nil)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	for _, tc := range []struct {
		aggregation profiles.ListEventAggregation
		want        []string // highest first
	}{
		{profiles.ListEventSum, []string{"anon-f 1 590.31", "anon-a 2 12.5", "p-b 3 12", "anon-c 1 -4", "anon-e 5 -", "anon-d 1 -"}},
		{profiles.ListEventAvg, []string{"anon-f 1 590.31", "anon-a 2 6.25", "p-b 3 4", "anon-c 1 -4", "anon-e 5 -", "anon-d 1 -"}},
		{profiles.ListEventMin, []string{"anon-f 1 590.31", "anon-a 2 2.5", "p-b 3 1", "anon-c 1 -4", "anon-e 5 -", "anon-d 1 -"}},
		{profiles.ListEventMax, []string{"anon-f 1 590.31", "anon-a 2 10", "p-b 3 8", "anon-c 1 -4", "anon-e 5 -", "anon-d 1 -"}},
	} {
		measured(ctx, t, ch.Conn, projectID, from, tc.aggregation, tc.want)
	}
}

// TestProfilesList_EventNumberRange pins which numbers a measure counts. Any that
// a float can hold is a lowest or a highest. A sum or an average cuts digits past
// the eighteenth after the point, and takes one of 1e40 or more for none, as a sum
// of such could overflow. The higher a person's number, the lower their id, so
// two that were taken for the same would come the wrong way round.
func TestProfilesList_EventNumberRange(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event-numbers"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	var events []testutil.Event
	for _, e := range []struct{ distinctID, amount string }{
		{"anon-a", "1e40"}, {"anon-b", "9e39"}, {"anon-c", "1.9e-18"}, {"anon-d", "2e-19"}, {"anon-e", "1e-19"},
		{"anon-f", "-1e40"}, {"anon-g", "1e400"},
	} {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: e.distinctID, Kind: "purchase",
			SessionID: uuid.NewString(), Custom: map[string]string{"amount": e.amount}, OccurTime: from.Add(time.Hour),
		})
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	sums := []string{"anon-b 1 9e+39", "anon-c 1 1e-18", "anon-e 1 0", "anon-d 1 0", "anon-g 1 -", "anon-f 1 -", "anon-a 1 -"}
	ends := []string{"anon-a 1 1e+40", "anon-b 1 9e+39", "anon-c 1 1.9e-18", "anon-d 1 2e-19", "anon-e 1 1e-19", "anon-f 1 -1e+40", "anon-g 1 -"}
	measured(ctx, t, ch.Conn, projectID, from, profiles.ListEventSum, sums)
	measured(ctx, t, ch.Conn, projectID, from, profiles.ListEventAvg, sums)
	measured(ctx, t, ch.Conn, projectID, from, profiles.ListEventMin, ends)
	measured(ctx, t, ch.Conn, projectID, from, profiles.ListEventMax, ends)
}

// TestProfilesList_EventSumsTie pins that a sum doesn't depend on the order its
// amounts are read in. These eight people spent the same three prices, half of
// them in the opposite order, which as floats gives 0.6 or 0.6000000000000001.
// The next page seeks past the sum the last one ended on, and ClickHouse reads
// in another order each time, so such sums would skip or repeat people.
func TestProfilesList_EventSumsTie(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event-ties"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	var events []testutil.Event
	var want []string
	for person := range 8 {
		id := fmt.Sprintf("anon-%d", person)
		want = append(want, id)
		prices := []string{"0.1", "0.2", "0.3"}
		if person%2 == 1 {
			slices.Reverse(prices)
		}
		for i, price := range prices {
			// events is ordered by minute, so it is read in the order bought.
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: projectID, DistinctID: id, Kind: "purchase",
				SessionID: uuid.NewString(), Custom: map[string]string{"amount": price},
				OccurTime: from.Add(time.Duration(i) * time.Minute),
			})
		}
	}
	slices.Reverse(want)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	listed := walkPages(ctx, t, eventLister(ch.Conn), profiles.ListParams{
		ProjectID: projectID, PageSize: 1, Order: profiles.ListOrder{Sort: profiles.ListSortEventValue},
		Event: &profiles.ListEvent{
			Where: chq.Eq("kind", "purchase"), From: from, To: from.AddDate(0, 0, 1),
			Measure: &profiles.ListEventMeasure{Aggregation: profiles.ListEventSum, Property: "amount"},
		},
	}, len(want))
	if got := listedIDs(listed); !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	for _, p := range listed {
		if p.Event.Value == nil || *p.Event.Value != 0.6 {
			t.Errorf("%s spent %v, want 0.6", p.ID, p.Event.Value)
		}
	}
}

// TestProfilesList_EventMatchesTheRanking checks lists by event against
// insights' ranking of users, which has a query of its own: for each metric
// both have, with bots, and with a filter on a trait, the same people with the
// same numbers. Amounts are stored as the SDKs send them, as integers, floats and
// text, two of them with an exponent and some no number at all, for which the
// list has no value and the ranking 0.
func TestProfilesList_EventMatchesTheRanking(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj-event-ranking"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 1)

	type purchase struct {
		distinctID string
		amount     any // nil when the event has none
		bot        bool
	}
	purchases := []purchase{
		{"anon-most", 1e21, false}, {"anon-most", "5", false},
		{"anon-none", "-", false}, {"anon-none", nil, false},
		{"cookieless-c", 900, false}, {"anon-bot", 900, true},
	}
	amounts := []any{12, 19.99, "7.25", "1e3", -3, 0.1, "n/a", nil}
	const people = 2 + 60
	for person := range people - 2 {
		ids := []string{fmt.Sprintf("anon-%02d", person)}
		if person%3 == 0 { // 20 of the 60, half of them on the free plan
			profileID, externalID := fmt.Sprintf("p-%02d", person), fmt.Sprintf("u%02d@example.com", person)
			plan := "pro"
			if person%2 == 1 {
				plan = "free"
			}
			seedProfile(ctx, t, ch, projectID, profileID, externalID, jsonTraits(t, map[string]any{"plan": plan}), from)
			seedAlias(ctx, t, ch, projectID, ids[0], profileID)
			ids = append(ids, externalID)
		}
		for i := range person%5 + 1 {
			purchases = append(purchases, purchase{ids[i%len(ids)], amounts[(3*person+i)%len(amounts)], false})
		}
	}
	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	for i, p := range purchases {
		auto, custom := map[string]chcol.Variant{}, map[string]chcol.Variant{}
		if p.bot {
			auto["$bot"] = chcol.NewVariantWithType(true, "Bool")
		}
		switch amount := p.amount.(type) {
		case int:
			custom["amount"] = chcol.NewVariantWithType(int64(amount), "Int64")
		case float64:
			custom["amount"] = chcol.NewVariantWithType(amount, "Float64")
		case string:
			custom["amount"] = chcol.NewVariantWithType(amount, "String")
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(uuid.NewString(), projectID, p.distinctID, "purchase",
			auto, custom, from.Add(time.Duration(i)*time.Minute), uuid.NewString())...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	notPro := []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("plan"),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_NOT_EQUALS.Enum(),
		Value:    proto.String("pro"),
		Source:   commonv1.PropertySource_PROPERTY_SOURCE_PROFILE.Enum(),
	}.Build()}
	for _, tc := range []struct {
		name        string
		metric      insightsv1.AggregationType
		aggregation profiles.ListEventAggregation // empty for how often
		filters     []*commonv1.PropertyFilter
		bots        bool
		people      int
	}{
		{name: "count", metric: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, people: people},
		{name: "sum", metric: insightsv1.AggregationType_AGGREGATION_TYPE_SUM, aggregation: profiles.ListEventSum, people: people},
		{name: "avg", metric: insightsv1.AggregationType_AGGREGATION_TYPE_AVG, aggregation: profiles.ListEventAvg, people: people},
		{name: "min", metric: insightsv1.AggregationType_AGGREGATION_TYPE_MIN, aggregation: profiles.ListEventMin, people: people},
		{name: "max", metric: insightsv1.AggregationType_AGGREGATION_TYPE_MAX, aggregation: profiles.ListEventMax, people: people},
		{name: "count with bots", metric: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, bots: true, people: people + 1},
		{name: "sum of people not on pro", metric: insightsv1.AggregationType_AGGREGATION_TYPE_SUM, aggregation: profiles.ListEventSum,
			filters: notPro, people: people - 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := commonv1.EventFilter_builder{Kind: proto.String("purchase"), Filters: tc.filters}.Build()
			where, err := chq.EventCondition([]*commonv1.EventFilter{event}, projectID)
			if err != nil {
				t.Fatalf("EventCondition: %v", err)
			}
			users := insightsv1.TopKQuery_builder{
				Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(),
				Scope:     event,
				Metric:    tc.metric.Enum(),
				Limit:     proto.Int32(100),
			}.Build()
			params := profiles.ListParams{
				ProjectID: projectID, PageSize: 7, IncludeBots: tc.bots, Order: profiles.ListOrder{Sort: profiles.ListSortEventCount},
				Event: &profiles.ListEvent{Where: where, From: from, To: to},
			}
			if tc.aggregation != "" {
				users.SetMetricProperty("amount")
				params.Order.Sort = profiles.ListSortEventValue
				params.Event.Measure = &profiles.ListEventMeasure{Aggregation: tc.aggregation, Property: "amount"}
			}
			q, err := insights.BuildTopKQuery(insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), TopK: users, IncludeBots: proto.Bool(tc.bots),
				}.Build(),
				TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
				Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
			}.Build(), projectID)
			if err != nil {
				t.Fatalf("BuildTopKQuery: %v", err)
			}
			ranked, err := insights.NewExecutor(ch.Conn).QueryTopK(ctx, projectID, q)
			if err != nil {
				t.Fatalf("QueryTopK: %v", err)
			}

			listed := map[string]float64{}
			for _, p := range walkPages(ctx, t, eventLister(ch.Conn), params, tc.people) {
				if _, twice := listed[p.ID]; twice {
					t.Errorf("%s is listed twice", p.ID)
				}
				switch {
				case tc.aggregation == "":
					listed[p.ID] = float64(p.Event.Count)
				case p.Event.Value != nil:
					listed[p.ID] = *p.Event.Value
				default:
					listed[p.ID] = 0
				}
			}
			if len(listed) != tc.people || len(ranked) != tc.people {
				t.Fatalf("%d people listed and %d ranked, want %d of each", len(listed), len(ranked), tc.people)
			}
			for _, r := range ranked {
				got, ok := listed[r.DimensionValue]
				if !ok || math.Abs(got-r.Value) > 1e-9*max(1, math.Abs(r.Value)) {
					t.Errorf("%s: listed %t with %v, ranked with %v", r.DimensionValue, ok, got, r.Value)
				}
			}
		})
	}
}

// TestProfilesList_LogsAnEventListItCantBuild pins that the service logs such a
// failure. Its reader never sees the query, and the handler leaves the log of a
// list by event to the two, so otherwise the caller's "internal error" would be
// all there is.
func TestProfilesList_LogsAnEventListItCantBuild(t *testing.T) {
	median := &profiles.ListEventMeasure{Aggregation: "median", Property: "amount"}
	for _, tc := range []struct {
		name    string
		service *profiles.Service
		params  profiles.ListParams
	}{
		{"no connection", profiles.NewService(nil, nil), profiles.ListParams{Event: &profiles.ListEvent{}}},
		{"an unknown order", eventLister(&recordingConn{}), profiles.ListParams{
			Event: &profiles.ListEvent{}, Order: profiles.ListOrder{Sort: "bogus"},
		}},
		{"an unknown aggregation", eventLister(&recordingConn{}), profiles.ListParams{Event: &profiles.ListEvent{Measure: median}}},
		{"no limited reader", profiles.NewService(nil, &recordingConn{}), profiles.ListParams{Event: &profiles.ListEvent{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(before) })

			if _, err := tc.service.List(t.Context(), tc.params); err == nil {
				t.Fatal("List returned no error")
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("logged %d errors, want 1:\n%s", n, logs.String())
			}
		})
	}
}
