package insights

import (
	"context"
	"iter"
	"math"
	"slices"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// howOften answers a HOW_OFTEN request: how many times people did an event, or what a property of it adds up to
// for each of them. See docs/architecture/insights.md (How often).
func (e *Executor) howOften(ctx context.Context, projectID string, req *insightsv1.QueryRequest) (*insightsv1.HowOftenResult, error) {
	sql, args, err := howOftenQuery(req, projectID)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "how often", false, err)
	}
	var all peopleAt
	var mean, median float64
	var people []peopleAt
	err = e.ch.eachRow(ctx, "count how often", projectID, sql, args, func(rows driver.Rows) error {
		var at peopleAt
		var isTotal uint8
		var m, med float64
		if err := rows.Scan(&at.amount, &isTotal, &at.people, &m, &med); err != nil {
			return err
		}
		if isTotal == 1 {
			all, mean, median = at, m, med
		} else {
			people = append(people, at)
		}
		return nil
	})
	if err != nil {
		return nil, queryFailed(err)
	}

	result := insightsv1.HowOftenResult_builder{PersonCount: proto.Int64(all.people)}.Build()
	if all.people == 0 {
		return result, nil
	}
	result.SetMean(mean)
	result.SetMedian(median)
	if aggregationType(req) == insightsv1.AggregationType_AGGREGATION_TYPE_SUM {
		result.SetRanges(sumRanges(people))
		return result, nil
	}
	result.SetRanges(timesRanges(people))
	result.SetOncePercentage(100 * float64(result.GetRanges()[0].GetPersonCount()) / float64(all.people))
	return result, nil
}

// sumToFourDigits is a person's sum down to its first four digits: 12.346 is 12.34, and -12.346 is -12.35. That
// keeps the rows few and tells sumRanges, whose widths are coarser, all that it needs.
const sumToFourDigits = "if(total = 0, 0, floor(total / exp10(floor(log10(abs(total))) - 3) + 1e-6) * exp10(floor(log10(abs(total))) - 3))"

// howOftenQuery counts people by how many times they did req's event, or by its sum. Its rows are (amount,
// is_total, people, mean, median), from the lowest amount up. is_total marks the row of everybody, whose amount
// means nothing.
func howOftenQuery(req *insightsv1.QueryRequest, projectID string) (string, []any, error) {
	spec := req.GetSpec()
	event, err := buildEventConditionAliased(spec.GetEvents(), projectID, "e")
	if err != nil {
		return "", nil, err
	}
	filters, err := buildTopLevelFilterCondition(spec.GetFilterGroups(), spec.GetFilterGroupsOperator(), projectID, "e", requested(req))
	if err != nil {
		return "", nil, err
	}
	// With FINAL, since a copy of an event would move whoever did it once to twice.
	people := chq.NewQuery().
		From("events e FINAL").
		Where(
			chq.Eq("e.project_id", projectID),
			event,
			chq.Gte("e.occur_time", req.GetTimeRange().GetFrom().AsTime()),
			chq.Lt("e.occur_time", req.GetTimeRange().GetTo().AsTime()),
			filters,
			cookielessExclusionCond(excludeCookielessForPersons(spec), "e"),
			botExclusionCond(excludeBots(spec), "e"),
		).
		GroupBy("e.distinct_id")
	amount := "total"
	if aggregationType(req) == insightsv1.AggregationType_AGGREGATION_TYPE_SUM {
		number, _ := amountExprs(spec.GetEvents()[0].GetAggregationProperty())
		// 0.1 and 0.2 add up to a little more than 0.3, and numbers can add up to more than one can be.
		people.Select("round(sum(" + number + "), 9) AS total").
			Where(chq.RawCond("isFinite(" + number + ")")).
			Having("isFinite(total)")
		amount = sumToFourDigits
	} else {
		people.Select("toFloat64(count()) AS total")
	}
	return chq.NewQuery().
		With("people", people).
		Select(amount+" AS amount", "toUInt8(grouping(amount)) AS is_total", "toInt64(count()) AS person_count",
			"avg(total) AS mean", "quantileExactInclusive(0.5)(total) AS median").
		From("people").
		GroupBy("GROUPING SETS ((), (amount))").
		OrderBy("amount").
		WithStandardGrouping().
		WithPrewhereIfFinal().
		WithQueryCache(analyticsCacheTTL).
		WithSpillThreshold(insightsSpillThresholdBytes).
		Build()
}

// peopleAt is how many people have an amount: a number of times, or a sum.
type peopleAt struct {
	amount float64
	people int64
}

// timesFrom is where each range of times begins. It ends before the next one, and the last has no end.
var timesFrom = []float64{1, 2, 3, 4, 6, 11, 21, 51, 101, 201, 501, 1001, 2001, 5001, 10001}

