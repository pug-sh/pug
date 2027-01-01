package insights

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// maxCohortValues is how many values an answer may have. They follow from the range and the
// breakdown values and not from the events, so a small project can ask for as many as a big one.
const maxCohortValues = 500_000

// retentionInValues reports whether the answer to spec is in values, which go on past time_range, and not in points.
func retentionInValues(spec *insightsv1.InsightQuerySpec) bool {
	return !retentionCameBack(spec) || retentionInDays(spec)
}

func retentionCameBack(spec *insightsv1.InsightQuerySpec) bool {
	m := spec.GetRetentionMeasure()
	return m == insightsv1.RetentionMeasure_RETENTION_MEASURE_UNSPECIFIED || m == insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK
}

func retentionOnOrAfter(spec *insightsv1.InsightQuerySpec) bool {
	return spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER
}

func retentionFirstEver(spec *insightsv1.InsightQuerySpec) bool {
	return spec.GetRetentionJoin() == insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER
}

// retentionTotals answers a RETENTION request in values: what the people who joined in its
// time_range have done until now. See docs/architecture/insights.md (Running totals).
func (e *Executor) retentionTotals(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.RetentionResult, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime().In(loc)
	if to.After(now) {
		to = now.In(loc)
	}
	buckets, over, until := retentionTotalsBuckets(req.GetGranularity(), from, to, now)
	if retentionInDays(req.GetSpec()) {
		buckets, over, until = retentionDayBuckets(req.GetSpec(), req.GetGranularity(), from, to, now)
	}
	if retentionOnOrAfter(req.GetSpec()) { // a bucket that isn't over is later than those that are
		until = now
	}
	var rows []retentionTotalsRow
	if len(buckets) > 0 {
		if rows, err = e.retentionTotalsRows(ctx, projectID, req, to, until); err != nil {
			return nil, err
		}
	}
	answer, err := groupRetentionTotals(ctx, req.GetSpec(), rows, buckets, over)
	if err != nil {
		return nil, queryFailed(err)
	}
	return answer, nil
}

// retentionFirstEverPoints answers a RETENTION request in points, about those who joined for the first time ever.
// BuildRetentionQuery names its cohorts twice, so ClickHouse would read the whole history twice.
func (e *Executor) retentionFirstEverPoints(ctx context.Context, projectID string, req *insightsv1.QueryRequest) (*insightsv1.RetentionResult, error) {
	spec, to := req.GetSpec(), req.GetTimeRange().GetTo().AsTime()
	rows, err := e.retentionTotalsRows(ctx, projectID, req, to, to)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b retentionTotalsRow) int {
		return cmp.Or(slices.Compare(a.Breakdowns, b.Breakdowns), a.CohortTime.Compare(b.CohortTime), a.Time.Compare(b.Time))
	})
	type cohort struct {
		start time.Time
		group string
	}
	sizes := map[cohort]float64{}
	for _, row := range rows {
		sizes[cohort{row.CohortTime, row.group()}] += float64(row.People)
	}
	points := make([]RetentionRow, len(rows))
	for i, row := range rows {
		size := sizes[cohort{row.CohortTime, row.group()}]
		points[i] = RetentionRow{CohortTime: row.CohortTime, Time: row.Time, Value: 100 * row.Value / size, CohortSize: size, Breakdowns: row.Breakdowns}
	}
	series, err := GroupRetentionSeries(ctx, points, breakdownProps(spec.GetBreakdowns()), effectiveBreakdownLimit(spec.GetBreakdownLimit()))
	if err != nil {
		return nil, queryFailed(err)
	}
	return insightsv1.RetentionResult_builder{Series: series}.Build(), nil
}

