package insights_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// action is something a person did, such as a sign-up or a purchase. Unlike testutil.Event it can
// have an amount that is a number.
type action struct {
	kind, user string
	at         time.Time
	amount     any      // nil for none
	props      []string // names and values in turn
	id         string   // empty for a new one
}

func insertActions(t *testing.T, conn driver.Conn, project string, events ...action) {
	t.Helper()
	batch, err := conn.PrepareBatch(t.Context(), chq.EventsInsertStmt)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		auto, custom := map[string]chcol.Variant{}, map[string]chcol.Variant{}
		for pair := range slices.Chunk(e.props, 2) {
			props, value := custom, chcol.NewVariantWithType(pair[1], "String")
			if strings.HasPrefix(pair[0], "$") {
				props = auto
			}
			if pair[0] == "$bot" {
				value = chcol.NewVariantWithType(true, "Bool")
			}
			props[pair[0]] = value
		}
		switch e.amount.(type) {
		case float64:
			custom["amount"] = chcol.NewVariantWithType(e.amount, "Float64")
		case int64:
			custom["amount"] = chcol.NewVariantWithType(e.amount, "Int64")
		case string:
			custom["amount"] = chcol.NewVariantWithType(e.amount, "String")
		}
		if e.id == "" {
			e.id = uuid.NewString()
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(e.id, project, e.user, e.kind, auto, custom, e.at, uuid.NewString())...); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatal(err)
	}
}

