package insights_test

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	aggTotal      = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
	aggUnique     = insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	aggPerUser    = insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG
	aggSum        = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
	aggAvg        = insightsv1.AggregationType_AGGREGATION_TYPE_AVG
	aggMin        = insightsv1.AggregationType_AGGREGATION_TYPE_MIN
	aggMax        = insightsv1.AggregationType_AGGREGATION_TYPE_MAX
	aggPercentile = insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE
	aggTrimmed    = insightsv1.AggregationType_AGGREGATION_TYPE_TRIMMED_AVG
	aggMode       = insightsv1.AggregationType_AGGREGATION_TYPE_MODE
	aggDistinct   = insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT
	aggStddev     = insightsv1.AggregationType_AGGREGATION_TYPE_STDDEV
)

// amounts is an event of kind that aggregates its property amount.
func amounts(kind string, agg insightsv1.AggregationType) *insightsv1.EventQuery {
	ev := eventRow(kind, agg)
	ev.SetAggregationProperty("amount")
	return ev
}

func percentile(kind string, p float64) *insightsv1.EventQuery {
	ev := amounts(kind, aggPercentile)
	ev.SetPercentile(p)
	return ev
}

// Each statistic of a few values, against numbers worked out by hand: as a day's point and as the
// total of a chart that has them all and of one that has it alone, and as a single number.
func TestIntegrationStatisticsOfAProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_statistics"
	day := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

	numbers := func(from, to int, more ...any) []any {
		for i := from; i <= to; i++ {
			more = append(more, float64(i))
		}
		return more
	}
	names := []string{"percentile 1", "median", "percentile 99.9", "average without extremes", "most common", "different values", "standard deviation"}
	cases := []struct {
		name   string
		values []any      // each event's amount, nil for an event without one
		want   [7]float64 // in names' order
	}{
		{"one value", []any{7.25}, [7]float64{7.25, 7.25, 7.25, 7.25, 7.25, 1, 0}},
		{"two values", []any{1.0, 2.0}, [7]float64{1.01, 1.5, 1.999, 1.5, 1, 2, 0.7071067811865476}},
		{"an odd count", []any{3.0, 1.0, 2.0}, [7]float64{1.02, 2, 2.998, 2, 1, 3, 1}},
		{"an even count", numbers(1, 10), [7]float64{1.09, 5.5, 9.991, 5.5, 1, 10, 3.0276503540974917}},
		{"one more common than the others", []any{5.0, 1.0, 9.0, 5.0}, [7]float64{1.12, 5, 8.988, 5, 5, 3, 3.265986323710904}},
		{"two equally common", []any{3.0, 1.0, 3.0, 2.0, 1.0}, [7]float64{1, 2, 3, 2, 1, 3, 1}},
		{"all equal", []any{4.0, 4.0, 4.0}, [7]float64{4, 4, 4, 4, 4, 1, 0}},
		{"19 values, too few to leave one out", numbers(1, 18, 1000.0), [7]float64{1.18, 10, 982.324, 61.63157894736842, 1, 19, 227.295502846042}},
		{"20 values, one left out at each end", numbers(1, 19, 1000.0), [7]float64{1.19, 10.5, 981.361, 10.5, 1, 20, 221.43847904101943}},
		{"40 values, two left out at each end", numbers(1, 38, -500.0, 900.0), [7]float64{-304.61, 19.5, 866.382, 19.5, -500, 40, 163.80663827693232}},
		{"below zero", []any{0.0, -5.0, 2.0, -1.0}, [7]float64{-4.88, -0.5, 1.994, -1, -5, 4, 2.943920288775949}},
		{"far from zero", []any{1e9 + 4, 1e9 + 7, 1e9 + 13, 1e9 + 16}, [7]float64{1e9 + 4.09, 1e9 + 10, 1e9 + 15.991, 1e9 + 10, 1e9 + 4, 4, 5.477225575051661}},
		{"numbers as text", []any{"10", "20.0"}, [7]float64{10.1, 15, 19.99, 15, 10, 2, 7.0710678118654755}},
		{"every type", []any{int64(2), 2.5, "3", true}, [7]float64{2.01, 2.5, 2.999, 2.5, 2, 4, 0.5}},
		{"texts and missing values among numbers", []any{"free", 10.0, nil, "", 20.0, "free"}, [7]float64{10.1, 15, 19.99, 15, 10, 3, 7.0710678118654755}},
		{"no number that is finite but one", []any{"nan", "inf", "-inf", "1e400", 3.0}, [7]float64{3, 3, 3, 3, 3, 5, 0}},
		{"texts alone", []any{"free", "pro", "free"}, [7]float64{0, 0, 0, 0, 0, 2, 0}},
		{"no values", []any{nil, nil}, [7]float64{}},
	}

	batch, err := ch.Conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	for i, c := range cases {
		for j, v := range c.values {
			custom := map[string]chcol.Variant{}
			switch v := v.(type) {
			case float64:
				custom["amount"] = chcol.NewVariantWithType(v, "Float64")
			case int64:
				custom["amount"] = chcol.NewVariantWithType(v, "Int64")
			case string:
				custom["amount"] = chcol.NewVariantWithType(v, "String")
			case bool:
				custom["amount"] = chcol.NewVariantWithType(v, "Bool")
			}
			if err := batch.Append(chq.PrepareEventInsertArgs(uuid.NewString(), projectID, "u1", fmt.Sprintf("kind_%d", i), nil, custom,
				day.Add(time.Duration(j)*time.Minute), uuid.NewString())...); err != nil {
				t.Fatalf("append: %v", err)
			}
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kind := fmt.Sprintf("kind_%d", i)
			all := []*insightsv1.EventQuery{
				percentile(kind, 1), percentile(kind, 50), percentile(kind, 99.9),
				amounts(kind, aggTrimmed), amounts(kind, aggMode), amounts(kind, aggDistinct), amounts(kind, aggStddev),
			}
			run := func(typ insightsv1.InsightType, events ...*insightsv1.EventQuery) *insightsv1.QueryResponse {
				t.Helper()
				resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
					Spec:        insightsv1.InsightQuerySpec_builder{InsightType: typ.Enum(), Events: events}.Build(),
					TimeRange:   statsTimeRange(day, day.AddDate(0, 0, 1)),
					Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				}.Build(), time.Now())
				if err != nil {
					t.Fatalf("%v of %v: %v", typ, events, err)
				}
				return resp
			}
			check := func(where string, series []*insightsv1.TrendSeries, want ...float64) {
				t.Helper()
				if len(series) != len(want) {
					t.Fatalf("%s: %d series, want %d", where, len(series), len(want))
				}
				for i, s := range series {
					if len(s.GetPoints()) != 1 || !near(s.GetPoints()[0].GetValue(), want[i]) || !s.HasTotal() || !near(s.GetTotal(), want[i]) {
						t.Errorf("%s, series %d: points %v and total %v (set: %v), want %v for both", where, i, s.GetPoints(), s.GetTotal(), s.HasTotal(), want[i])
					}
				}
			}
			check("all in one chart", run(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, all...).GetTrends().GetSeries(), c.want[:]...)
			for j, ev := range all {
				check(names[j]+" alone", run(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, ev).GetTrends().GetSeries(), c.want[j])
				if got := run(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, ev).GetSegmentation().GetTotal(); !near(got, c.want[j]) {
					t.Errorf("%s as one number: %v, want %v", names[j], got, c.want[j])
				}
			}
		})
	}
}