// retentionTotalsRows runs retentionTotalsQuery, and beside it retentionSpendQuery when spec asks for what was spent.
func (e *Executor) retentionTotalsRows(ctx context.Context, projectID string, req *insightsv1.QueryRequest, to, until time.Time) ([]retentionTotalsRow, error) {
	spec := req.GetSpec()
	sql, args, err := retentionTotalsQuery(req, projectID, to, until)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "retention", false, err)
	}
	scan := func(rows driver.Rows, row *retentionTotalsRow, dest ...any) error {
		row.Breakdowns = make([]string, len(spec.GetBreakdowns()))
		for i := range row.Breakdowns {
			dest = append(dest, &row.Breakdowns[i])
		}
		return rows.Scan(dest...)
	}
	var people, spent []retentionTotalsRow
	queries := []func(context.Context) error{func(ctx context.Context) error {
		return e.ch.eachRow(ctx, "query retention totals", projectID, sql, args, func(rows driver.Rows) error {
			var row retentionTotalsRow
			position := any(&row.Time)
			if retentionInDays(spec) {
				position = &row.Day
			}
			err := scan(rows, &row, &row.CohortTime, position, &row.Currency, &row.Value, &row.People, &row.Skipped, &row.Converted)
			people = append(people, row)
			return err
		})
	}}
	if spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND {
		sql, args, err := retentionSpendQuery(req, projectID, to)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "retention", false, err)
		}
		queries = append(queries, func(ctx context.Context) error {
			return e.ch.eachRow(ctx, "query retention spend", projectID, sql, args, func(rows driver.Rows) error {
				var row retentionTotalsRow
				err := scan(rows, &row, &row.CohortTime, &row.SpendCurrency, &row.Spend, &row.SkippedSpend)
				row.Time = row.CohortTime
				spent = append(spent, row)
				return err
			})
		})
	}
	eg, egCtx := e.group(ctx)
	for _, query := range queries {
		eg.Go(func() error { return query(egCtx) })
	}
	if err := eg.Wait(); err != nil {
		return nil, queryFailed(err)
	}
	return append(people, spent...), nil
}

// retentionTotalsBuckets returns the chart's buckets from the one of from on, how many values are over for who
// joined in each, and until when an event counts for any of them. Every bucket but the last is over: they end
// with the one that now is in, or with one after the last value of who joined right before to. Values reach
// 48 hours, 90 days, 52 weeks or 24 months past the bucket people joined in.
func retentionTotalsBuckets(g insightsv1.Granularity, from, to, now time.Time) (buckets []time.Time, over []int, until time.Time) {
	values, end := 91, to.AddDate(0, 0, 91)
	switch g {
	case insightsv1.Granularity_GRANULARITY_HOUR:
		values, end = 49, to.Add(49*time.Hour)
	case insightsv1.Granularity_GRANULARITY_WEEK:
		values, end = 53, to.AddDate(0, 0, 53*7)
	case insightsv1.Granularity_GRANULARITY_MONTH:
		values, end = 25, to.AddDate(0, 25, 0)
	case insightsv1.Granularity_GRANULARITY_DAY, insightsv1.Granularity_GRANULARITY_MINUTE:
	}
	if !end.Before(now) {
		end = now.Add(time.Nanosecond)
	}
	buckets = chartBuckets(g, from, end)
	for i := range buckets {
		over, until = append(over, min(values, len(buckets)-1-i)), buckets[i]
	}
	return buckets, over, until
}

// retentionTotalsRow is what the people who joined in one bucket did in another, in one currency, or
// what was spent on the people of one bucket.
type retentionTotalsRow struct {
	CohortTime, Time time.Time
	Day              int64  // instead of Time, when retentionInDays: the day, or the index of the range of days
	Currency         string // empty for an amount without a code, and for a count
	Value            float64
	People           int64 // who joined, in a row whose two buckets are the same
	Skipped          int64 // events without an amount
	Converted        int64 // people who did it for the first time, and with an amount if one is asked for
	Breakdowns       []string

	SpendCurrency string
	Spend         float64
	SkippedSpend  int64
}

