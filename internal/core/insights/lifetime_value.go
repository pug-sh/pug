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

// maxLifetimeValues is how many values an answer may have. They follow from the range and the
// breakdown values and not from the events, so a small project can ask for as many as a big one.
const maxLifetimeValues = 500_000

// lifetimeValue answers a LIFETIME_VALUE request: what the people who signed up in its time_range
// have paid until now, per person. See docs/architecture/insights.md (Lifetime Value).
func (e *Executor) lifetimeValue(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.LifetimeValueResult, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime().In(loc)
	if to.After(now) {
		to = now.In(loc)
	}
	buckets, values := lifetimeValueBuckets(req.GetGranularity(), from, to, now)
	properties := breakdownProps(req.GetSpec().GetBreakdowns())
	var result []lifetimeValueRow
	if len(buckets) > 0 {
		sql, args, err := lifetimeValueQuery(req, projectID, to, buckets[len(buckets)-1])
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "lifetime value", false, err)
		}
		if err := e.ch.eachRow(ctx, "query lifetime value", projectID, sql, args, func(rows driver.Rows) error {
			row := lifetimeValueRow{Breakdowns: make([]string, len(properties))}
			dest := []any{&row.CohortTime, &row.Time, &row.Currency, &row.Revenue, &row.People, &row.Skipped}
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
	answer, err := groupLifetimeValue(ctx, result, properties, effectiveBreakdownLimit(req.GetSpec().GetBreakdownLimit()), buckets, values)
	if err != nil {
		return nil, queryFailed(err)
	}
	return answer, nil
}

// lifetimeValueBuckets returns the chart's buckets from the one of from on, of which every one but
// the last is over: they end with the one that now is in, or with one after the last value of who
// signed up right before to. A row has at most as many values as it returns too, which reach 48
// hours, 90 days, 52 weeks or 24 months past the bucket of the sign-up.
func lifetimeValueBuckets(g insightsv1.Granularity, from, to, now time.Time) ([]time.Time, int) {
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

// lifetimeValueRow is what the people who signed up in one bucket paid in another, in one currency.
type lifetimeValueRow struct {
	CohortTime, Time time.Time
	Currency         string // empty for a payment without a code
	Revenue          float64
	People           int64 // who signed up, in a row whose two buckets are the same
	Skipped          int64 // payments without an amount
	Breakdowns       []string
}

// lifetimeValueQuery asks for lifetimeValueRows: who signed up before to, and what they have paid
// from then on and before until. It reads events once.
func lifetimeValueQuery(req *insightsv1.QueryRequest, projectID string, to, until time.Time) (string, []any, error) {
	spec := req.GetSpec()
	signUp, err := buildEventConditionAliased(spec.GetEvents()[:1], projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("sign-up: %w", err)
	}
	filters, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "e")
	if err != nil {
		return "", nil, err
	}
	payment, err := buildEventConditionAliased(spec.GetEvents()[1:], projectID, "e")
	if err != nil {
		return "", nil, fmt.Errorf("payment: %w", err)
	}
	signUp, payment = chq.And(chq.Lt("e.occur_time", to), signUp, filters), chq.And(chq.Lt("e.occur_time", until), payment)
	cohort, err := bucketExpr(req.GetGranularity(), "joined_time", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}
	bucket, err := bucketExpr(req.GetGranularity(), "entry.1", req.GetTimezone())
	if err != nil {
		return "", nil, err
	}

	scanned := chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "e.event_id AS event_id", "e.occur_time AS occur_time").
		SelectExpr(signUp.SQL()+" AS is_sign_up", signUp.Args()...).
		SelectExpr(payment.SQL()+" AS is_payment", payment.Args()...).
		Select("ifNull(toFloat64OrNull("+chq.PropertyExprAliased(spec.GetEvents()[1].GetAggregationProperty(), "e")+"), nan) AS amount",
			"extract(upper("+chq.PropertyExprAliased("currency", "e")+"), '^[A-Z][A-Z][A-Z]$') AS currency").
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.Gte("e.occur_time", req.GetTimeRange().GetFrom().AsTime()),
			cookielessExclusionCond(excludeCookielessForPersons(spec), "e"),
			botExclusionCond(excludeBots(spec), "e"),
			chq.Or(signUp, payment),
		)
	people := chq.NewQuery().
		Select("minIf(occur_time, is_sign_up) AS joined_time",
			// A payment that arrived twice counts once, also before ClickHouse has merged its copies.
			"groupUniqArrayIf((event_id, occur_time, amount, currency), is_payment) AS payments").
		From("scanned").
		GroupBy("user_key").
		Having("countIf(is_sign_up) > 0")
	// An entry is (time, currency, revenue, people, skipped): one for the person and one per payment.
	q := chq.NewQuery().
		Select(cohort+" AS cohort_time", bucket+" AS bucket_time", "entry.2 AS currency",
			"sum(entry.3) AS revenue", "toInt64(sum(entry.4)) AS person_count", "toInt64(sum(entry.5)) AS skipped_count").
		From("people ARRAY JOIN arrayConcat([(joined_time, '', 0., 1, 0)], arrayMap("+
			"p -> if(isFinite(p.3), (p.2, p.4, p.3, 0, 0), (p.2, '', 0., 0, 1)), "+
			"arrayFilter(p -> p.2 >= joined_time, payments))) AS entry").
		GroupBy("cohort_time", "bucket_time", "currency")
	for i, b := range spec.GetBreakdowns() {
		scanned.Select(fmt.Sprintf("%s AS property_%d", chq.PropertyExprAliased(b.GetProperty(), "e"), i))
		people.Select(fmt.Sprintf("argMinIf(property_%d, occur_time, is_sign_up) AS breakdown_%d", i, i))
		q.Select(fmt.Sprintf("breakdown_%d", i)).GroupBy(fmt.Sprintf("breakdown_%d", i))
	}
	return profiles.WithIdentityUnion(q, projectID).With("scanned", scanned).With("people", people).
		WithQueryCache(analyticsCacheTTL).WithSpillThreshold(insightsSpillThresholdBytes).Build()
}