// sale is an event of the charts below. Its amount is "" when it has none.
type sale struct {
	at                                  time.Time
	kind, country, plan, person, amount string
	bot                                 bool
}

func (s sale) counts(ev *insightsv1.EventQuery) bool {
	if k := ev.GetEvent().GetKind(); k != "" && k != s.kind {
		return false
	}
	for _, f := range ev.GetEvent().GetFilters() {
		if f.GetValue() != s.plan {
			return false
		}
	}
	return true
}

// numbersIn are the amounts of sales that are numbers, in order.
func numbersIn(sales []sale) []float64 {
	var out []float64
	for _, s := range sales {
		if v, err := strconv.ParseFloat(s.amount, 64); err == nil {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// plainly works out ev's number for sales in the plainest way there is.
func plainly(ev *insightsv1.EventQuery, sales []sale) float64 {
	people, texts := map[string]bool{}, map[string]bool{}
	for _, s := range sales {
		people[s.person] = true
		if s.amount != "" {
			texts[s.amount] = true
		}
	}
	average := func(values []float64) float64 {
		var sum float64
		for _, v := range values {
			sum += v
		}
		return sum / float64(max(len(values), 1))
	}
	v := numbersIn(sales)
	switch agg := ev.GetAggregation(); {
	case agg == aggTotal:
		return float64(len(sales))
	case agg == aggUnique:
		return float64(len(people))
	case agg == aggPerUser:
		return float64(len(sales)) / float64(max(len(people), 1))
	case agg == aggDistinct:
		return float64(len(texts))
	case len(v) == 0:
		return 0
	case agg == aggSum:
		return average(v) * float64(len(v))
	case agg == aggAvg:
		return average(v)
	case agg == aggMin:
		return v[0]
	case agg == aggMax:
		return v[len(v)-1]
	case agg == aggPercentile:
		at := ev.GetPercentile() / 100 * float64(len(v)-1)
		low := int(at)
		return v[low] + (at-float64(low))*(v[min(low+1, len(v)-1)]-v[low])
	case agg == aggTrimmed:
		return average(v[len(v)/20 : len(v)-len(v)/20])
	case agg == aggMode:
		times := map[float64]int{}
		for _, x := range v {
			times[x]++
		}
		return slices.MinFunc(v, func(a, b float64) int { return cmp.Or(cmp.Compare(times[b], times[a]), cmp.Compare(a, b)) })
	case agg == aggStddev && len(v) > 1:
		var squares float64
		for _, x := range v {
			squares += (x - average(v)) * (x - average(v))
		}
		return math.Sqrt(squares / float64(len(v)-1))
	}
	return 0
}

// saleChart is a chart of sales by day, by none, one or two of their properties.
type saleChart struct {
	events []*insightsv1.EventQuery
	by     []string // of country and plan
	limit  int
	zone   string
	bots   bool
	only   string // the one country the chart is of
}

// plainSeries works a chart out sale by sale, and writes each series with its points and its total. The series are
// in the order a chart lists them.
func (c saleChart) plainSeries(sales []sale, from, to time.Time) []string {
	zone, err := time.LoadLocation(cmp.Or(c.zone, "UTC"))
	if err != nil {
		panic(err)
	}
	pick := func(sales []sale, keep func(sale) bool) []sale {
		return slices.DeleteFunc(slices.Clone(sales), func(s sale) bool { return !keep(s) })
	}
	sales = pick(sales, func(s sale) bool {
		return !s.at.Before(from) && s.at.Before(to) && (c.bots || !s.bot) && (c.only == "" || c.only == s.country)
	})
	value := func(s sale) string {
		values := make([]string, len(c.by))
		for i, by := range c.by {
			values[i] = map[string]string{"country": s.country, "plan": s.plan}[by]
		}
		return strings.Join(values, "/")
	}
	others := strings.Join(slices.Repeat([]string{"$others"}, len(c.by)), "/")
	day := func(s sale) time.Time {
		at := s.at.In(zone)
		return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, zone)
	}
	// counted are the sales that make up ev's number. Who counts people leaves out those without a cookie.
	counted := func(ev *insightsv1.EventQuery) []sale {
		people := ev.GetAggregation() == aggUnique || ev.GetAggregation() == aggPerUser
		return pick(sales, func(s sale) bool { return s.counts(ev) && (!people || !strings.HasPrefix(s.person, "cookieless-")) })
	}
	apart := func(ev *insightsv1.EventQuery) bool { return ev.GetEvent().GetKind() == "" && !ev.GetCombineKinds() }
	anyKind := slices.ContainsFunc(c.events, apart)
	// under is the kind of ev's series that s counts in: ev's own, which is none for every kind together, or that of s.
	under := func(ev *insightsv1.EventQuery, s sale) string {
		if apart(ev) {
			return s.kind
		}
		return ev.GetEvent().GetKind()
	}
	drawn := func(s sale) bool {
		return slices.ContainsFunc(c.events, func(ev *insightsv1.EventQuery) bool { return s.counts(ev) })
	}

	// kept ranks the values of ranked, sales of ev, by how much they hold: how many amounts an average or a statistic is
	// of, or what a count or a sum comes to over the days.
	kept := func(ev *insightsv1.EventQuery, ranked []sale) []string {
		holds := map[string]float64{}
		for _, v := range ranked {
			holds[value(v)] = 0
		}
		type cell struct {
			value, kind string
			day         time.Time
		}
		cells := map[cell][]sale{}
		for _, s := range ranked {
			c := cell{value(s), under(ev, s), day(s)}
			cells[c] = append(cells[c], s)
		}
		for c, in := range cells {
			switch agg := ev.GetAggregation(); {
			case agg == aggDistinct:
				holds[c.value] += float64(len(pick(in, func(s sale) bool { return s.amount != "" })))
			case slices.Contains([]insightsv1.AggregationType{aggTotal, aggUnique, aggPerUser, aggSum}, agg):
				holds[c.value] += plainly(ev, in)
			default:
				holds[c.value] += float64(len(numbersIn(in)))
			}
		}
		if len(c.events) > 1 && ev.GetAggregation() != aggSum {
			maps.DeleteFunc(holds, func(_ string, n float64) bool { return n == 0 })
		}
		order := slices.SortedFunc(maps.Keys(holds), func(a, b string) int {
			return cmp.Or(cmp.Compare(math.Round(holds[b]*1e6), math.Round(holds[a]*1e6)), cmp.Compare(a, b))
		})
		return order[:min(c.limit, len(order))]
	}

	kinds := map[string]bool{}
	for _, ev := range c.events {
		if !apart(ev) {
			kinds[ev.GetEvent().GetKind()] = true
			continue
		}
		for _, s := range counted(ev) {
			kinds[s.kind] = true
		}
	}
	var out []string
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		for i, ev := range c.events {
			if !apart(ev) && ev.GetEvent().GetKind() != kind {
				continue
			}
			mine := pick(counted(ev), func(s sale) bool { return under(ev, s) == kind })
			var list []string
			switch {
			case len(c.by) == 0:
			case len(c.events) == 1:
				list = kept(ev, mine)
			default:
				list = kept(c.events[0], counted(c.events[0]))
			}
			bucket := func(s sale) string {
				if len(c.by) > 0 && !slices.Contains(list, value(s)) {
					return others
				}
				return value(s)
			}
			// A chart of kinds alone has a point for every event wherever one of them has a sale.
			shown := mine
			if !anyKind {
				shown = pick(sales, drawn)
			}
			if !slices.Contains(list, others) {
				list = append(list, others)
			}
			for _, b := range list {
				in := func(s sale) bool { return bucket(s) == b }
				var points []string
				days := map[time.Time]bool{}
				for _, s := range pick(shown, in) {
					days[day(s)] = true
				}
				for _, d := range slices.SortedFunc(maps.Keys(days), time.Time.Compare) {
					points = append(points, fmt.Sprintf("%s=%.9g", d.UTC().Format("01-02T15:04"),
						plainly(ev, pick(mine, func(s sale) bool { return in(s) && day(s).Equal(d) }))))
				}
				if len(points) == 0 {
					continue
				}
				total := "none"
				if ev.GetAggregation() >= aggPercentile {
					total = fmt.Sprintf("%.9g", plainly(ev, pick(mine, in)))
				}
				out = append(out, fmt.Sprintf("%s#%d %s: %s, total %s", kind, i, b, strings.Join(points, " "), total))
			}
		}
	}
	return out
}

// A chart of numbers that don't add up matches the same chart worked out sale by sale: which values it names and in
// which order, every point, "$others" from the sales behind it, and the totals.
func TestIntegrationStatisticsMatchAPlainCalculation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_statistics_charts"
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 4)

	// Few enough values for ties and gaps, and enough sales for the average without extremes to leave some out.
	random := rand.New(rand.NewPCG(3, 11))
	countries := strings.Split("IN IN IN IN IN US US US US DE DE DE FR FR BR JP JP JP JP JP JP JP $others -", " ")
	kinds := strings.Split("purchase purchase purchase refund visit", " ")
	prices := strings.Split("4.99 9.99 9.99 9.99 19.5 19.5 49 120 0 free - -", " ")
	pick := func(of []string) string { return strings.TrimPrefix(of[random.IntN(len(of))], "-") }
	sales := make([]sale, 1500)
	events := make([]testutil.Event, len(sales))
	for i := range sales {
		s := sale{
			at:   from.Add(-12*time.Hour + time.Duration(random.IntN(5*24*60))*time.Minute),
			kind: pick(kinds), country: pick(countries), plan: pick([]string{"free", "pro", "pro"}),
			person: fmt.Sprintf("u%d", random.IntN(40)), amount: pick(prices), bot: random.IntN(12) == 0,
		}
		switch {
		case s.kind == "visit" && random.IntN(2) == 0: // the most visits, and never anything else
			s.country = "SE"
		case s.country == "JP": // the most sales, and hardly an amount
			s.amount = pick([]string{"", "", "", "", "", "", "", "", "", "9.99"})
		case s.kind == "refund" && s.amount != "" && s.amount != "free":
			s.amount = "-" + s.amount
		case random.IntN(3) == 0:
			s.amount = strconv.FormatFloat(random.NormFloat64()*30+60, 'f', 2, 64)
		}
		if random.IntN(6) == 0 {
			s.person = fmt.Sprintf("cookieless-%d", random.IntN(5))
		}
		sales[i] = s
		custom, auto := map[string]string{"country": s.country, "plan": s.plan}, map[string]string{}
		if s.amount != "" {
			custom["amount"] = s.amount
		}
		if s.bot {
			auto["$bot"] = "true"
		}
		events[i] = testutil.Event{
			EventID: uuid.NewString(), ProjectID: projectID, DistinctID: s.person, Kind: s.kind, SessionID: uuid.NewString(),
			Custom: custom, Auto: auto, OccurTime: s.at,
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	onPlan := func(plan string, ev *insightsv1.EventQuery) *insightsv1.EventQuery {
		ev.GetEvent().SetFilters([]*commonv1.PropertyFilter{equals("plan", plan)})
		return ev
	}
	of := func(events ...*insightsv1.EventQuery) []*insightsv1.EventQuery { return events }
	country, both := []string{"country"}, []string{"country", "plan"}
	for name, c := range map[string]saleChart{
		"a median":                          {events: of(percentile("purchase", 50))},
		"a median in India":                 {events: of(percentile("purchase", 50)), zone: "Asia/Kolkata"},
		"a median, bots included":           {events: of(percentile("purchase", 50)), bots: true},
		"a median of one country":           {events: of(percentile("purchase", 50)), only: "DE"},
		"a median by country":               {events: of(percentile("purchase", 50)), by: country, limit: 3},
		"an average without extremes":       {events: of(amounts("purchase", aggTrimmed)), by: country, limit: 2},
		"the most common":                   {events: of(amounts("purchase", aggMode)), by: country, limit: 3},
		"different values":                  {events: of(amounts("purchase", aggDistinct)), by: country, limit: 3},
		"a deviation":                       {events: of(amounts("refund", aggStddev)), by: country, limit: 3},
		"a deviation by country and plan":   {events: of(amounts("purchase", aggStddev)), by: both, limit: 4},
		"every value named":                 {events: of(amounts("purchase", aggMode)), by: country, limit: 20},
		"of events of any kind":             {events: of(percentile("", 90))},
		"of events of any kind by country":  {events: of(percentile("", 90)), by: country, limit: 2},
		"of a plan's events of any kind":    {events: of(onPlan("pro", amounts("", aggTrimmed))), by: country, limit: 2},
		"several percentiles":               {events: of(percentile("purchase", 50), percentile("purchase", 90), percentile("purchase", 99), amounts("purchase", aggMode)), by: country, limit: 2},
		"different events":                  {events: of(onPlan("pro", percentile("purchase", 50)), onPlan("free", percentile("purchase", 50)), amounts("refund", aggDistinct)), by: country, limit: 3},
		"beside a count":                    {events: of(eventRow("purchase", aggTotal), percentile("purchase", 50)), by: country, limit: 2},
		"before every other kind of number": {events: of(percentile("purchase", 50), eventRow("purchase", aggTotal), eventRow("purchase", aggUnique), eventRow("purchase", aggPerUser), amounts("purchase", aggSum), amounts("purchase", aggAvg), amounts("purchase", aggMin), amounts("purchase", aggMax)), by: country, limit: 2},
		"after a number of people":          {events: of(eventRow("visit", aggUnique), amounts("purchase", aggStddev)), by: country, limit: 3},
		"after a sum below zero":            {events: of(amounts("refund", aggSum), amounts("refund", aggMode)), by: country, limit: 3},
		"after an average":                  {events: of(amounts("purchase", aggAvg), percentile("purchase", 10)), by: country, limit: 4},
		"after an event that never happens": {events: of(percentile("signup", 50), percentile("purchase", 50)), by: country, limit: 3},
		"beside events of any kind":         {events: of(percentile("", 50), amounts("purchase", aggStddev), eventRow("", aggUnique)), by: country, limit: 2},
		"after events of any kind":          {events: of(eventRow("", aggTotal), onPlan("pro", amounts("purchase", aggDistinct))), by: both, limit: 3},
		"of every kind together":            {events: of(together(percentile("", 90)))},
		"of every kind together by country": {events: of(together(percentile("", 90))), by: country, limit: 2},
		"of a plan's every kind together":   {events: of(together(onPlan("pro", amounts("", aggTrimmed)))), by: country, limit: 2},
		"beside every kind together":        {events: of(percentile("purchase", 50), together(eventRow("", aggUnique)), together(amounts("", aggDistinct))), by: country, limit: 2},
		"after every kind together":         {events: of(together(eventRow("", aggUnique)), amounts("purchase", aggStddev)), by: country, limit: 3},
		"every kind together and apart":     {events: of(together(eventRow("", aggUnique)), percentile("", 50), amounts("purchase", aggStddev), together(percentile("", 50))), by: country, limit: 3},
		"every kind apart and together":     {events: of(percentile("", 50), together(eventRow("", aggTotal))), by: both, limit: 3},
		"together with a kind":              {events: of(eventRow("", aggTotal), together(percentile("purchase", 50))), by: country, limit: 2},

		"an average":                                {events: of(amounts("purchase", aggAvg))},
		"an average by country":                     {events: of(amounts("purchase", aggAvg)), by: country, limit: 3},
		"an average by country and plan":            {events: of(amounts("purchase", aggAvg)), by: both, limit: 4},
		"an average, every value named":             {events: of(amounts("purchase", aggAvg)), by: country, limit: 20},
		"an average in India":                       {events: of(amounts("purchase", aggAvg)), by: country, limit: 2, zone: "Asia/Kolkata"},
		"a lowest by country":                       {events: of(amounts("purchase", aggMin)), by: country, limit: 3},
		"a lowest below zero":                       {events: of(amounts("refund", aggMin)), by: country, limit: 2},
		"a highest by country":                      {events: of(amounts("purchase", aggMax)), by: country, limit: 3},
		"an average of events of any kind":          {events: of(amounts("", aggAvg)), by: country, limit: 2},
		"an average beside a count":                 {events: of(eventRow("purchase", aggTotal), amounts("purchase", aggAvg)), by: country, limit: 2},
		"an average before a count":                 {events: of(amounts("purchase", aggAvg), eventRow("visit", aggTotal)), by: country, limit: 4},
		"a highest before a count of any kind":      {events: of(amounts("purchase", aggMax), eventRow("", aggTotal)), by: country, limit: 3},
		"an average of an event that never happens": {events: of(amounts("signup", aggAvg), amounts("purchase", aggAvg)), by: country, limit: 3},
		"an average of every kind together":         {events: of(together(amounts("", aggAvg))), by: country, limit: 2},
		"a highest beside every kind together":      {events: of(amounts("purchase", aggMax), together(eventRow("", aggUnique)), together(amounts("", aggMin))), by: country, limit: 2},

		"people":                            {events: of(eventRow("purchase", aggUnique))},
		"people by country":                 {events: of(eventRow("purchase", aggUnique)), by: country, limit: 3},
		"people by country and plan":        {events: of(eventRow("purchase", aggUnique)), by: both, limit: 4},
		"people of events of any kind":      {events: of(eventRow("", aggUnique)), by: country, limit: 2},
		"people beside a count":             {events: of(eventRow("purchase", aggTotal), eventRow("purchase", aggUnique)), by: country, limit: 2},
		"people before a count of any kind": {events: of(eventRow("visit", aggUnique), eventRow("", aggTotal)), by: country, limit: 3},
		"times a person by country":         {events: of(eventRow("purchase", aggPerUser)), by: country, limit: 3},
		"times a person of any event":       {events: of(eventRow("", aggPerUser)), by: country, limit: 2},
		"people of every kind":              {events: of(together(eventRow("", aggUnique))), by: country, limit: 2},
		"times a person of every kind":      {events: of(together(eventRow("", aggPerUser))), by: both, limit: 3},
		"people of every kind and of each":  {events: of(together(eventRow("", aggUnique)), eventRow("", aggUnique), eventRow("purchase", aggPerUser)), by: country, limit: 2},
		"every kind's people after a count": {events: of(eventRow("purchase", aggTotal), together(eventRow("", aggUnique))), by: country, limit: 2},
	} {
		t.Run(name, func(t *testing.T) {
			spec := insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: c.events, IncludeBots: proto.Bool(c.bots),
			}.Build()
			if len(c.by) > 0 {
				spec.SetBreakdowns(breakdownsBy(c.by...))
				spec.SetBreakdownLimit(int32(c.limit))
			}
			if c.only != "" {
				spec.SetFilterGroups(inFilter("country", []string{c.only}))
			}
			resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
				Spec:        spec,
				TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
				Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				Timezone:    proto.String(c.zone),
			}.Build(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range resp.GetTrends().GetSeries() {
				values := make([]string, len(c.by))
				for i, by := range c.by {
					values[i] = s.GetBreakdown()[by]
				}
				points := make([]string, len(s.GetPoints()))
				for i, p := range s.GetPoints() {
					points[i] = fmt.Sprintf("%s=%.9g", p.GetTime().AsTime().UTC().Format("01-02T15:04"), p.GetValue())
				}
				total := "none"
				if s.HasTotal() {
					total = fmt.Sprintf("%.9g", s.GetTotal())
				}
				got = append(got, fmt.Sprintf("%s#%d %s: %s, total %s", s.GetEventKind(), s.GetEventIndex(), strings.Join(values, "/"), strings.Join(points, " "), total))
			}
			want := c.plainSeries(sales, from, to)
			if len(want) == 0 {
				t.Fatal("the plain calculation has no series, so this compares nothing")
			}
			if !slices.Equal(got, want) {
				t.Errorf("series:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// The three averages and rates of sessions, by country: the countries with the most sessions are named, however high the
// others' rates are, and "$others" and the totals come from the sessions behind them.
func TestIntegrationSessionTotals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := t.Context()
	executor := insights.NewExecutor(ch.Conn)
	const projectID = "proj_session_totals"
	day := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)

	// Each session has a page view at its start and one at each further minute given.
	seed := []struct {
		country string
		day     int
		more    [][]int // one session each
	}{
		{"IN", 0, [][]int{{}, {}, {10}, {1, 3}}},
		{"IN", 1, [][]int{{}, {4}, {6}}},
		{"US", 0, [][]int{{}, {2}}},
		{"US", 1, [][]int{{}, {}, {}}},
		{"DE", 0, [][]int{{5}, {}}},
		{"DE", 1, [][]int{{7, 9}}},
		{"NL", 0, [][]int{{}}}, // a session a day that always leaves: 100% on both days
		{"NL", 1, [][]int{{}}},
		{"SE", 1, [][]int{{}}},
	}
	var events []testutil.Event
	for _, s := range seed {
		for _, more := range s.more {
			session := uuid.NewString()
			for _, minute := range append([]int{0}, more...) {
				events = append(events, testutil.Event{
					EventID: uuid.NewString(), ProjectID: projectID, DistinctID: session, Kind: "page_view", SessionID: session,
					Auto: map[string]string{"$country": s.country}, OccurTime: day.AddDate(0, 0, s.day).Add(time.Duration(minute) * time.Minute),
				})
			}
		}
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	run := func(typ insightsv1.InsightType, metric insightsv1.SessionMetric, limit int32) *insightsv1.QueryResponse {
		t.Helper()
		spec := insightsv1.InsightQuerySpec_builder{
			InsightType: typ.Enum(), Session: insightsv1.SessionQuery_builder{Metric: metric.Enum()}.Build(),
		}.Build()
		if limit > 0 {
			spec.SetBreakdowns(breakdownsBy("$country"))
			spec.SetBreakdownLimit(limit)
		}
		from := day.Truncate(24 * time.Hour)
		resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
			Spec: spec, TimeRange: statsTimeRange(from, from.AddDate(0, 0, 2)), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		}.Build(), time.Now())
		if err != nil {
			t.Fatalf("%v: %v", metric, err)
		}
		return resp
	}
	for _, c := range []struct {
		name    string
		metric  insightsv1.SessionMetric
		country []string // each series: its country, its points and its total
		all     string   // the one series of the chart without a breakdown
	}{
		{
			name: "bounce rate", metric: mBounce,
			country: []string{"IN 50 33.3333 42.8571", "US 50 100 80", "$others 66.6667 66.6667 66.6667"}, all: " 55.5556 66.6667 61.1111",
		},
		{
			name: "average duration, in seconds", metric: mDuration,
			country: []string{"IN 195 200 197.143", "US 60 0 24", "$others 100 180 140"}, all: " 133.333 126.667 130",
		},
		{
			name: "events per session", metric: mEvents,
			country: []string{"IN 1.75 1.66667 1.71429", "US 1.5 1 1.2", "$others 1.33333 1.66667 1.5"}, all: " 1.55556 1.44444 1.5",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			figures := func(resp *insightsv1.QueryResponse) []string {
				var out []string
				for _, s := range resp.GetTrends().GetSeries() {
					line := []string{s.GetBreakdown()["$country"]}
					for _, p := range s.GetPoints() {
						line = append(line, fmt.Sprintf("%.6g", p.GetValue()))
					}
					if s.HasTotal() {
						line = append(line, fmt.Sprintf("%.6g", s.GetTotal()))
					}
					out = append(out, strings.Join(line, " "))
				}
				return out
			}
			if got := figures(run(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, c.metric, 2)); !slices.Equal(got, c.country) {
				t.Errorf("by country: %q, want %q", got, c.country)
			}
			if got := figures(run(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, c.metric, 0)); !slices.Equal(got, []string{c.all}) {
				t.Errorf("of all sessions: %q, want %q", got, c.all)
			}
			if got := run(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, c.metric, 0).GetSegmentation().GetTotal(); !strings.HasSuffix(c.all, fmt.Sprintf(" %.6g", got)) {
				t.Errorf("as one number: %v, want the total of %q", got, c.all)
			}
		})
	}
	// A count's points add up, so it needs no total.
	for _, s := range run(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, mSessions, 2).GetTrends().GetSeries() {
		if s.HasTotal() {
			t.Errorf("sessions from %v have the total %v", s.GetBreakdown(), s.GetTotal())
		}
	}
}

// A chart of a time without events has no series, rather than one with a total and no points.
func TestIntegrationTotalsOfNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	executor := insights.NewExecutor(ch.Conn)
	for name, spec := range map[string]*insightsv1.InsightQuerySpec{
		"a median":              insightsv1.InsightQuerySpec_builder{Events: []*insightsv1.EventQuery{percentile("purchase", 50)}}.Build(),
		"a median of any event": insightsv1.InsightQuerySpec_builder{Events: []*insightsv1.EventQuery{percentile("", 50)}}.Build(),
		"a median of all":       insightsv1.InsightQuerySpec_builder{Events: []*insightsv1.EventQuery{together(percentile("", 50))}}.Build(),
		"two statistics":        insightsv1.InsightQuerySpec_builder{Events: []*insightsv1.EventQuery{percentile("purchase", 50), amounts("refund", aggDistinct)}}.Build(),
		"a bounce rate":         insightsv1.InsightQuerySpec_builder{Session: insightsv1.SessionQuery_builder{Metric: mBounce.Enum()}.Build()}.Build(),
	} {
		for _, by := range []string{"", "$country"} {
			t.Run(name+" by "+cmp.Or(by, "nothing"), func(t *testing.T) {
				spec := proto.CloneOf(spec)
				spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_TRENDS)
				if by != "" {
					spec.SetBreakdowns(breakdownsBy(by))
				}
				req := insightsv1.QueryRequest_builder{
					Spec: spec, TimeRange: statsTimeRange(statsDay, statsDay.AddDate(0, 0, 7)), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				}.Build()
				resp, err := insights.ExecuteQuery(t.Context(), executor, "proj_nothing", req, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if series := resp.GetTrends().GetSeries(); len(series) != 0 {
					t.Errorf("series: %v", series)
				}
				if spec.HasSession() {
					return
				}
				spec.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
				resp, err = insights.ExecuteQuery(t.Context(), executor, "proj_nothing", req, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if got := resp.GetSegmentation(); !got.HasTotal() || got.GetTotal() != 0 {
					t.Errorf("one number: %v, want 0", got)
				}
			})
		}
	}
}