// retentionTotalsQuery asks for retentionTotalsRows: who joined before to, and what they have done from
// then on and before until. It reads events once.
func retentionTotalsQuery(req *insightsv1.QueryRequest, projectID string, to, until time.Time) (string, []any, error) {
	spec := req.GetSpec()
	first, err := buildEventConditionAliased(spec.GetEvents()[:1], projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("first event: %w", err)
	}
	filtered := chq.Span{From: req.GetTimeRange().GetFrom().AsTime(), To: until}
	if retentionInValues(spec) {
		filtered.To = to // only who joined has to pass
	}
	filters, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "e", filtered)
	if err != nil {
		return "", nil, err
	}
	second := spec.GetEvents()[len(spec.GetEvents())-1] // the first again when it is alone
	counts, err := buildEventConditionAliased([]*insightsv1.EventQuery{second}, projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("second event: %w", err)
	}
	inRange := chq.And(chq.Lt("e.occur_time", to), first)
	joins := chq.And(inRange, filters)
	counts = chq.And(chq.Lt("e.occur_time", until), counts, chq.When(!retentionInValues(spec), filters))
	cohort, err := bucketExpr(req.GetGranularity(), "joined_time", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}
	bucket, err := bucketExpr(req.GetGranularity(), "c.1", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}

	amount, currency := "1.", "''" // what an event counts for
	counted := "arrayFilter(c -> c.1 >= joined_time, groupArrayIf((occur_time, currency, amount), is_counted))"
	joinedAt, placed := cohort, "arrayMap(c -> ("+bucket+", c.2, c.3), counted)"
	if retentionInDays(spec) {
		joinedAt, placed = "toInt64(0)", retentionDaysExpr(spec, "counted", req.GetTimezone())
	}
	byRange := len(spec.GetRetentionDayRanges()) > 0
	unique := second.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS
	switch {
	case retentionOnOrAfter(spec):
		counted = "arraySlice(arraySort(c -> c.1, " + counted + "), -1, 1)" // a person's last
	case retentionCameBack(spec) || unique && byRange:
		placed = "arrayDistinct(" + placed + ")" // a person counts once wherever they did it
	case unique:
		counted = "arraySlice(arraySort(c -> c.1, " + counted + "), 1, 1)" // a person's first
	case second.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_SUM:
		amount, currency = amountExprs(second.GetAggregationProperty())
	}

	// Only the newest copy of an event may count, and none does if that one fails a filter. ClickHouse can leave
	// out events of other kinds before it merges copies, but it doesn't always find the kinds in the Or.
	kinds := []string{spec.GetEvents()[0].GetEvent().GetKind(), second.GetEvent().GetKind()}
	scanned := chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "e.occur_time AS occur_time", currency+" AS currency", amount+" AS amount").
		SelectExpr(joins.SQL()+" AS is_join", joins.Args()...).
		SelectExpr(counts.SQL()+" AS is_counted", counts.Args()...).
		From(profiles.IdentityJoinedNewestEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.When(!slices.Contains(kinds, ""), chq.In("e.kind", kinds)),
			chq.Gte("e.occur_time", req.GetTimeRange().GetFrom().AsTime()),
			cookielessExclusionCond(excludeCookielessForPersons(spec), "e"),
			botExclusionCond(excludeBots(spec), "e"),
			chq.Or(joins, counts, chq.When(retentionFirstEver(spec), inRange)),
		)
	people := chq.NewQuery().
		Select("minIf(occur_time, is_join) AS joined_time", counted+" AS counted").
		From("scanned").
		GroupBy("user_key").
		Having("countIf(is_join) > 0")
	// An entry is (position, currency, value, people, skipped, converted): one for the person and one per event that
	// counts. Its position is a bucket, or a retentionTotalsRow's Day.
	entries := "[(" + joinedAt + ", '', 0., 1, 0, 0)], arrayMap(c -> if(isFinite(c.3), (c.1, c.2, c.3, 0, 0, 0), (c.1, '', 0., 0, 1, 0)), " + placed + ")"
	if spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON {
		converted := "arraySort(arrayDistinct(arrayMap(c -> c.1, arrayFilter(c -> isFinite(c.3), " + placed + "))))"
		if !byRange {
			converted = "arraySlice(" + converted + ", 1, 1)"
		}
		entries += ", arrayMap(p -> (p, '', 0., 0, 0, 1), " + converted + ")"
	}
	q := chq.NewQuery().
		Select(cohort+" AS cohort_time", "entry.1 AS position", "entry.2 AS currency", "sum(entry.3) AS value",
			"toInt64(sum(entry.4)) AS person_count", "toInt64(sum(entry.5)) AS skipped_count", "toInt64(sum(entry.6)) AS converted_count").
		From("people ARRAY JOIN arrayConcat("+entries+") AS entry").
		GroupBy("cohort_time", "position", "currency")
	for i, b := range spec.GetBreakdowns() {
		scanned.Select(fmt.Sprintf("%s AS property_%d", chq.PropertyExprAliased(b.GetProperty(), "e"), i))
		people.Select(fmt.Sprintf("argMinIf(property_%d, occur_time, is_join) AS breakdown_%d", i, i))
		q.Select(fmt.Sprintf("breakdown_%d", i)).GroupBy(fmt.Sprintf("breakdown_%d", i))
	}
	profiles.WithIdentityUnion(q, projectID).With("scanned", scanned)
	if retentionFirstEver(spec) {
		scanned.SelectExpr(inRange.SQL()+" AS is_first", inRange.Args()...)
		people.Where(chq.RawCond("user_key NOT IN (SELECT user_key FROM regulars)")).
			Having("minIf(occur_time, is_join) = minIf(occur_time, is_first)")
		q.With("regulars", regularsQuery(req, projectID, first))
	}
	return q.With("people", people).
		WithPrewhereIfFinal().WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
}