func TestIntegration_RetentionTotals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	executor := insights.NewExecutor(ch.Conn)

	at := func(day, hour int) time.Time { return time.Date(2026, 1, day, hour, 0, 0, 0, time.UTC) }
	joined := func(user string, at time.Time, props ...string) action {
		return action{kind: "signup", user: user, at: at, props: props}
	}
	paid := func(user string, at time.Time, amount any, props ...string) action {
		return action{kind: "purchase", user: user, at: at, amount: amount, props: props}
	}
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	santiago, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	september := func(day, hour, minute int) time.Time { return time.Date(2026, 9, day, hour, minute, 0, 0, santiago) }

	type ask func(*insightsv1.QueryRequest)
	from := func(from, to time.Time) ask {
		return func(req *insightsv1.QueryRequest) {
			req.SetTimeRange(statsRange(from, to))
			req.SetTimezone(from.Location().String())
		}
	}
	by := func(g insightsv1.Granularity) ask {
		return func(req *insightsv1.QueryRequest) { req.SetGranularity(g) }
	}
	only := func(event int, f commonv1.PropertyFilter_builder) ask {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[event].GetEvent().SetFilters([]*commonv1.PropertyFilter{f.Build()})
		}
	}
	over17 := func(property string) commonv1.PropertyFilter_builder {
		return commonv1.PropertyFilter_builder{
			Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String("17"),
		}
	}
	counting := func(a insightsv1.AggregationType) ask {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[1].SetAggregation(a)
			req.GetSpec().SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON)
		}
	}
	as := func(m insightsv1.RetentionMeasure) ask {
		return func(req *insightsv1.QueryRequest) { req.GetSpec().SetRetentionMeasure(m) }
	}
	split := func(limit int32) ask {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("campaign")}.Build()})
			req.GetSpec().SetBreakdownLimit(limit)
		}
	}

	buying := func(req *insightsv1.QueryRequest) { req.GetSpec().GetEvents()[0].GetEvent().SetKind("purchase") }

	example := []action{joined("ann", at(1, 9)), joined("bob", at(1, 10)), paid("ann", at(1, 11), 10.0), paid("ann", at(2, 11), 4.0), joined("cy", at(2, 9))}
	once := []action{paid("ann", at(1, 9), 10.0), paid("ann", at(4, 9), 5.0), paid("bob", at(4, 9), 100.0)}
	months := []action{joined("ann", at(1, 10)), paid("ann", at(1, 10).Add(50*time.Minute), 1.0), paid("ann", at(1, 12), 2.0), paid("ann", at(9, 9), 4.0),
		paid("ann", at(33, 9), 8.0), paid("ann", at(91, 9), 16.0), paid("ann", at(92, 9), 32.0)}
	strangers := []action{joined("ann", at(1, 9)), joined("robot", at(1, 9), "$bot", "true"), joined("cookieless-1", at(1, 9)),
		paid("ann", at(1, 10), 6.0), paid("robot", at(1, 10), 60.0, "$bot", "true"), paid("cookieless-1", at(1, 10), 600.0)}
	// ann signs up a second time, after another campaign, and buys something then.
	campaigns := []action{joined("ann", at(1, 9), "campaign", "spring"), joined("bob", at(2, 9), "campaign", "spring"),
		joined("cy", at(1, 9), "campaign", "winter"), joined("di", at(1, 9)),
		joined("ann", at(2, 9), "campaign", "winter"), paid("ann", at(2, 10), 8.0, "campaign", "winter"), paid("cy", at(3, 9), 5.0), paid("di", at(3, 9), 1.0)}

	const oneID = "6f0c1d1e-8a53-4c0e-9d0b-0c3f5a8e2b11"

	const oneAccount = "one account under three ids"
	for _, stmt := range []string{
		"INSERT INTO profiles (id, project_id, external_id, properties, create_time, update_time, insert_time) VALUES ('p7', ?, 'acme-7', '{}', now64(3), now64(3), now64(3))",
		"INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES ('anon-1', 'p7', 'acme-7', ?)",
	} {
		if err := ch.Conn.Exec(t.Context(), stmt, oneAccount); err != nil {
			t.Fatal(err)
		}
	}

	// Each case is a project of its own, asked by day about who signed up from January 1 to 4.
	for _, c := range []struct {
		name   string
		events []action
		now    time.Time
		asks   []ask
		want   []string
	}{
		{"what people have spent by the end of each day", example, at(3, 12), nil, []string{
			"everybody, 3: 3.333 7 over [3 2]", "all, 3: 3.333 7 over [3 2]",
			"all, 1 Jan 00:00, 2: 5 7", "all, 2 Jan 00:00, 1: 0",
		}},
		{"a purchase after the picked days counts", example, at(3, 0), []ask{from(at(1, 0), at(2, 0))}, []string{
			"everybody, 2: 5 7 over [2 2]", "all, 2: 5 7 over [2 2]", "all, 1 Jan 00:00, 2: 5 7",
		}},
		{"a sign-up before the picked days, and another in them", []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("bob", at(2, 9)),
			paid("ann", at(2, 10), 1.0), paid("bob", at(1, 10), 2.0), paid("bob", at(2, 10), 4.0)}, at(3, 12), []ask{from(at(2, 0), at(3, 0))}, []string{
			"everybody, 1: 4 over [1]", "all, 1: 4 over [1]", "all, 2 Jan 00:00, 1: 4",
		}},
		{"on the first day nothing is over", example, at(1, 12), nil, []string{"everybody, 2:", "all, 2:", "all, 1 Jan 00:00, 2:"}},
		{"days to come have nobody", example, at(0, 12), nil, []string{"everybody, 0:"}},
		{"nobody signed up", []action{paid("ann", at(1, 9), 5.0)}, at(5, 12), nil, []string{"everybody, 0:"}},
		{"a device whose clock is ahead", []action{joined("ann", at(2, 9)), joined("bob", at(3, 18)), paid("ann", at(3, 9), 5.0, "currency", "EUR")}, at(3, 12), nil, []string{
			"everybody, 1: 0 over [1]", "all, 1: 0 over [1]", "all, 2 Jan 00:00, 1: 0",
		}},
		{"a purchase before the sign-up", []action{paid("ann", at(1, 8), 1.0), joined("ann", at(1, 9)), paid("ann", at(1, 9), 2.0), paid("ann", at(1, 10), 4.0)}, at(2, 12), nil, []string{
			"everybody, 1: 6 over [1]", "all, 1: 6 over [1]", "all, 1 Jan 00:00, 1: 6",
		}},
		{"the first purchase instead of a sign-up", once, at(5, 12), []ask{from(at(1, 0), at(3, 0)), buying}, []string{
			"everybody, 1: 10 10 10 15 over [1 1 1 1]", "all, 1: 10 10 10 15 over [1 1 1 1]", "all, 1 Jan 00:00, 1: 10 10 10 15",
		}},
		{"how often since the first purchase, which counts", once, at(5, 12), []ask{
			from(at(1, 0), at(3, 0)), buying, counting(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL),
		}, []string{
			"everybody, 1: 1 1 1 2 over [1 1 1 1]", "all, 1: 1 1 1 2 over [1 1 1 1]", "all, 1 Jan 00:00, 1: 1 1 1 2",
		}},
		{"everybody has done what they joined with", once, at(5, 12), []ask{
			from(at(1, 0), at(3, 0)), buying, counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS),
		}, []string{
			"everybody, 1: 100 100 100 100 over [1 1 1 1]", "all, 1: 100 100 100 100 over [1 1 1 1]", "all, 1 Jan 00:00, 1: 100 100 100 100",
		}},
		// The events table keeps them all, since its key has the kind and the minute too.
		{"one id for three events", []action{joined("ann", at(1, 9)),
			{kind: "purchase", user: "ann", at: at(1, 10), amount: 1.0, props: []string{"currency", "USD"}, id: oneID},
			{kind: "purchase", user: "ann", at: at(1, 12), amount: 2.0, props: []string{"currency", "USD"}, id: oneID},
			{kind: "donation", user: "ann", at: at(1, 10), amount: 4.0, props: []string{"currency", "USD"}, id: oneID},
		}, at(2, 12), []ask{func(req *insightsv1.QueryRequest) { req.GetSpec().GetEvents()[1].GetEvent().ClearKind() },
			only(1, commonv1.PropertyFilter_builder{Property: proto.String("currency"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("USD")}),
		}, []string{
			"everybody, 1: 7 over [1]", "all, 1: 7 over [1]", "all, 1 Jan 00:00, 1: 7", "USD",
		}},
		{oneAccount, []action{joined("anon-1", at(1, 9)), paid("acme-7", at(1, 10), 5.0), joined("p7", at(2, 9)), paid("anon-1", at(2, 10), 1.0)}, at(3, 12), nil, []string{
			"everybody, 1: 5 6 over [1 1]", "all, 1: 5 6 over [1 1]", "all, 1 Jan 00:00, 1: 5 6",
		}},
		{"amounts and currencies as they come", []action{joined("ann", at(1, 9)),
			paid("ann", at(1, 10), int64(7), "currency", "usd"), paid("ann", at(1, 11), 2.5, "currency", "EUR"), paid("ann", at(1, 12), "1.5", "currency", "Dollar"),
			paid("ann", at(1, 13), nil, "currency", "GBP"), paid("ann", at(1, 14), "abc", "currency", "GBP"), paid("ann", at(1, 15), "inf", "currency", "GBP"),
		}, at(2, 12), nil, []string{
			"everybody, 1: 11 over [1]", "all, 1: 11 over [1]", "all, 1 Jan 00:00, 1: 11", "EUR USD", "3 skipped",
		}},
		{"without robots and visitors who refused cookies", strangers, at(2, 12), nil, []string{
			"everybody, 1: 6 over [1]", "all, 1: 6 over [1]", "all, 1 Jan 00:00, 1: 6",
		}},
		{"with them", strangers, at(2, 12), []ask{func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetIncludeBots(true)
			req.GetSpec().SetIncludeCookieless(true)
		}}, []string{
			"everybody, 3: 222 over [3]", "all, 3: 222 over [3]", "all, 1 Jan 00:00, 3: 222",
		}},
		// Only sign-ups have a country here.
		{"filter_groups choose people by their sign-up", []action{joined("ann", at(1, 9), "$country", "US"), joined("bob", at(1, 9), "$country", "IN"),
			paid("ann", at(1, 10), 6.0), paid("bob", at(1, 10), 60.0)}, at(2, 12), []ask{func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}}, []string{
			"everybody, 1: 6 over [1]", "all, 1: 6 over [1]", "all, 1 Jan 00:00, 1: 6",
		}},
		{"purchases in one currency", []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), paid("ann", at(1, 10), 6.0, "currency", "USD"), paid("bob", at(1, 10), 500.0, "currency", "JPY")}, at(2, 12), []ask{
			only(1, commonv1.PropertyFilter_builder{Property: proto.String("currency"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("USD")}),
		}, []string{
			"everybody, 2: 3 over [2]", "all, 2: 3 over [2]", "all, 1 Jan 00:00, 2: 3", "USD",
		}},
		// A comparison is NULL for a purchase without an amount.
		{"the first purchase over 17 instead of a sign-up", []action{
			paid("ann", at(1, 8), nil), paid("ann", at(1, 9), 60.0), paid("ann", at(1, 10), nil), paid("ann", at(1, 11), 6.0), paid("bob", at(1, 9), nil),
		}, at(2, 12), []ask{buying, only(0, over17("amount"))}, []string{
			"everybody, 1: 66 over [1]", "all, 1: 66 over [1]", "all, 1 Jan 00:00, 1: 66", "1 skipped",
		}},
		{"purchases over 17 since the first of any", []action{
			paid("ann", at(1, 9), nil), paid("ann", at(1, 10), 6.0), paid("ann", at(1, 11), 60.0), paid("ann", at(1, 12), nil),
		}, at(2, 12), []ask{buying, only(1, over17("amount"))}, []string{
			"everybody, 1: 60 over [1]", "all, 1: 60 over [1]", "all, 1 Jan 00:00, 1: 60",
		}},
		{"split by the campaign of the first sign-up", campaigns, at(4, 12), []ask{split(10)}, []string{
			"everybody, 4: 0 2 4.667 over [4 4 3]",
			"spring, 2: 0 4 8 over [2 2 1]", "spring, 1 Jan 00:00, 1: 0 8 8", "spring, 2 Jan 00:00, 1: 0 0",
			", 1: 0 0 1 over [1 1 1]", ", 1 Jan 00:00, 1: 0 0 1",
			"winter, 1: 0 0 5 over [1 1 1]", "winter, 1 Jan 00:00, 1: 0 0 5",
		}},
		{"the campaign with the most people, and the others", campaigns, at(4, 12), []ask{split(1)}, []string{
			"everybody, 4: 0 2 4.667 over [4 4 3]",
			"spring, 2: 0 4 8 over [2 2 1]", "spring, 1 Jan 00:00, 1: 0 8 8", "spring, 2 Jan 00:00, 1: 0 0",
			"$others, 2: 0 0 3 over [2 2 2]", "$others, 1 Jan 00:00, 2: 0 0 3",
		}},
		{"their totals", campaigns, at(4, 12), []ask{split(1), as(insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL)}, []string{
			"everybody, 4: 0 8 14 over [4 4 3]",
			"spring, 2: 0 8 8 over [2 2 1]", "spring, 1 Jan 00:00, 1: 0 8 8", "spring, 2 Jan 00:00, 1: 0 0",
			"$others, 2: 0 0 6 over [2 2 2]", "$others, 1 Jan 00:00, 2: 0 0 6",
		}},
		{"by campaign and country", []action{
			joined("ann", at(1, 9), "campaign", "spring", "$country", "US"), joined("bob", at(1, 9), "campaign", "spring", "$country", "US"),
			joined("cy", at(1, 9), "campaign", "winter", "$country", "IN"), paid("ann", at(1, 10), 1.0),
		}, at(2, 12), []ask{split(1), counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS), func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetBreakdowns(append(req.GetSpec().GetBreakdowns(), insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()))
		}}, []string{
			"everybody, 3: 33.33 over [3]",
			"US/spring, 2: 50 over [2]", "US/spring, 1 Jan 00:00, 2: 50",
			"$others/$others, 1: 0 over [1]", "$others/$others, 1 Jan 00:00, 1: 0",
		}},
		{"for 90 days", months, at(130, 12), nil, []string{
			"everybody, 1:" + strings.Repeat(" 3", 8) + strings.Repeat(" 7", 24) + strings.Repeat(" 15", 58) + " 31 over [1" + strings.Repeat(" 1", 90) + "]",
			"all, 1:" + strings.Repeat(" 3", 8) + strings.Repeat(" 7", 24) + strings.Repeat(" 15", 58) + " 31 over [1" + strings.Repeat(" 1", 90) + "]",
			"all, 1 Jan 00:00, 1:" + strings.Repeat(" 3", 8) + strings.Repeat(" 7", 24) + strings.Repeat(" 15", 58) + " 31",
		}},
		{"by hour", months, at(1, 13), []ask{by(insightsv1.Granularity_GRANULARITY_HOUR)}, []string{
			"everybody, 1: 1 1 3 over [1 1 1]", "all, 1: 1 1 3 over [1 1 1]", "all, 1 Jan 10:00, 1: 1 1 3",
		}},
		{"by week", months, at(41, 12), []ask{by(insightsv1.Granularity_GRANULARITY_WEEK)}, []string{
			"everybody, 1: 3 7 7 7 7 15 over [1 1 1 1 1 1]", "all, 1: 3 7 7 7 7 15 over [1 1 1 1 1 1]", "all, 28 Dec 00:00, 1: 3 7 7 7 7 15",
		}},
		{"by month", months, at(65, 12), []ask{by(insightsv1.Granularity_GRANULARITY_MONTH)}, []string{
			"everybody, 1: 7 15 over [1 1]", "all, 1: 7 15 over [1 1]", "all, 1 Jan 00:00, 1: 7 15",
		}},
		// 01:30 on January 2, and 22:30 on the same day.
		{"in Kolkata", []action{joined("ann", at(1, 20)), paid("ann", at(2, 17), 5.0)}, at(4, 0), []ask{from(time.Date(2026, 1, 1, 0, 0, 0, 0, kolkata), at(4, 0))}, []string{
			"everybody, 1: 5 5 over [1 1]", "all, 1: 5 5 over [1 1]", "all, 2 Jan 00:00, 1: 5 5",
		}},
		{"in Santiago, whose September 6 starts at 01:00", []action{
			joined("ann", september(5, 10, 0)), joined("bob", september(6, 10, 0)), paid("ann", september(6, 1, 30), 5.0), paid("bob", september(7, 0, 30), 3.0),
		}, september(8, 12, 0), []ask{from(september(5, 0, 0), september(8, 0, 0))}, []string{
			"everybody, 2: 0 4 5 over [2 2 1]", "all, 2: 0 4 5 over [2 2 1]", "all, 5 Sep 00:00, 1: 0 5 5", "all, 6 Sep 01:00, 1: 0 3",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			insertActions(t, ch.Conn, c.name, c.events...)
			if got := askRetentionTotals(t, executor, c.name, c.now, func(req *insightsv1.QueryRequest) {
				from(at(1, 0), at(5, 0))(req)
				for _, a := range c.asks {
					a(req)
				}
			}); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}

	t.Run("per person and in total", func(t *testing.T) {
		// ann buys twice on the first day and once on the second, bob on the third, cy never, and di before the sign-up and once after it.
		insertActions(t, ch.Conn, t.Name(), joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("cy", at(1, 9)), joined("di", at(2, 9)),
			paid("ann", at(1, 10), 10.0, "currency", "USD"), paid("ann", at(1, 11), nil, "currency", "USD"), paid("ann", at(2, 10), 4.0),
			paid("bob", at(3, 10), 1.0), paid("di", at(2, 8), 100.0), paid("di", at(2, 10), 3.0))
		const (
			total  = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
			unique = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
			sum    = insightsv1.AggregationType_AGGREGATION_TYPE_SUM

			perPerson = insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON
			inTotal   = insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL
		)
		for _, c := range []struct {
			aggregation            insightsv1.AggregationType
			measure                insightsv1.RetentionMeasure
			overall, first, second string // by the day of the sign-up
		}{
			{total, perPerson, "0.75 1 1.333", "0.6667 1 1.333", "1 1"},
			{total, inTotal, "3 4 4", "2 3 4", "1 1"},
			{unique, perPerson, "50 50 66.67", "33.33 33.33 66.67", "100 100"},
			{unique, inTotal, "2 2 2", "1 1 2", "1 1"},
			{sum, perPerson, "3.25 4.25 5", "3.333 4.667 5", "3 3"},
			{sum, inTotal, "13 17 15", "10 14 15", "3 3"},
			{0, perPerson, "0.75 1 1.333", "0.6667 1 1.333", "1 1"}, // left out
			{sum, 0, "3.25 4.25 5", "3.333 4.667 5", "3 3"},
		} {
			want := []string{
				"everybody, 4: " + c.overall + " over [4 4 3]", "all, 4: " + c.overall + " over [4 4 3]",
				"all, 1 Jan 00:00, 3: " + c.first, "all, 2 Jan 00:00, 1: " + c.second,
			}
			if c.aggregation == sum {
				want = append(want, "USD", "1 skipped")
			}
			if got := askRetentionTotals(t, executor, t.Name(), at(4, 12), func(req *insightsv1.QueryRequest) {
				from(at(1, 0), at(5, 0))(req)
				counting(c.aggregation)(req)
				as(c.measure)(req)
			}); !slices.Equal(got, want) {
				t.Errorf("%s, %s: got %q, want %q", c.aggregation, c.measure, got, want)
			}
		}
	})

	t.Run("a cohort is the one of who came back", func(t *testing.T) {
		insertActions(t, ch.Conn, t.Name(), joined("ann", at(1, 20)), joined("bob", at(1, 21)), joined("cy", at(9, 9)), paid("ann", at(3, 9), 1.0))
		cohorts := func(zone *time.Location, g insightsv1.Granularity, a insightsv1.AggregationType, m insightsv1.RetentionMeasure) []string {
			req := lifetimeValueRequest()
			for _, a := range []ask{from(at(1, 0).In(zone), at(10, 0).In(zone)), by(g), counting(a), as(m)} {
				a(req)
			}
			resp, err := insights.ExecuteQuery(t.Context(), executor, t.Name(), req, at(12, 0))
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, c := range resp.GetRetention().GetSeries()[0].GetCohorts() {
				names = append(names, fmt.Sprint(c.GetCohort(), ": ", c.GetCohortSize()))
			}
			return names
		}
		for _, zone := range []*time.Location{time.UTC, kolkata, santiago} {
			for _, g := range []insightsv1.Granularity{
				insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY,
				insightsv1.Granularity_GRANULARITY_WEEK, insightsv1.Granularity_GRANULARITY_MONTH,
			} {
				got := cohorts(zone, g, insightsv1.AggregationType_AGGREGATION_TYPE_SUM, insightsv1.RetentionMeasure_RETENTION_MEASURE_UNSPECIFIED)
				want := cohorts(zone, g, insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, insightsv1.RetentionMeasure_RETENTION_MEASURE_UNSPECIFIED)
				if !slices.Equal(got, want) || len(got) == 0 {
					t.Errorf("%s in %s: %q, want %q", g, zone, got, want)
				}
			}
		}
	})

	t.Run("events that arrived twice", func(t *testing.T) {
		// Two copies stay two rows until ClickHouse merges them and keeps the newest. It drops one within a batch.
		if err := ch.Conn.Exec(t.Context(), "SYSTEM STOP MERGES events"); err != nil {
			t.Fatal(err)
		}
		project := t.Name()
		signup := joined("ann", at(1, 9), "campaign", "spring", "$country", "US")
		raised, lowered, noAmount := paid("ann", at(1, 10), 5.0), paid("ann", at(1, 10), 90.0), paid("ann", at(1, 10), nil)
		for _, e := range []*action{&signup, &raised, &lowered, &noAmount} {
			e.id = uuid.NewString()
		}
		insertActions(t, ch.Conn, project, signup, raised, lowered, noAmount, paid("ann", at(1, 10), 5.0))
		time.Sleep(5 * time.Millisecond)
		signup.props, raised.amount, lowered.amount = []string{"campaign", "winter", "$country", "IN"}, 7.0, 80.0
		insertActions(t, ch.Conn, project, signup, raised, lowered, noAmount)

		const (
			total  = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
			unique = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
			sum    = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		)
		over := func(amount string) ask {
			return only(1, commonv1.PropertyFilter_builder{
				Property: proto.String("amount"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String(amount),
			})
		}
		equals := func(property, value string) commonv1.PropertyFilter_builder {
			return commonv1.PropertyFilter_builder{
				Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(value),
			}
		}
		after := func(campaign string) ask { return only(0, equals("campaign", campaign)) }
		// Countries have an index, by which ClickHouse can skip the newest copy and must not, so both events ask for one.
		signupsFrom := func(country string) ask {
			return func(req *insightsv1.QueryRequest) {
				req.GetSpec().GetEvents()[1].GetEvent().SetKind("signup")
				only(0, equals("$country", country))(req)
				only(1, equals("$country", country))(req)
			}
		}
		ann := func(group, value string, more ...string) []string {
			return append([]string{"everybody, 1: " + value + " over [1]", group + ", 1: " + value + " over [1]", group + ", 1 Jan 00:00, 1: " + value}, more...)
		}
		for _, state := range []struct {
			name string
			rows uint64
			// ClickHouse gives the same question the same answer for a minute, so the second one is asked an hour later.
			now time.Time
		}{{"two rows", 9, at(2, 12)}, {"merged", 5, at(2, 13)}} {
			if state.name == "merged" {
				for _, stmt := range []string{"SYSTEM START MERGES events", "OPTIMIZE TABLE events FINAL"} {
					if err := ch.Conn.Exec(t.Context(), stmt); err != nil {
						t.Fatal(err)
					}
				}
			}
			var rows uint64
			if err := ch.Conn.QueryRow(t.Context(), "SELECT count() FROM events WHERE project_id = ?", project).Scan(&rows); err != nil || rows != state.rows {
				t.Fatalf("%s: %d rows, want %d (%v)", state.name, rows, state.rows, err)
			}
			for _, c := range []struct {
				name        string
				aggregation insightsv1.AggregationType
				ask         ask
				want        []string
			}{
				{"sum", sum, nil, ann("all", "92", "1 skipped")},
				{"total", total, nil, ann("all", "4")},
				{"unique", unique, nil, ann("all", "100")},
				{"sum of what was over 85 at first", sum, over("85"), ann("all", "0")},
				{"total of what was over 85 at first", total, over("85"), ann("all", "0")},
				{"unique of what was over 85 at first", unique, over("85"), ann("all", "0")},
				{"sum of what is over 6 now", sum, over("6"), ann("all", "87")},
				{"total of what is over 6 now", total, over("6"), ann("all", "2")},
				{"unique of what is over 6 now", unique, over("6"), ann("all", "100")},
				{"by campaign", total, split(10), ann("winter", "4")},
				{"sign-ups of the campaign it is now", total, after("winter"), ann("all", "4")},
				{"sign-ups of the campaign it was at first", total, after("spring"), []string{"everybody, 0:"}},
				{"sign-ups from the country it is now", total, signupsFrom("IN"), ann("all", "1")},
				{"sign-ups from the country it was at first", total, signupsFrom("US"), []string{"everybody, 0:"}},
			} {
				if got := askRetentionTotals(t, executor, project, state.now, func(req *insightsv1.QueryRequest) {
					from(at(1, 0), at(5, 0))(req)
					counting(c.aggregation)(req)
					if c.ask != nil {
						c.ask(req)
					}
				}); !slices.Equal(got, c.want) {
					t.Errorf("%s, %s: got %q, want %q", state.name, c.name, got, c.want)
				}
			}
		}
	})
}

// ClickHouse should leave out events of other kinds before FINAL merges copies. If it didn't, the chart
// would only take longer, which no answer shows. What isn't in the sort key has to wait for the merge,
// or an older copy would count where the newest one fails a filter.
func TestIntegration_RetentionTotalsFiltersKindsFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	from, to := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	insertActions(t, ch.Conn, "acme", action{kind: "signup", user: "ann", at: from})
	req := lifetimeValueRequest()
	req.SetTimeRange(statsRange(from, to))
	// Had both events the same end, ClickHouse would find their kinds without a condition of their own.
	sql, args, err := insights.RetentionTotalsQuery(req, "acme", to, to.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	plan := explainPlan(t.Context(), t, ch.Conn, "actions = 1", sql, args)
	_, first, _ := strings.Cut(plan, "Prewhere filter column:")
	first, _, _ = strings.Cut(first, "\n")
	if want := "project_id = 'acme' AND kind IN ('signup', 'purchase')"; strings.TrimSpace(first) != want {
		t.Errorf("before it merges copies, ClickHouse filters by %q, want %q:\n%s", first, want, plan)
	}
}

// lifetimeValueRequest asks by day what people who signed up have spent.
func lifetimeValueRequest() *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(),
			Events: []*insightsv1.EventQuery{
				insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build(),
				insightsv1.EventQuery_builder{
					Event:       commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build(),
					Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(), AggregationProperty: proto.String("amount"),
				}.Build(),
			},
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

// askRetentionTotals sends a lifetimeValueRequest that change has changed, and writes the answer out.
func askRetentionTotals(t *testing.T, executor *insights.Executor, project string, now time.Time, change func(*insightsv1.QueryRequest)) []string {
	t.Helper()
	req := lifetimeValueRequest()
	change(req)
	if err := protovalidate.Validate(req); err != nil {
		t.Fatal(err)
	}
	resp, err := insights.ExecuteQuery(t.Context(), executor, project, req, now)
	if err != nil {
		t.Fatal(err)
	}
	return insights.RetentionTotalsLines(resp.GetRetention())
}