// groupLifetimeValue makes the answer out of rows, given what lifetimeValueBuckets returns. The limit
// breakdown combinations with the most people keep a series of their own, and "$others" has the rest.
func groupLifetimeValue(ctx context.Context, rows []lifetimeValueRow, properties []string, limit int, buckets []time.Time, values int) (*insightsv1.LifetimeValueResult, error) {
	people := map[string]int64{}
	for _, row := range rows {
		people[breakdownKey(row.Breakdowns)] += row.People
	}
	place := map[string]int{}
	for i, key := range slices.SortedFunc(maps.Keys(people), func(a, b string) int {
		return cmp.Or(cmp.Compare(people[b], people[a]), cmp.Compare(a, b))
	}) {
		place[key] = min(i, limit)
	}

	type cohort struct {
		people int64
		paid   []float64 // by bucket, from its own on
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
		i := place[breakdownKey(row.Breakdowns)]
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
			c = &cohort{paid: make([]float64, min(values, len(buckets)-1-start))}
			if total += len(c.paid); total > maxLifetimeValues {
				slog.WarnContext(ctx, "lifetime value answer has too many values", slog.Int("limit", maxLifetimeValues))
				return nil, errTooMuchMemory
			}
			g.cohorts[start] = c
		}
		c.people += row.People
		if n := nearestBucket(buckets, row.Time) - start; n < len(c.paid) {
			c.paid[n] += row.Revenue
			skipped += row.Skipped
			if row.Currency != "" {
				codes[row.Currency] = true
			}
		}
	}

	var everybody lifetimeValueSum
	series := make([]*insightsv1.LifetimeValueSeries, len(groups))
	for i, g := range groups {
		var overall lifetimeValueSum
		var cohorts []*insightsv1.LifetimeValueRow
		for start, c := range g.cohorts {
			if c == nil {
				continue
			}
			perPerson := make([]float64, len(c.paid))
			for n := range c.paid {
				if n > 0 {
					c.paid[n] += c.paid[n-1]
				}
				perPerson[n] = c.paid[n] / float64(c.people)
			}
			overall.add(c.people, c.paid)
			everybody.add(c.people, c.paid)
			cohorts = append(cohorts, insightsv1.LifetimeValueRow_builder{
				StartTime: timestamppb.New(buckets[start]), PersonCount: proto.Int64(c.people), Values: perPerson,
			}.Build())
		}
		series[i] = insightsv1.LifetimeValueSeries_builder{Breakdown: g.breakdown, Overall: overall.row(), Cohorts: cohorts}.Build()
	}
	return insightsv1.LifetimeValueResult_builder{
		Overall: everybody.row(), Series: series, CurrencyCodes: slices.Sorted(maps.Keys(codes)), SkippedEventCount: proto.Int64(skipped),
	}.Build(), nil
}

// lifetimeValueSum adds up cohorts: paid[n] is what the people whose n-th bucket is over had paid by
// its end, and mature[n] is how many they are.
type lifetimeValueSum struct {
	people int64
	paid   []float64
	mature []int64
}

func (s *lifetimeValueSum) add(people int64, paid []float64) {
	s.people += people
	for n, p := range paid {
		if n == len(s.paid) {
			s.paid, s.mature = append(s.paid, 0), append(s.mature, 0)
		}
		s.paid[n] += p
		s.mature[n] += people
	}
}

func (s *lifetimeValueSum) row() *insightsv1.LifetimeValueRow {
	perPerson := make([]float64, len(s.paid))
	for n, p := range s.paid {
		perPerson[n] = p / float64(s.mature[n])
	}
	return insightsv1.LifetimeValueRow_builder{PersonCount: proto.Int64(s.people), Values: perPerson, MaturePersonCounts: s.mature}.Build()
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