// retentionOrigin is a cohort as ClickHouse has it, before "$others" puts several together.
type retentionOrigin struct {
	start int // its bucket
	group string
}

func (r retentionTotalsRow) origin(buckets []time.Time) retentionOrigin {
	return retentionOrigin{nearestBucket(buckets, r.CohortTime), r.group()}
}

// group names r's breakdown values. Unlike breakdownKey, it tells values with a NUL in them apart.
func (r retentionTotalsRow) group() string { return fmt.Sprintf("%q", r.Breakdowns) }

// groupRetentionTotals makes spec's answer out of rows, given what retentionTotalsBuckets returns.
func groupRetentionTotals(ctx context.Context, spec *insightsv1.InsightQuerySpec, rows []retentionTotalsRow, buckets []time.Time, over []int) (*insightsv1.RetentionResult, error) {
	// What people brought in says nothing without what was spent on them, not in "$others" either.
	bySpend := spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND
	counts := func(retentionOrigin) bool { return true }
	var skippedSpend int64
	if bySpend {
		spend := map[retentionOrigin]float64{}
		for _, row := range rows {
			spend[row.origin(buckets)] += row.Spend
			skippedSpend += row.SkippedSpend
		}
		// Spend that was taken back in full can add up to a rounding error instead of 0.
		counts = func(o retentionOrigin) bool { return spend[o] > 1e-4 }
		rows = slices.DeleteFunc(rows, func(row retentionTotalsRow) bool { return row.People == 0 && !counts(row.origin(buckets)) })
	}

	limit := effectiveBreakdownLimit(spec.GetBreakdownLimit())
	place := placeRetentionGroups(rows, limit)
	groups := make([]retentionGroup, min(len(place), limit+1))
	codes, spendCodes := map[string]bool{}, map[string]bool{}
	var skipped int64
	total := 0
	for _, row := range rows {
		o := row.origin(buckets)
		g := &groups[place[o.group]]
		if g.cohorts == nil {
			g.breakdowns, g.cohorts = row.Breakdowns, make([]*retentionTotal, len(buckets))
			if place[o.group] == limit {
				g.breakdowns = slices.Repeat([]string{"$others"}, len(row.Breakdowns))
			}
		}
		c := g.cohorts[o.start]
		if c == nil {
			n := over[o.start]
			c = &retentionTotal{sums: make([]float64, n), converted: make([]int64, n)}
			if total += n; total > maxCohortValues {
				slog.WarnContext(ctx, "retention answer has too many values", slog.Int("limit", maxCohortValues))
				return nil, errTooMuchMemory
			}
			g.cohorts[o.start] = c
		}
		c.people += row.People
		if !counts(o) {
			continue
		}
		c.counted += row.People
		c.spend += row.Spend
		if row.SpendCurrency != "" {
			spendCodes[row.SpendCurrency] = true
		}
		n := int(row.Day)
		if !retentionInDays(spec) {
			n = nearestBucket(buckets, row.Time) - o.start
		}
		if retentionOnOrAfter(spec) {
			n = min(n, len(c.sums)-1)
		}
		if n >= 0 && n < len(c.sums) {
			c.sums[n] += row.Value
			c.converted[n] += row.Converted
			skipped += row.Skipped
			if row.Currency != "" {
				codes[row.Currency] = true
			}
		}
	}

	var everybody retentionSum
	series := make([]*insightsv1.RetentionSeries, len(groups))
	for i, g := range groups {
		series[i] = g.series(spec, buckets, &everybody)
	}
	answer := insightsv1.RetentionResult_builder{
		Overall: everybody.overall(spec), Series: series, CurrencyCodes: slices.Sorted(maps.Keys(codes)), SkippedEventCount: proto.Int64(skipped),
	}.Build()
	if bySpend {
		answer.SetSpendCurrencyCodes(slices.Sorted(maps.Keys(spendCodes)))
		answer.SetSkippedSpendEventCount(skippedSpend)
	}
	return answer, nil
}