// timesRanges puts people in the ranges of times, up to the last one that has any. Past 100 times, the first range that
// at most a twentieth of them get to, or one person, holds these few and has no end. So somebody with thousands doesn't
// add a row of empty ranges.
func timesRanges(people []peopleAt) []*insightsv1.HowOftenRange {
	counts := make([]int64, len(timesFrom))
	var left int64 // the people in the next range and past it
	for _, p := range people {
		i, found := slices.BinarySearch(timesFrom, p.amount)
		if !found {
			i-- // the one that p is past the start of
		}
		counts[i] += p.people
		left += p.people
	}
	few := max(left/20, 1)
	var ranges []*insightsv1.HowOftenRange
	for i, from := range timesFrom {
		if left == 0 {
			break
		}
		r := insightsv1.HowOftenRange_builder{From: proto.Float64(from), PersonCount: proto.Int64(left)}.Build()
		ranges = append(ranges, r)
		if i == len(timesFrom)-1 || from > 100 && left <= few {
			break
		}
		r.SetTo(timesFrom[i+1] - 1)
		r.SetPersonCount(counts[i])
		left -= counts[i]
	}
	return ranges
}

// maxSumRanges is how many ranges of sums there are at most.
const maxSumRanges = 10

// sumRanges puts people, who come from the lowest sum up, in ranges of one round width. It takes the width that
// has people in the most ranges, then the one that leaves the fewest empty, then the narrowest.
//
// A few sums far from the others would make every range too wide to show anything. So a twentieth of the people
// at either end doesn't count for the width, and may share a range without an end.
func sumRanges(people []peopleAt) []*insightsv1.HowOftenRange {
	var all int64
	for _, p := range people {
		all += p.people
	}
	few := all / 20
	if all >= maxSumRanges {
		few = max(few, 1)
	}
	// after returns the first sum past the few people that sums starts with.
	after := func(sums iter.Seq2[int, peopleAt]) float64 {
		left := few
		for _, p := range sums {
			if left -= p.people; left < 0 {
				return p.amount
			}
		}
		return 0
	}
	low, high := after(slices.All(people)), after(slices.Backward(people))

	size := max(math.Abs(low), math.Abs(high))
	if size == 0 {
		size = max(math.Abs(people[0].amount), math.Abs(people[len(people)-1].amount))
	}
	if size == 0 {
		return roundWidth{1, 0}.split(people, 0, 0)
	}
	// From a hundredth of size's power of ten up. Four digits place a sum exactly in ranges of these widths.
	power := int(math.Floor(math.Log10(size)))
	var widths []roundWidth
	for p := power - 2; p <= power+1; p++ {
		widths = append(widths, roundWidth{1, p}, roundWidth{2, p}, roundWidth{5, p})
	}
	if low == high && low != 0 {
		// One sum has no spread that a width could fit, so its range is about as wide as it is large: 20 to 40
		// for 25.
		for widths[1].times(1) <= size*(1+1e-9) {
			widths = widths[1:]
		}
	}

	var best []*insightsv1.HowOftenRange
	most, fewest := 0, 0
	for _, w := range widths {
		ranges := w.split(people, low, high)
		empty := 0
		for _, r := range ranges {
			if r.GetPersonCount() == 0 {
				empty++
			}
		}
		if used := len(ranges) - empty; used > most || used == most && empty < fewest {
			best, most, fewest = ranges, used, empty
		}
	}
	return best
}

// roundWidth is 1, 2 or 5 times a power of ten.
type roundWidth struct {
	digit float64
	power int
}

// times returns n widths. Three of 0.1 are 0.3, where 3 * 0.1 is 0.30000000000000004.
func (w roundWidth) times(n float64) float64 {
	if w.power < 0 {
		return n * w.digit / math.Pow10(-w.power)
	}
	return n * w.digit * math.Pow10(w.power)
}

// index says which range sum is in, 0 being the one from 0 up. A sum a hair under a range's start is in it.
func (w roundWidth) index(sum float64) float64 {
	return math.Floor(sum/w.times(1) + 1e-6)
}

// split puts people in ranges of width w, or returns nil when there would be more than maxSumRanges. If everybody
// needs more than that, only low to high get ranges of their own, and one before and after them holds the rest. It
// has no end unless it holds them all.
func (w roundWidth) split(people []peopleAt, low, high float64) []*insightsv1.HowOftenRange {
	lowest, highest := w.index(people[0].amount), w.index(people[len(people)-1].amount)
	first, last := lowest, highest
	if last-first >= maxSumRanges {
		first, last = max(first, w.index(low)-1), min(last, w.index(high)+1)
	}
	if last-first >= maxSumRanges {
		return nil
	}
	counts := make([]int64, int(last-first)+1)
	for _, p := range people {
		counts[int(min(max(w.index(p.amount), first), last)-first)] += p.people
	}
	ranges := make([]*insightsv1.HowOftenRange, len(counts))
	for i := range ranges {
		r := insightsv1.HowOftenRange_builder{PersonCount: proto.Int64(counts[i])}
		if at := first + float64(i); at > first || lowest == first {
			r.From = proto.Float64(w.times(at))
		}
		if at := first + float64(i); at < last || highest == last {
			r.To = proto.Float64(w.times(at + 1))
		}
		ranges[i] = r.Build()
	}
	return ranges
}
