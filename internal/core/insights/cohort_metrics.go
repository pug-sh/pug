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
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/profiles"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// maxCohortValues is how many values an answer may have. They follow from the range and the
// breakdown values and not from the events, so a small project can ask for as many as a big one.
const maxCohortValues = 500_000

// cohortMetrics answers a COHORT_METRICS request: what the people who joined in its time_range have
// done until now. See docs/architecture/insights.md (Cohort Metrics).
func (e *Executor) cohortMetrics(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.CohortMetricsResult, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime().In(loc)
	if to.After(now) {
		to = now.In(loc)
	}
	buckets, values := cohortMetricsBuckets(req.GetGranularity(), from, to, now)
	properties := breakdownProps(req.GetSpec().GetBreakdowns())
	var result []cohortMetricsRow
	if len(buckets) > 0 {
		sql, args, err := cohortMetricsQuery(req, projectID, to, buckets[len(buckets)-1])
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "cohort metrics", false, err)
		}
		if err := e.ch.eachRow(ctx, "query cohort metrics", projectID, sql, args, func(rows driver.Rows) error {
			row := cohortMetricsRow{Breakdowns: make([]string, len(properties))}
			dest := []any{&row.CohortTime, &row.Time, &row.Currency, &row.Value, &row.People, &row.Skipped}
			for i := range row.Breakdowns {
				dest = append(dest, &row.Breakdowns[i])
			}
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			result = append(result, row)
			return nil
		}); err != nil {
			return nil, queryFailed(err)
		}
	}
	answer, err := groupCohortMetrics(ctx, result, properties, effectiveBreakdownLimit(req.GetSpec().GetBreakdownLimit()), buckets, values)
	if err != nil {
		return nil, queryFailed(err)
	}
	if req.GetSpec().GetCohortMetricsBasis() != insightsv1.CohortMetricsBasis_COHORT_METRICS_BASIS_TOTAL {
		perPerson(answer, req.GetSpec().GetEvents()[1].GetAggregation())
	}
	return answer, nil
}

// cohortMetricsBuckets returns the chart's buckets from the one of from on, of which every one but
// the last is over: they end with the one that now is in, or with one after the last value of who
// joined right before to. A row has at most as many values as it returns too, which reach 48
// hours, 90 days, 52 weeks or 24 months past the bucket they joined in.
func cohortMetricsBuckets(g insightsv1.Granularity, from, to, now time.Time) ([]time.Time, int) {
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
	return chartBuckets(g, from, end), values
}

// cohortMetricsRow is what the people who joined in one bucket did in another, in one currency.
type cohortMetricsRow struct {
	CohortTime, Time time.Time
	Currency         string // empty for an amount without a code, and for a count
	Value            float64
	People           int64 // who joined, in a row whose two buckets are the same
	Skipped          int64 // events without an amount
	Breakdowns       []string
}

// cohortMetricsQuery asks for cohortMetricsRows: who joined before to, and what they have done from
// then on and before until. It reads events once.
func cohortMetricsQuery(req *insightsv1.QueryRequest, projectID string, to, until time.Time) (string, []any, error) {
	spec := req.GetSpec()
	joins, err := buildEventConditionAliased(spec.GetEvents()[:1], projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("first event: %w", err)
	}
	filters, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "e")
	if err != nil {
		return "", nil, err
	}
	counts, err := buildEventConditionAliased(spec.GetEvents()[1:], projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("second event: %w", err)
	}
	joins, counts = chq.And(chq.Lt("e.occur_time", to), joins, filters), chq.And(chq.Lt("e.occur_time", until), counts)
	cohort, err := bucketExpr(req.GetGranularity(), "joined_time", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}
	bucket, err := bucketExpr(req.GetGranularity(), "entry.1", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}

	amount, currency := "1.", "''" // what an event counts for
	counted := "arrayFilter(c -> c.1 >= joined_time, groupArrayIf((occur_time, currency, amount), is_counted))"
	if second := spec.GetEvents()[1]; second.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_SUM {
		amount = "ifNull(toFloat64OrNull(" + chq.PropertyExprAliased(second.GetAggregationProperty(), "e") + "), nan)"
		currency = "extract(upper(" + chq.PropertyExprAliased("currency", "e") + "), '^[A-Z][A-Z][A-Z]$')"
	} else if second.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS {
		counted = "arraySlice(arraySort(c -> c.1, " + counted + "), 1, 1)" // a person's first
	}

	// Only the newest copy of an event may count, and none does if that one fails a filter. ClickHouse can leave
	// out events of other kinds before it merges copies, but it doesn't always find the kinds in the Or.
	kinds := []string{spec.GetEvents()[0].GetEvent().GetKind(), spec.GetEvents()[1].GetEvent().GetKind()}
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
			chq.Or(joins, counts),
		)
	people := chq.NewQuery().
		Select("minIf(occur_time, is_join) AS joined_time", counted+" AS counted").
		From("scanned").
		GroupBy("user_key").
		Having("countIf(is_join) > 0")
	// An entry is (time, currency, value, people, skipped): one for the person and one per event that counts.
	q := chq.NewQuery().
		Select(cohort+" AS cohort_time", bucket+" AS bucket_time", "entry.2 AS currency",
			"sum(entry.3) AS value", "toInt64(sum(entry.4)) AS person_count", "toInt64(sum(entry.5)) AS skipped_count").
		From("people ARRAY JOIN arrayConcat([(joined_time, '', 0., 1, 0)], arrayMap("+
			"c -> if(isFinite(c.3), (c.1, c.2, c.3, 0, 0), (c.1, '', 0., 0, 1)), counted)) AS entry").
		GroupBy("cohort_time", "bucket_time", "currency")
	for i, b := range spec.GetBreakdowns() {
		scanned.Select(fmt.Sprintf("%s AS property_%d", chq.PropertyExprAliased(b.GetProperty(), "e"), i))
		people.Select(fmt.Sprintf("argMinIf(property_%d, occur_time, is_join) AS breakdown_%d", i, i))
		q.Select(fmt.Sprintf("breakdown_%d", i)).GroupBy(fmt.Sprintf("breakdown_%d", i))
	}
	return profiles.WithIdentityUnion(q, projectID).With("scanned", scanned).With("people", people).
		WithPrewhereIfFinal().WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
}

