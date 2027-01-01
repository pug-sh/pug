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
	session    string   // the name of its session, empty for one of its own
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
		session := uuid.New()
		if e.session != "" {
			session = uuid.NewSHA1(uuid.Nil, []byte(e.session))
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(e.id, project, e.user, e.kind, auto, custom, e.at, session.String())...); err != nil {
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
	spent := func(at time.Time, amount any, props ...string) action {
		return action{kind: "ad_spend", user: "ads", at: at, amount: amount, props: props}
	}
	saw := func(user string, at time.Time, props ...string) action {
		return action{kind: "page_view", user: user, at: at, props: props}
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
		return func(req *insightsv1.QueryRequest) { req.GetSpec().GetEvents()[1].SetAggregation(a) }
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

	perConverted := as(insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON)
	onOrAfter := func(req *insightsv1.QueryRequest) {
		counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED)(req)
		as(insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER)(req)
	}
	alone := func(req *insightsv1.QueryRequest) { req.GetSpec().SetEvents(req.GetSpec().GetEvents()[:1]) }
	firstEver := func(req *insightsv1.QueryRequest) {
		req.GetSpec().SetRetentionJoin(insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER)
	}
	fromUS := func(req *insightsv1.QueryRequest) {
		req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
	}
	withRobots := func(req *insightsv1.QueryRequest) { req.GetSpec().SetIncludeBots(true) }
	cameBack := func(req *insightsv1.QueryRequest) {
		counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED)(req)
		as(insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK)(req)
	}
	by24Hours := func(req *insightsv1.QueryRequest) { req.GetSpec().SetRetentionRollingDays(true) }
	// onDays asks for ranges of days, by the first and the last of each in turn.
	onDays := func(days ...int32) ask {
		return func(req *insightsv1.QueryRequest) {
			var ranges []*insightsv1.RetentionDayRange
			for r := range slices.Chunk(days, 2) {
				ranges = append(ranges, insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(r[0]), LastDay: proto.Int32(r[1])}.Build())
			}
			req.GetSpec().SetRetentionDayRanges(ranges)
		}
	}
	// onSpend asks for the return on what ad_spend events add up, by what they call each breakdown.
	onSpend := func(properties ...string) ask {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetRetentionMeasure(insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND)
			req.GetSpec().SetRetentionSpend(insightsv1.RetentionSpend_builder{
				Event: commonv1.EventFilter_builder{Kind: proto.String("ad_spend")}.Build(), AmountProperty: proto.String("amount"), BreakdownProperties: properties,
			}.Build())
		}
	}
	spentWhere := func(f commonv1.PropertyFilter_builder) ask {
		return func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetRetentionSpend().GetEvent().SetFilters([]*commonv1.PropertyFilter{f.Build()})
		}
	}
	equals := func(property, value string) commonv1.PropertyFilter_builder {
		return commonv1.PropertyFilter_builder{
			Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(value),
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

	ads := append(slices.Clone(example), spent(at(1, 6), 20.0, "currency", "USD"), spent(at(2, 6), 10.0, "currency", "USD"))
	// di came without a campaign, and paid.
	byCampaign := []action{joined("ann", at(1, 9), "$utmCampaign", "spring"), joined("bob", at(1, 9), "$utmCampaign", "spring"), joined("cy", at(2, 9), "$utmCampaign", "summer"),
		joined("di", at(1, 9)), paid("ann", at(1, 11), 10.0), paid("ann", at(2, 11), 4.0), paid("di", at(1, 11), 30.0),
		spent(at(1, 6), 20.0, "campaign", "spring"), spent(at(2, 6), 10.0, "campaign", "summer")}

	// di never comes back.
	comeBack := []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("cy", at(1, 9)), joined("di", at(1, 9)),
		paid("ann", at(2, 9), nil), paid("ann", at(4, 9), nil), paid("bob", at(3, 9), nil), paid("cy", at(1, 10), nil)}

	// ann buys on the day she joins and twice on the next, bob on that one and later without an amount, and cy never.
	spree := []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("cy", at(1, 9)),
		paid("ann", at(1, 10), 10.0), paid("ann", at(2, 10), 4.0), paid("ann", at(2, 11), 2.0), paid("bob", at(2, 12), 3.0), paid("bob", at(4, 12), nil)}

	// A robot signed up as cy in December, and di signed up in the first moment of the picked days.
	december := []action{joined("ann", at(-11, 9)), joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("cy", at(-11, 9), "$bot", "true"), joined("cy", at(1, 9)), joined("di", at(1, 0)),
		paid("ann", at(1, 10), 50.0), paid("bob", at(1, 10), 3.0)}

	santiagoDays := []action{joined("ann", september(5, 23, 30)), paid("ann", september(6, 1, 10), nil), joined("bob", september(5, 10, 0)), paid("bob", september(7, 0, 30), nil)}

	const oneID = "6f0c1d1e-8a53-4c0e-9d0b-0c3f5a8e2b11"

	const oneAccount, sameAccount = "one account under three ids", "somebody who signed up in December under another id"
	const landed = "spend on new visitors, by the campaign of the page they land on"
	for _, project := range []string{oneAccount, sameAccount, landed} {
		for _, stmt := range []string{
			"INSERT INTO profiles (id, project_id, external_id, properties, create_time, update_time, insert_time) VALUES ('p7', ?, 'acme-7', '{}', now64(3), now64(3), now64(3))",
			"INSERT INTO profile_aliases (alias_id, profile_id, external_id, project_id) VALUES ('anon-1', 'p7', 'acme-7', ?)",
		} {
			if err := ch.Conn.Exec(t.Context(), stmt, project); err != nil {
				t.Fatal(err)
			}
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
		{"a refund as an amount below 0", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 10.0), paid("ann", at(1, 11), -4.0)}, at(2, 12), nil, []string{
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
			only(1, equals("currency", "USD")),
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
		{"filter_groups choose a later sign-up when the first fails them", []action{joined("ann", at(1, 9), "$country", "IN"), joined("ann", at(2, 9), "$country", "US"), paid("ann", at(2, 10), 5.0)}, at(3, 12), []ask{fromUS}, []string{
			"everybody, 1: 5 over [1]", "all, 1: 5 over [1]", "all, 2 Jan 00:00, 1: 5",
		}},
		{"purchases in one currency", []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), paid("ann", at(1, 10), 6.0, "currency", "USD"), paid("bob", at(1, 10), 500.0, "currency", "JPY")}, at(2, 12), []ask{
			only(1, equals("currency", "USD")),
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
		{"split by the campaign of the sign-up, not of a purchase before it", []action{paid("ann", at(1, 8), 9.0), joined("ann", at(1, 9), "campaign", "spring"), paid("ann", at(1, 10), 5.0)}, at(2, 12), []ask{split(10)}, []string{
			"everybody, 1: 5 over [1]", "spring, 1: 5 over [1]", "spring, 1 Jan 00:00, 1: 5",
		}},
		{"split without a limit, which means 10", []action{joined("ann", at(1, 9), "campaign", "spring"), paid("ann", at(1, 10), 5.0)}, at(2, 12), []ask{split(0)}, []string{
			"everybody, 1: 5 over [1]", "spring, 1: 5 over [1]", "spring, 1 Jan 00:00, 1: 5",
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
			"everybody, 1: 3 7 7 7 7 15 over [1 1 1 1 1 1]", "all, 1: 3 7 7 7 7 15 over [1 1 1 1 1 1]", "all, 29 Dec 00:00, 1: 3 7 7 7 7 15",
		}},
		{"by month", months, at(65, 12), []ask{by(insightsv1.Granularity_GRANULARITY_MONTH)}, []string{
			"everybody, 1: 7 15 over [1 1]", "all, 1: 7 15 over [1 1]", "all, 1 Jan 00:00, 1: 7 15",
		}},
		// 01:30 on January 2, and 22:30 on the same day.
		{"in Kolkata", []action{joined("ann", at(1, 20)), paid("ann", at(2, 17), 5.0)}, at(4, 0), []ask{from(time.Date(2026, 1, 1, 0, 0, 0, 0, kolkata), at(4, 0))}, []string{
			"everybody, 1: 5 5 over [1 1]", "all, 1: 5 5 over [1 1]", "all, 2 Jan 00:00, 1: 5 5",
		}},
		{"what somebody who has paid by then has paid", append(slices.Clone(example), paid("bob", at(2, 12), 2.0)), at(3, 12), []ask{perConverted}, []string{
			"everybody, 3: 10 8 by [1 2] over [3 2]", "all, 3: 10 8 by [1 2] over [3 2]",
			"all, 1 Jan 00:00, 2: 10 8 by [1 2]", "all, 2 Jan 00:00, 1: 0 by [0]",
		}},
		{"nobody has paid anything", []action{paid("ann", at(1, 8), 9.0), joined("ann", at(1, 9))}, at(2, 12), []ask{perConverted}, []string{
			"everybody, 1: 0 by [0] over [1]", "all, 1: 0 by [0] over [1]", "all, 1 Jan 00:00, 1: 0 by [0]",
		}},
		// ann's first purchase has no amount and bob's is free. cy buys twice in one moment.
		{"who has paid, by events as they come", []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("cy", at(1, 9)),
			paid("ann", at(1, 10), nil), paid("ann", at(2, 10), 6.0), paid("bob", at(1, 10), 0.0), paid("cy", at(1, 10), 1.0), paid("cy", at(1, 10), 2.0)}, at(3, 12), []ask{perConverted}, []string{
			"everybody, 3: 1.5 3 by [2 3] over [3 3]", "all, 3: 1.5 3 by [2 3] over [3 3]", "all, 1 Jan 00:00, 3: 1.5 3 by [2 3]", "1 skipped",
		}},
		{"how often somebody buys who does at all", []action{joined("ann", at(1, 9)), joined("bob", at(1, 9)), joined("cy", at(1, 9)),
			paid("ann", at(1, 10), nil), paid("ann", at(1, 11), 1.0), paid("ann", at(2, 11), 1.0), paid("bob", at(2, 10), 1.0)}, at(3, 12), []ask{
			counting(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), perConverted,
		}, []string{
			"everybody, 3: 2 2 by [1 2] over [3 3]", "all, 3: 2 2 by [1 2] over [3 3]", "all, 1 Jan 00:00, 3: 2 2 by [1 2]",
		}},
		{"who came back on a day or after it", comeBack, at(5, 12), []ask{from(at(1, 0), at(2, 0)), onOrAfter}, []string{
			"everybody, 4: 75 50 50 25 over [4 4 4 4]", "all, 4: 75 50 50 25 over [4 4 4 4]", "all, 1 Jan 00:00, 4: 75 50 50 25",
		}},
		{"nor does the aggregation change who came back on a day or after it", comeBack, at(5, 12), []ask{onOrAfter, counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)}, []string{
			"everybody, 4: 75 50 50 25 over [4 4 4 4]", "all, 4: 75 50 50 25 over [4 4 4 4]", "all, 1 Jan 00:00, 4: 75 50 50 25",
		}},
		{"who came back today, and who will later today", append(slices.Clone(comeBack), paid("bob", at(5, 9), nil), paid("cy", at(5, 13), nil)), at(5, 12), []ask{onOrAfter}, []string{
			"everybody, 4: 75 50 50 50 over [4 4 4 4]", "all, 4: 75 50 50 50 over [4 4 4 4]", "all, 1 Jan 00:00, 4: 75 50 50 50",
		}},
		{"who came back after the last hour there is a value for", comeBack, at(6, 12), []ask{onOrAfter, by(insightsv1.Granularity_GRANULARITY_HOUR)}, []string{
			"everybody, 4: 75 75" + strings.Repeat(" 50", 47) + " over [4" + strings.Repeat(" 4", 48) + "]",
			"all, 4: 75 75" + strings.Repeat(" 50", 47) + " over [4" + strings.Repeat(" 4", 48) + "]",
			"all, 1 Jan 09:00, 4: 75 75" + strings.Repeat(" 50", 47),
		}},
		{"what comes before the sign-up or with it", []action{paid("ann", at(1, 8), nil), joined("ann", at(1, 9)), joined("bob", at(1, 9)), paid("bob", at(1, 9), nil)}, at(3, 12), []ask{onOrAfter}, []string{
			"everybody, 2: 50 0 over [2 2]", "all, 2: 50 0 over [2 2]", "all, 1 Jan 00:00, 2: 50 0",
		}},
		{"who bought again on a day or after it", once, at(6, 12), []ask{buying, onOrAfter, alone}, []string{
			"everybody, 2: 100 50 100 100 0 over [2 2 1 1 1]", "all, 2: 100 50 100 100 0 over [2 2 1 1 1]",
			"all, 1 Jan 00:00, 1: 100 100 100 100 0", "all, 4 Jan 00:00, 1: 100 0",
		}},
		// Only sign-ups have a country here.
		{"filter_groups choose who may come back by their sign-up", []action{joined("ann", at(1, 9), "$country", "US"), joined("bob", at(1, 9), "$country", "IN"), paid("ann", at(2, 9), nil), paid("bob", at(2, 9), nil)},
			at(3, 12), []ask{onOrAfter, func(req *insightsv1.QueryRequest) {
				req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
			}}, []string{
				"everybody, 1: 100 100 over [1 1]", "all, 1: 100 100 over [1 1]", "all, 1 Jan 00:00, 1: 100 100",
			}},
		{"who had never signed up before", december, at(2, 12), []ask{firstEver}, []string{
			"everybody, 3: 1 over [3]", "all, 3: 1 over [3]", "all, 1 Jan 00:00, 3: 1",
		}},
		{"who had never signed up before, a robot included", december, at(2, 12), []ask{firstEver, withRobots}, []string{
			"everybody, 2: 1.5 over [2]", "all, 2: 1.5 over [2]", "all, 1 Jan 00:00, 2: 1.5",
		}},
		{sameAccount, []action{joined("anon-1", at(-11, 9)), joined("acme-7", at(1, 9)), joined("p7", at(2, 9)), joined("bob", at(1, 9)), paid("acme-7", at(1, 10), 50.0), paid("bob", at(1, 10), 3.0)}, at(2, 12), []ask{firstEver}, []string{
			"everybody, 1: 3 over [1]", "all, 1: 3 over [1]", "all, 1 Jan 00:00, 1: 3",
		}},
		// ann's second sign-up is from the US, and so is all of bob's.
		{"whose first sign-up ever was from the US", []action{joined("ann", at(1, 9), "$country", "IN"), joined("ann", at(2, 9), "$country", "US"), joined("bob", at(2, 9), "$country", "US"), joined("bob", at(3, 9), "$country", "US"),
			paid("ann", at(2, 10), 50.0), paid("bob", at(2, 10), 3.0)}, at(3, 12), []ask{firstEver, fromUS}, []string{
			"everybody, 1: 3 over [1]", "all, 1: 3 over [1]", "all, 2 Jan 00:00, 1: 3",
		}},
		{"who had never signed up before, not from another country either", []action{joined("ann", at(-11, 9), "$country", "IN"), joined("ann", at(1, 9), "$country", "US"), joined("bob", at(1, 9), "$country", "US"),
			paid("ann", at(1, 10), 50.0), paid("bob", at(1, 10), 3.0)}, at(2, 12), []ask{firstEver, fromUS}, []string{
			"everybody, 1: 3 over [1]", "all, 1: 3 over [1]", "all, 1 Jan 00:00, 1: 3",
		}},
		{"who had never signed up before, not over a year ago either", []action{joined("ann", at(-400, 9)), joined("ann", at(1, 9)), joined("bob", at(1, 9)),
			paid("ann", at(1, 10), 50.0), paid("bob", at(1, 10), 3.0)}, at(2, 12), []ask{firstEver}, []string{
			"everybody, 1: 3 over [1]", "all, 1: 3 over [1]", "all, 1 Jan 00:00, 1: 3",
		}},
		{"who had never signed up before, and somebody who never did", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 6.0), paid("bob", at(1, 10), 100.0)}, at(2, 12), []ask{firstEver}, []string{
			"everybody, 1: 6 over [1]", "all, 1: 6 over [1]", "all, 1 Jan 00:00, 1: 6",
		}},
		// ann only bought something small in December.
		{"whose first purchase over 17 ever it was", []action{paid("ann", at(-11, 9), 6.0), paid("ann", at(1, 9), 60.0), paid("bob", at(-11, 9), 70.0), paid("bob", at(1, 9), 80.0)}, at(2, 12), []ask{buying, only(0, over17("amount")), firstEver}, []string{
			"everybody, 1: 60 over [1]", "all, 1: 60 over [1]", "all, 1 Jan 00:00, 1: 60",
		}},
		// The visitor signs up and pays as acme-7, on pages without a campaign. bob first came in December, and cy came without an ad.
		{landed, []action{saw("anon-1", at(1, 9), "$utmCampaign", "spring"), saw("anon-1", at(1, 10)), joined("acme-7", at(1, 10)), paid("acme-7", at(1, 11), 5.0),
			saw("bob", at(-11, 9)), saw("bob", at(1, 9), "$utmCampaign", "spring"), paid("bob", at(1, 10), 60.0), saw("cy", at(1, 9)), paid("cy", at(1, 10), 30.0),
			spent(at(1, 6), 10.0, "campaign", "spring")}, at(2, 12), []ask{onSpend("campaign"), split(10), firstEver, func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetEvents()[0].GetEvent().SetKind("page_view")
			req.GetSpec().GetBreakdowns()[0].SetProperty("$utmCampaign")
		}}, []string{
			"everybody, 2 for 10: 50 over [1] for [10]",
			"spring, 1 for 10: 50 over [1] for [10]", "spring, 1 Jan 00:00, 1 for 10: 50",
			", 1 for 0:", ", 1 Jan 00:00, 1 for 0:",
		}},
		{"spend on people who had never signed up before", append(slices.Clone(december), spent(at(1, 6), 12.0)), at(2, 12), []ask{onSpend(), firstEver}, []string{
			"everybody, 3 for 12: 25 over [3] for [12]", "all, 3 for 12: 25 over [3] for [12]", "all, 1 Jan 00:00, 3 for 12: 25",
		}},
		// ann came back after 10 hours, and bob after 25.
		{"who came back in each 24 hours since they joined", []action{joined("ann", at(1, 22)), paid("ann", at(2, 8), nil), joined("bob", at(1, 9)), paid("bob", at(2, 10), nil)}, at(4, 12), []ask{
			from(at(1, 0), at(2, 0)), cameBack, by24Hours,
		}, []string{
			"everybody, 2: 50 50 over [2 2]", "all, 2: 50 50 over [2 2]", "all, 1 Jan 00:00, 2: 50 50",
		}},
		// cy came back twice in her second 24 hours.
		{"right before 24 hours, and right after them", []action{joined("ann", at(1, 9)), paid("ann", at(2, 9).Add(-time.Millisecond), nil), joined("bob", at(1, 9)), paid("bob", at(2, 9), nil),
			joined("cy", at(1, 9)), paid("cy", at(2, 10), nil), paid("cy", at(2, 11), nil)}, at(4, 12), []ask{cameBack, by24Hours}, []string{
			"everybody, 3: 33.33 66.67 over [3 3]", "all, 3: 33.33 66.67 over [3 3]", "all, 1 Jan 00:00, 3: 33.33 66.67",
		}},
		{"nor does the aggregation change who came back in each 24 hours", comeBack, at(6, 12), []ask{by24Hours, cameBack, counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)}, []string{
			"everybody, 4: 25 25 25 25 over [4 4 4 4]", "all, 4: 25 25 25 25 over [4 4 4 4]", "all, 1 Jan 00:00, 4: 25 25 25 25",
		}},
		{"24 hours that aren't over for who joins at midnight", []action{joined("ann", at(1, 0)), paid("ann", at(1, 1), nil)}, at(3, 0).Add(-time.Millisecond), []ask{cameBack, by24Hours}, []string{
			"everybody, 1:", "all, 1:", "all, 1 Jan 00:00, 1:",
		}},
		{"24 hours that are over for everybody the picked days have", []action{joined("ann", at(1, 0)), paid("ann", at(1, 1), nil)}, at(2, 12), []ask{from(at(1, 0), at(1, 12)), cameBack, by24Hours}, []string{
			"everybody, 1: 100 over [1]", "all, 1: 100 over [1]", "all, 1 Jan 00:00, 1: 100",
		}},
		{"what people have spent by the end of each 24 hours", []action{joined("ann", at(1, 9)), paid("ann", at(2, 8), 10.0), paid("ann", at(2, 10), 4.0), paid("ann", at(2, 11), nil), paid("ann", at(5, 8), nil)}, at(5, 12), []ask{by24Hours}, []string{
			"everybody, 1: 10 14 14 over [1 1 1]", "all, 1: 10 14 14 over [1 1 1]", "all, 1 Jan 00:00, 1: 10 14 14", "1 skipped",
		}},
		{"who has bought something by the end of each 24 hours", spree, at(4, 12), []ask{by24Hours, counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)}, []string{
			"everybody, 3: 33.33 66.67 over [3 3]", "all, 3: 33.33 66.67 over [3 3]", "all, 1 Jan 00:00, 3: 33.33 66.67",
		}},
		// ann's last time is 72 hours after she joined, on a day that isn't over.
		{"who came back in some 24 hours or after them", comeBack, at(5, 12), []ask{by24Hours, onOrAfter}, []string{
			"everybody, 4: 75 50 50 over [4 4 4]", "all, 4: 75 50 50 over [4 4 4]", "all, 1 Jan 00:00, 4: 75 50 50",
		}},
		{"who came back after the last 24 hours there is a value for", []action{joined("ann", at(1, 9)), paid("ann", at(100, 9), nil)}, at(130, 12), []ask{by24Hours, onOrAfter}, []string{
			"everybody, 1:" + strings.Repeat(" 100", 91) + " over [1" + strings.Repeat(" 1", 90) + "]", "all, 1:" + strings.Repeat(" 100", 91) + " over [1" + strings.Repeat(" 1", 90) + "]",
			"all, 1 Jan 00:00, 1:" + strings.Repeat(" 100", 91),
		}},
		{"up to the 24 hours after 90 days", []action{joined("ann", at(1, 10)), paid("ann", at(91, 10), nil), paid("ann", at(92, 10), nil)}, at(130, 12), []ask{cameBack, by24Hours}, []string{
			"everybody, 1:" + strings.Repeat(" 0", 90) + " 100 over [1" + strings.Repeat(" 1", 90) + "]", "all, 1:" + strings.Repeat(" 0", 90) + " 100 over [1" + strings.Repeat(" 1", 90) + "]",
			"all, 1 Jan 00:00, 1:" + strings.Repeat(" 0", 90) + " 100",
		}},
		{"who bought again in some 24 hours", once, at(6, 12), []ask{from(at(1, 0), at(2, 0)), buying, cameBack, alone, by24Hours}, []string{
			"everybody, 1: 100 0 0 100 over [1 1 1 1]", "all, 1: 100 0 0 100 over [1 1 1 1]", "all, 1 Jan 00:00, 1: 100 0 0 100",
		}},
		// ann came back on two of the first days.
		{"who came back on some days", comeBack, at(9, 12), []ask{from(at(1, 0), at(2, 0)), cameBack, onDays(1, 3, 4, 7)}, []string{
			"everybody, 4: 50 0 over [4 4]", "all, 4: 50 0 over [4 4]", "all, 1 Jan 00:00, 4: 50 0",
		}},
		{"who came back on some days, which aren't all over", comeBack, at(9, 0).Add(-time.Millisecond), []ask{cameBack, onDays(1, 3, 4, 7)}, []string{
			"everybody, 4: 50 over [4]", "all, 4: 50 over [4]", "all, 1 Jan 00:00, 4: 50",
		}},
		{"the share of buyers on some days", spree, at(5, 12), []ask{onDays(0, 0, 1, 1, 0, 1), counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS)}, []string{
			"everybody, 3: 33.33 66.67 66.67 over [3 3 3]", "all, 3: 33.33 66.67 66.67 over [3 3 3]", "all, 1 Jan 00:00, 3: 33.33 66.67 66.67",
		}},
		{"how many bought something on some days", spree, at(5, 12), []ask{onDays(0, 0, 1, 1), counting(insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS), as(insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL)}, []string{
			"everybody, 3: 1 2 over [3 3]", "all, 3: 1 2 over [3 3]", "all, 1 Jan 00:00, 3: 1 2",
		}},
		{"how often they bought something on some days", spree, at(5, 12), []ask{onDays(0, 0, 1, 1), counting(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)}, []string{
			"everybody, 3: 0.3333 1 over [3 3]", "all, 3: 0.3333 1 over [3 3]", "all, 1 Jan 00:00, 3: 0.3333 1",
		}},
		// Bob's purchase without an amount is in the last two ranges.
		{"what they spent on days that overlap", spree, at(6, 12), []ask{onDays(0, 1, 1, 3, 2, 3)}, []string{
			"everybody, 3: 6.333 3 0 over [3 3 3]", "all, 3: 6.333 3 0 over [3 3 3]", "all, 1 Jan 00:00, 3: 6.333 3 0", "1 skipped",
		}},
		{"what they spent on days of which only the first are over", spree, at(5, 0).Add(-time.Millisecond), []ask{onDays(0, 1, 1, 3, 2, 3)}, []string{
			"everybody, 3: 6.333 over [3]", "all, 3: 6.333 over [3]", "all, 1 Jan 00:00, 3: 6.333",
		}},
		{"what somebody who paid on some days paid on them", spree, at(5, 12), []ask{onDays(0, 0, 1, 1, 2, 3), perConverted}, []string{
			"everybody, 3: 10 4.5 0 by [1 2 0] over [3 3 3]", "all, 3: 10 4.5 0 by [1 2 0] over [3 3 3]", "all, 1 Jan 00:00, 3: 10 4.5 0 by [1 2 0]", "1 skipped",
		}},
		{"return on ad spend on some days", append(slices.Clone(spree), spent(at(1, 6), 20.0)), at(5, 12), []ask{onDays(0, 0, 1, 1), onSpend()}, []string{
			"everybody, 3 for 20: 50 45 over [3 3] for [20 20]", "all, 3 for 20: 50 45 over [3 3] for [20 20]", "all, 1 Jan 00:00, 3 for 20: 50 45",
		}},
		{"who came back on some days since the first time ever", append(slices.Clone(december), paid("bob", at(2, 9), nil)), at(4, 12), []ask{onDays(0, 0, 1, 1), cameBack, firstEver}, []string{
			"everybody, 3: 33.33 33.33 over [3 3]", "all, 3: 33.33 33.33 over [3 3]", "all, 1 Jan 00:00, 3: 33.33 33.33",
		}},
		// Only sign-ups have a country here.
		{"filter_groups choose who may come back on some days by their sign-up", []action{joined("ann", at(1, 9), "$country", "US"), joined("bob", at(1, 9), "$country", "IN"), paid("ann", at(2, 9), nil), paid("bob", at(2, 9), nil)},
			at(3, 12), []ask{onDays(1, 1), cameBack, fromUS}, []string{
				"everybody, 1: 100 over [1]", "all, 1: 100 over [1]", "all, 1 Jan 00:00, 1: 100",
			}},
		// The week ends with bob's Sunday, whose third day is Wednesday.
		{"some days by week", []action{joined("ann", at(1, 9)), paid("ann", at(2, 9), nil), joined("bob", at(4, 23)), paid("bob", at(8, 0), nil)}, at(8, 0), []ask{
			onDays(1, 3), cameBack, by(insightsv1.Granularity_GRANULARITY_WEEK),
		}, []string{
			"everybody, 2: 50 over [2]", "all, 2: 50 over [2]", "all, 29 Dec 00:00, 2: 50",
		}},
		{"some days by week that aren't over for its Sunday", []action{joined("ann", at(1, 9)), paid("ann", at(2, 9), nil)}, at(8, 0).Add(-time.Millisecond), []ask{
			onDays(1, 3), cameBack, by(insightsv1.Granularity_GRANULARITY_WEEK),
		}, []string{
			"everybody, 1:", "all, 1:", "all, 29 Dec 00:00, 1:",
		}},
		{"some days by month, for who joined before the end of the picked days", []action{joined("ann", at(1, 9)), paid("ann", at(8, 9), nil), joined("bob", at(4, 9)), paid("bob", at(10, 23), nil)}, at(12, 0), []ask{
			onDays(7, 7), cameBack, by(insightsv1.Granularity_GRANULARITY_MONTH),
		}, []string{
			"everybody, 2: 50 over [2]", "all, 2: 50 over [2]", "all, 1 Jan 00:00, 2: 50",
		}},
		{"some 24-hour days by week", []action{joined("ann", at(1, 9)), paid("ann", at(2, 8), nil), joined("bob", at(4, 23)), paid("bob", at(5, 23), nil)}, at(6, 0), []ask{
			onDays(0, 0, 1, 1), cameBack, by24Hours, by(insightsv1.Granularity_GRANULARITY_WEEK),
		}, []string{
			"everybody, 2: 50 over [2]", "all, 2: 50 over [2]", "all, 29 Dec 00:00, 2: 50",
		}},
		// 01:30 on January 2, and 22:30 on the same day.
		{"some days in Kolkata", []action{joined("ann", at(1, 20)), paid("ann", at(2, 17), nil)}, at(4, 0), []ask{onDays(0, 0, 1, 1), cameBack, from(time.Date(2026, 1, 1, 0, 0, 0, 0, kolkata), at(4, 0))}, []string{
			"everybody, 1: 100 0 over [1 1]", "all, 1: 100 0 over [1 1]", "all, 2 Jan 00:00, 1: 100 0",
		}},
		{"some days without a time zone", []action{joined("ann", at(1, 9)), paid("ann", at(2, 9), nil)}, at(4, 0), []ask{onDays(1, 1), cameBack, func(req *insightsv1.QueryRequest) { req.SetTimezone("") }}, []string{
			"everybody, 1: 100 over [1]", "all, 1: 100 over [1]", "all, 1 Jan 00:00, 1: 100",
		}},
		// ann comes back after 40 minutes, and bob after 37 and a half hours.
		{"some days in Santiago, whose September 6 has 23 hours", santiagoDays, september(8, 0, 0), []ask{onDays(1, 1, 2, 2), cameBack, from(september(5, 0, 0), september(6, 1, 0))}, []string{
			"everybody, 2: 50 50 over [2 2]", "all, 2: 50 50 over [2 2]", "all, 5 Sep 00:00, 2: 50 50",
		}},
		{"24 hours in Santiago, whose September 6 has 23", santiagoDays, september(8, 0, 0), []ask{by24Hours, cameBack, from(september(5, 0, 0), september(6, 1, 0))}, []string{
			"everybody, 2: 50 over [2]", "all, 2: 50 over [2]", "all, 5 Sep 00:00, 2: 50",
		}},
		{"return on ad spend", ads, at(3, 12), []ask{onSpend()}, []string{
			"everybody, 3 for 30: 33.33 70 over [3 2] for [30 20]", "all, 3 for 30: 33.33 70 over [3 2] for [30 20]",
			"all, 1 Jan 00:00, 2 for 20: 50 70", "all, 2 Jan 00:00, 1 for 10: 0", "spent USD",
		}},
		{"by campaign, which the spend calls something else", byCampaign, at(3, 12), []ask{onSpend("campaign"), split(10), func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetBreakdowns()[0].SetProperty("$utmCampaign")
		}}, []string{
			"everybody, 4 for 30: 33.33 70 over [3 2] for [30 20]",
			"spring, 2 for 20: 50 70 over [2 2] for [20 20]", "spring, 1 Jan 00:00, 2 for 20: 50 70",
			"summer, 1 for 10: 0 over [1] for [10]", "summer, 2 Jan 00:00, 1 for 10: 0",
			", 1 for 0:", ", 1 Jan 00:00, 1 for 0:",
		}},
		{"by campaign, which the spend calls the same", []action{joined("ann", at(1, 9), "campaign", "spring"), paid("ann", at(1, 10), 5.0),
			spent(at(1, 6), 4.0, "campaign", "spring"), spent(at(1, 7), 6.0, "campaign", "spring"), spent(at(1, 7), 9.0, "campaign", "winter")}, at(2, 12), []ask{onSpend("campaign"), split(10)}, []string{
			"everybody, 1 for 19: 26.32 over [1] for [19]",
			"spring, 1 for 10: 50 over [1] for [10]", "spring, 1 Jan 00:00, 1 for 10: 50",
			"winter, 0 for 9: 0 over [0] for [9]", "winter, 1 Jan 00:00, 0 for 9: 0",
		}},
		{"spend before the picked days, after them and to come", []action{joined("ann", at(2, 9)), paid("ann", at(2, 10), 5.0), paid("ann", at(3, 10), 5.0),
			spent(at(1, 23), 1.0), spent(at(2, 0), 10.0), spent(at(3, 0), 100.0)}, at(4, 12), []ask{from(at(2, 0), at(3, 0)), onSpend()}, []string{
			"everybody, 1 for 10: 50 100 over [1 1] for [10 10]", "all, 1 for 10: 50 100 over [1 1] for [10 10]", "all, 2 Jan 00:00, 1 for 10: 50 100",
		}},
		{"spend dated later today", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 5.0), spent(at(1, 0), 10.0), spent(at(2, 11), 20.0), spent(at(2, 13), 40.0)}, at(2, 12), []ask{onSpend()}, []string{
			"everybody, 1 for 30: 50 over [1] for [10]", "all, 1 for 30: 50 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 50", "all, 2 Jan 00:00, 0 for 20:",
		}},
		{"spend corrected by an amount below 0", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 5.0), spent(at(1, 6), 12.0), spent(at(1, 7), -2.0)}, at(2, 12), []ask{onSpend()}, []string{
			"everybody, 1 for 10: 50 over [1] for [10]", "all, 1 for 10: 50 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 50",
		}},
		// As floats, what the first day's spend adds up to is a little above 0.
		{"spend taken back in full", []action{joined("ann", at(1, 9)), joined("bob", at(2, 9)), paid("ann", at(1, 10), 10.0), paid("bob", at(2, 10), 50.0),
			spent(at(1, 6), 14.5), spent(at(1, 7), 56.77), spent(at(1, 8), -71.27), spent(at(2, 6), 100.0)}, at(3, 12), []ask{onSpend()}, []string{
			"everybody, 2 for 100: 50 over [1] for [100]", "all, 2 for 100: 50 over [1] for [100]", "all, 1 Jan 00:00, 1 for 0:", "all, 2 Jan 00:00, 1 for 100: 50",
		}},
		{"spend whose amount the purchases call something else", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 5.0), spent(at(1, 6), nil, "cost", "10")}, at(2, 12), []ask{onSpend(), func(req *insightsv1.QueryRequest) {
			req.GetSpec().GetRetentionSpend().SetAmountProperty("cost")
		}}, []string{
			"everybody, 1 for 10: 50 over [1] for [10]", "all, 1 for 10: 50 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 50",
		}},
		{"rupees over dollars, and amounts as they come", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 500.0, "currency", "INR"),
			spent(at(1, 6), int64(7), "currency", "usd"), spent(at(1, 7), "1.5", "currency", "EUR"), spent(at(1, 8), 1.5, "currency", "Dollar"),
			spent(at(1, 8), nil, "currency", "GBP"), spent(at(1, 8), "abc"), spent(at(1, 8), "inf")}, at(2, 12), []ask{onSpend()}, []string{
			"everybody, 1 for 10: 5000 over [1] for [10]", "all, 1 for 10: 5000 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 5000",
			"INR", "spent EUR USD", "3 skipped of what was spent",
		}},
		{"spend in one currency", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 5.0),
			spent(at(1, 6), 10.0, "currency", "USD"), spent(at(1, 7), 90.0, "currency", "INR")}, at(2, 12), []ask{onSpend(), spentWhere(equals("currency", "USD"))}, []string{
			"everybody, 1 for 10: 50 over [1] for [10]", "all, 1 for 10: 50 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 50", "spent USD",
		}},
		// ann's country is the only one there is: neither her purchase nor the spend has any.
		{"filter_groups leave the spend alone", []action{joined("ann", at(1, 9), "$country", "US"), joined("bob", at(1, 9), "$country", "IN"),
			paid("ann", at(1, 10), 6.0), paid("bob", at(1, 10), 60.0), spent(at(1, 6), 10.0)}, at(2, 12), []ask{onSpend(), func(req *insightsv1.QueryRequest) {
			req.GetSpec().SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
		}}, []string{
			"everybody, 1 for 10: 60 over [1] for [10]", "all, 1 for 10: 60 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 60",
		}},
		{"spend tagged as a robot's, and under an id without cookies", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 5.0), spent(at(1, 6), 90.0, "$bot", "true"),
			{kind: "ad_spend", user: "cookieless-1", at: at(1, 6), amount: 10.0}}, at(2, 12), []ask{onSpend()}, []string{
			"everybody, 1 for 10: 50 over [1] for [10]", "all, 1 for 10: 50 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 50",
		}},
		{"spend tagged as a robot's, with robots", []action{joined("ann", at(1, 9)), paid("ann", at(1, 10), 5.0), spent(at(1, 6), 10.0, "$bot", "true")}, at(2, 12), []ask{
			onSpend(), func(req *insightsv1.QueryRequest) { req.GetSpec().SetIncludeBots(true) },
		}, []string{
			"everybody, 1 for 10: 50 over [1] for [10]", "all, 1 for 10: 50 over [1] for [10]", "all, 1 Jan 00:00, 1 for 10: 50",
		}},
		{"spend by week", []action{joined("ann", at(1, 9)), paid("ann", at(5, 9), 5.0), paid("ann", at(6, 9), 1.0), spent(at(1, 6), 4.0), spent(at(4, 6), 6.0), spent(at(5, 6), 100.0)}, at(12, 12), []ask{
			from(at(1, 0), at(6, 0)), onSpend(), by(insightsv1.Granularity_GRANULARITY_WEEK),
		}, []string{
			"everybody, 1 for 110: 0 60 over [1 1] for [110 10]", "all, 1 for 110: 0 60 over [1 1] for [110 10]", "all, 29 Dec 00:00, 1 for 10: 0 60", "all, 5 Jan 00:00, 0 for 100: 0",
		}},
		// 01:30 on January 2.
		{"spend in Kolkata", []action{joined("ann", at(1, 20)), paid("ann", at(2, 17), 5.0), spent(at(1, 20), 10.0)}, at(4, 0), []ask{onSpend(), from(time.Date(2026, 1, 1, 0, 0, 0, 0, kolkata), at(4, 0))}, []string{
			"everybody, 1 for 10: 50 50 over [1 1] for [10 10]", "all, 1 for 10: 50 50 over [1 1] for [10 10]", "all, 2 Jan 00:00, 1 for 10: 50 50",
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
		cohorts := func(zone *time.Location, g insightsv1.Granularity, asks ...ask) []string {
			req := lifetimeValueRequest()
			for _, a := range append(asks, from(at(1, 0).In(zone), at(10, 0).In(zone)), by(g)) {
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
				got := cohorts(zone, g)
				want := cohorts(zone, g, counting(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL), as(insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK))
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
		cost := spent(at(1, 6), 500.0)
		for _, e := range []*action{&signup, &raised, &lowered, &noAmount, &cost} {
			e.id = uuid.NewString()
		}
		insertActions(t, ch.Conn, project, signup, raised, lowered, noAmount, cost, paid("ann", at(1, 10), 5.0))
		time.Sleep(5 * time.Millisecond)
		signup.props, raised.amount, lowered.amount, cost.amount = []string{"campaign", "winter", "$country", "IN"}, 7.0, 80.0, 46.0
		insertActions(t, ch.Conn, project, signup, raised, lowered, noAmount, cost)

		// bob's sign-up in December was after another campaign, it turned out.
		december := joined("bob", at(-11, 9), "campaign", "spring")
		december.id = uuid.NewString()
		insertActions(t, ch.Conn, project+", before", december, joined("bob", at(1, 9), "campaign", "spring"))
		time.Sleep(5 * time.Millisecond)
		december.props = []string{"campaign", "winter"}
		insertActions(t, ch.Conn, project+", before", december)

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
		}{{"two rows", 11, at(2, 12)}, {"merged", 6, at(2, 13)}} {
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
				{"sum by what the ads cost now", sum, onSpend(), []string{
					"everybody, 1 for 46: 200 over [1] for [46]", "all, 1 for 46: 200 over [1] for [46]", "all, 1 Jan 00:00, 1 for 46: 200", "1 skipped",
				}},
				{"sum by ads that cost over 100 at first", sum, func(req *insightsv1.QueryRequest) {
					onSpend()(req)
					spentWhere(commonv1.PropertyFilter_builder{Property: proto.String("amount"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_GT.Enum(), Value: proto.String("100")})(req)
				}, []string{"everybody, 1 for 0:", "all, 1 for 0:", "all, 1 Jan 00:00, 1 for 0:"}},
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
			if got, want := askRetentionTotals(t, executor, project+", before", state.now, func(req *insightsv1.QueryRequest) {
				from(at(1, 0), at(5, 0))(req)
				after("spring")(req)
				firstEver(req)
			}), ann("all", "0"); !slices.Equal(got, want) {
				t.Errorf("%s, the first sign-up of spring ever: got %q, want %q", state.name, got, want)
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
	filtersFirst := func(sql string, args []any, want string) {
		t.Helper()
		plan := explainPlan(t.Context(), t, ch.Conn, "actions = 1", sql, args)
		_, first, _ := strings.Cut(plan, "Prewhere filter column:")
		first, _, _ = strings.Cut(first, "\n")
		if strings.TrimSpace(first) != want {
			t.Errorf("before it merges copies, ClickHouse filters by %q, want %q:\n%s", first, want, plan)
		}
	}
	filtersFirst(sql, args, "project_id = 'acme' AND kind IN ('signup', 'purchase')")

	req.GetSpec().SetRetentionSpend(insightsv1.RetentionSpend_builder{
		Event: commonv1.EventFilter_builder{Kind: proto.String("ad_spend")}.Build(), AmountProperty: proto.String("amount"),
	}.Build())
	if sql, args, err = insights.RetentionSpendQuery(req, "acme", to); err != nil {
		t.Fatal(err)
	}
	filtersFirst(sql, args, "project_id = 'acme' AND kind = 'ad_spend'")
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
			RetentionMeasure: insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON.Enum(),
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