// placeRetentionGroups gives each group in rows its place in the answer. Those with the most spend, and then the
// most people, come first, and all from limit on share that place, as "$others".
func placeRetentionGroups(rows []retentionTotalsRow, limit int) map[string]int {
	type size struct {
		spend      float64
		people     int64
		breakdowns []string
	}
	sizes := map[string]size{}
	for _, row := range rows {
		s := sizes[row.group()]
		sizes[row.group()] = size{s.spend + row.Spend, s.people + row.People, row.Breakdowns}
	}
	place := map[string]int{}
	for i, group := range slices.SortedFunc(maps.Keys(sizes), func(a, b string) int {
		x, y := sizes[a], sizes[b]
		return cmp.Or(cmp.Compare(y.spend, x.spend), cmp.Compare(y.people, x.people), slices.Compare(x.breakdowns, y.breakdowns))
	}) {
		place[group] = min(i, limit)
	}
	return place
}

// retentionGroup is the cohorts of one combination of breakdown values, or of "$others".
type retentionGroup struct {
	breakdowns []string
	cohorts    []*retentionTotal // by bucket
}

// series puts g the way spec's measure asks, and adds its cohorts to everybody.
func (g retentionGroup) series(spec *insightsv1.InsightQuerySpec, buckets []time.Time, everybody *retentionSum) *insightsv1.RetentionSeries {
	bySpend := spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND
	var all retentionSum
	var cohorts []*insightsv1.RetentionCohort
	for start, c := range g.cohorts {
		if c == nil {
			continue
		}
		if bySpend && c.spend == 0 {
			c.sums = nil
		}
		if retentionOnOrAfter(spec) {
			for n := len(c.sums) - 2; n >= 0; n-- {
				c.sums[n] += c.sums[n+1]
			}
		} else if !retentionCameBack(spec) && len(spec.GetRetentionDayRanges()) == 0 {
			for n := 1; n < len(c.sums); n++ {
				c.sums[n] += c.sums[n-1]
				c.converted[n] += c.converted[n-1]
			}
		}
		var alone retentionSum
		for _, s := range []*retentionSum{&alone, &all, everybody} {
			s.add(c)
		}
		cohort := insightsv1.RetentionCohort_builder{
			Cohort: proto.String(buckets[start].Format(time.RFC3339)), CohortSize: proto.Float64(float64(c.people)), Values: alone.values(spec),
		}.Build()
		if bySpend {
			cohort.SetSpend(c.spend)
		}
		if spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON {
			cohort.SetConvertedPersonCounts(c.converted)
		}
		cohorts = append(cohorts, cohort)
	}
	breakdown := map[string]string{}
	for i, property := range breakdownProps(spec.GetBreakdowns()) {
		breakdown[property] = g.breakdowns[i]
	}
	return insightsv1.RetentionSeries_builder{Breakdown: breakdown, Overall: all.overall(spec), Cohorts: cohorts}.Build()
}