// groupCohortMetrics makes an answer with totals out of rows, given what cohortMetricsBuckets returns.
// The limit breakdown combinations with the most people keep a series of their own, and "$others" has
// the rest.
func groupCohortMetrics(ctx context.Context, rows []cohortMetricsRow, properties []string, limit int, buckets []time.Time, values int) (*insightsv1.CohortMetricsResult, error) {
	// Unlike breakdownKey, this tells values with a NUL in them apart.
	key := func(row cohortMetricsRow) string { return fmt.Sprintf("%q", row.Breakdowns) }
	people, names := map[string]int64{}, map[string][]string{}
	for _, row := range rows {
		people[key(row)] += row.People
		names[key(row)] = row.Breakdowns
	}
	place := map[string]int{}
	for i, group := range slices.SortedFunc(maps.Keys(people), func(a, b string) int {
		return cmp.Or(cmp.Compare(people[b], people[a]), slices.Compare(names[a], names[b]))
	}) {
		place[group] = min(i, limit)
	}

	type cohort struct {
		people int64
		sums   []float64 // by bucket, from its own on
	}
	type group struct {
		breakdown map[string]string
		cohorts   []*cohort // by bucket
	}
	groups := make([]group, min(len(place), limit+1))
	codes := map[string]bool{}
	var skipped int64
	total := 0
	for _, row := range rows {
		i := place[key(row)]
		g := &groups[i]
		if g.cohorts == nil {
			g.breakdown, g.cohorts = map[string]string{}, make([]*cohort, len(buckets))
			for j, property := range properties {
				g.breakdown[property] = row.Breakdowns[j]
				if i == limit {
					g.breakdown[property] = "$others"
				}
			}
		}
		start := nearestBucket(buckets, row.CohortTime)
		c := g.cohorts[start]
		if c == nil {
			c = &cohort{sums: make([]float64, min(values, len(buckets)-1-start))}
			if total += len(c.sums); total > maxCohortValues {
				slog.WarnContext(ctx, "cohort metrics answer has too many values", slog.Int("limit", maxCohortValues))
				return nil, errTooMuchMemory
			}
			g.cohorts[start] = c
		}
		c.people += row.People
		if n := nearestBucket(buckets, row.Time) - start; n < len(c.sums) {
			c.sums[n] += row.Value
			skipped += row.Skipped
			if row.Currency != "" {
				codes[row.Currency] = true
			}
		}
	}

	var everybody cohortMetricsSum
	series := make([]*insightsv1.CohortMetricsSeries, len(groups))
	for i, g := range groups {
		var overall cohortMetricsSum
		var cohorts []*insightsv1.CohortMetricsRow
		for start, c := range g.cohorts {
			if c == nil {
				continue
			}
			for n := 1; n < len(c.sums); n++ {
				c.sums[n] += c.sums[n-1]
			}
			overall.add(c.people, c.sums)
			everybody.add(c.people, c.sums)
			cohorts = append(cohorts, insightsv1.CohortMetricsRow_builder{
				StartTime: timestamppb.New(buckets[start]), PersonCount: proto.Int64(c.people), Values: c.sums,
			}.Build())
		}
		series[i] = insightsv1.CohortMetricsSeries_builder{Breakdown: g.breakdown, Overall: overall.row(), Cohorts: cohorts}.Build()
	}
	return insightsv1.CohortMetricsResult_builder{
		Overall: everybody.row(), Series: series, CurrencyCodes: slices.Sorted(maps.Keys(codes)), SkippedEventCount: proto.Int64(skipped),
	}.Build(), nil
}

// cohortMetricsSum adds up cohorts: sums[n] is what the people whose n-th bucket is over had done by
// its end, and mature[n] is how many they are.
type cohortMetricsSum struct {
	people int64
	sums   []float64
	mature []int64
}

func (s *cohortMetricsSum) add(people int64, sums []float64) {
	s.people += people
	for n, sum := range sums {
		if n == len(s.sums) {
			s.sums, s.mature = append(s.sums, 0), append(s.mature, 0)
		}
		s.sums[n] += sum
		s.mature[n] += people
	}
}

func (s *cohortMetricsSum) row() *insightsv1.CohortMetricsRow {
	return insightsv1.CohortMetricsRow_builder{PersonCount: proto.Int64(s.people), Values: s.sums, MaturePersonCounts: s.mature}.Build()
}

// perPerson divides the totals in an answer by the people they are of. For UNIQUE_USERS that makes
// percentages.
func perPerson(answer *insightsv1.CohortMetricsResult, aggregation insightsv1.AggregationType) {
	unit := 1.
	if aggregation == insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS {
		unit = 100
	}
	overall := []*insightsv1.CohortMetricsRow{answer.GetOverall()}
	for _, series := range answer.GetSeries() {
		overall = append(overall, series.GetOverall())
		for _, row := range series.GetCohorts() {
			for n, total := range row.GetValues() {
				row.GetValues()[n] = unit * total / float64(row.GetPersonCount())
			}
		}
	}
	for _, row := range overall {
		for n, total := range row.GetValues() {
			row.GetValues()[n] = unit * total / float64(row.GetMaturePersonCounts()[n])
		}
	}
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