// retentionTotal is what the people of a cohort have done by the end of the n-th bucket after their own, or
// whatever else the n-th value is about.
type retentionTotal struct {
	people, counted int64 // counted are those whose cohort has spend, or everybody when the measure goes without
	spend           float64
	sums            []float64
	converted       []int64 // how many have done anything
}

// retentionSum adds up cohorts whose n-th bucket is over: what they had done by its end, how many
// people they have, what was spent on them, and how many of them had done anything.
type retentionSum struct {
	people    int64
	spend     float64
	sums      []float64
	mature    []int64
	spends    []float64
	converted []int64
}

func (s *retentionSum) add(c *retentionTotal) {
	s.people += c.people
	s.spend += c.spend
	for n, sum := range c.sums {
		if n == len(s.sums) {
			s.sums, s.mature, s.spends, s.converted = append(s.sums, 0), append(s.mature, 0), append(s.spends, 0), append(s.converted, 0)
		}
		s.sums[n] += sum
		s.mature[n] += c.counted
		s.spends[n] += c.spend
		s.converted[n] += c.converted[n]
	}
}

// values are the sums the way spec's measure puts them, 0 where that is a share of nothing. A number of
// people per person is a percentage.
func (s *retentionSum) values(spec *insightsv1.InsightQuerySpec) []float64 {
	unit, by := 1., func(n int) float64 { return float64(s.mature[n]) }
	switch spec.GetRetentionMeasure() {
	case insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL:
		return s.sums
	case insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND:
		unit, by = 100, func(n int) float64 { return s.spends[n] }
	case insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON:
		by = func(n int) float64 { return float64(s.converted[n]) }
	case insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON:
		if spec.GetEvents()[1].GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS {
			unit = 100
		}
	case insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER,
		insightsv1.RetentionMeasure_RETENTION_MEASURE_UNSPECIFIED, insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK:
		unit = 100
	}
	values := make([]float64, len(s.sums))
	for n, sum := range s.sums {
		if d := by(n); d != 0 {
			values[n] = unit * sum / d
		}
	}
	return values
}

func (s *retentionSum) overall(spec *insightsv1.InsightQuerySpec) *insightsv1.RetentionOverall {
	row := insightsv1.RetentionOverall_builder{PersonCount: proto.Int64(s.people), Values: s.values(spec), MaturePersonCounts: s.mature}.Build()
	if spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND {
		row.SetSpend(s.spend)
		row.SetMatureSpends(s.spends)
	}
	if spec.GetRetentionMeasure() == insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON {
		row.SetConvertedPersonCounts(s.converted)
	}
	return row
}

// nearestBucket is the index of the bucket that starts nearest to t. ClickHouse's time zone data can
// miss a new rule that Go's has, and start a day an hour off.
func nearestBucket(buckets []time.Time, t time.Time) int {
	i := sort.Search(len(buckets), func(i int) bool { return buckets[i].After(t) })
	if i == len(buckets) || i > 0 && t.Sub(buckets[i-1]) < buckets[i].Sub(t) {
		i--
	}
	return i
}

// regularsQuery asks who did first, the request's first event, before its time_range.
func regularsQuery(req *insightsv1.QueryRequest, projectID string, first chq.Condition) *chq.Query {
	spec, events := req.GetSpec(), profiles.IdentityJoinedEvents()
	if len(spec.GetEvents()[0].GetEvent().GetFilters()) > 0 { // copies of an event have one kind, but not always the same properties
		events = profiles.IdentityJoinedNewestEvents()
	}
	return chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key").
		From(events).
		Where(
			chq.Eq("e.project_id", projectID),
			first,
			chq.Lt("e.occur_time", req.GetTimeRange().GetFrom().AsTime()),
			cookielessExclusionCond(excludeCookielessForPersons(spec), "e"),
			botExclusionCond(excludeBots(spec), "e"),
		)
}
