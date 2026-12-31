package insights

import (
	"fmt"
	"slices"
	"strconv"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// metricPartial is one aggregate over a group of rows: its expression and the column it is selected as.
type metricPartial struct {
	expr string // e.g. "sum(...)"
	col  string
}

// metricParts is a metric in a form that merges. A statement reads the rows once, into small groups
// such as each day's rows of each country, and works the metric out over any set of those groups:
// a country's whole range, or the "$others" of a day.
//
//   - partials: the aggregates of one group, each selected as "expr AS col"
//   - rankExpr: what a group weighs in a ranking, over its partials: its own metric, with 0 for one
//     of no numbers, or for a statistic, a session average and a trend's average, min or max the
//     number of values it is of
//   - mergeExpr: the metric over a set of groups, over their partials. Counts and sums add, an
//     average divides the sums of its numerators and denominators, MIN and MAX re-minimize (skipping
//     NULL, as over rows), uniqMerge unions people, so one in two groups counts once, and
//     groupArrayMerge puts the values back together
//
// rankExpr and mergeExpr must only name columns that partials has. Nothing but tests checks that.
type metricParts struct {
	partials  []metricPartial
	rankExpr  string
	mergeExpr string
}

// metricSource is what a metric reads, in SQL.
type metricSource struct {
	text   string // the property it is of, read as text
	person string // the id of who did the event
	cond   string // the rows it is over; empty for all of them
	suffix string // ends its partials' columns, in a statement that has several sources
}

// where narrows s to the rows that cond holds for as well.
func (s metricSource) where(cond string) metricSource {
	if s.cond != "" {
		cond += " AND " + s.cond
	}
	s.cond = cond
	return s
}

// partial is the aggregate fn over arg.
func (s metricSource) partial(fn, arg, col string) metricPartial {
	expr := fn + "(" + arg + ")"
	if s.cond != "" {
		expr = fn + "If(" + arg + ", " + s.cond + ")"
	}
	return metricPartial{expr: expr, col: col + s.suffix}
}

// count is how many rows there are.
func (s metricSource) count(col string) metricPartial {
	expr := "count(*)"
	if s.cond != "" {
		expr = "countIf(" + s.cond + ")"
	}
	return metricPartial{expr: expr, col: col + s.suffix}
}

// metricPartsFor returns the parts of a count, a sum, an average, a min or a max. A ranking reads a
// uniq state with finalizeAggregation, a plain function of the row; only mergeExpr merges states.
func metricPartsFor(agg insightsv1.AggregationType, s metricSource) (metricParts, error) {
	number := "toFloat64OrNull(" + s.text + ")"
	count, users := s.count("cnt"), s.partial("uniqState", s.person, "users_state")

	// One metric per type; any other is rejected.
	//exhaustive:ignore
	switch agg {
	case insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL:
		return metricParts{
			partials:  []metricPartial{count},
			rankExpr:  "toFloat64(" + count.col + ")",
			mergeExpr: "toFloat64(sum(" + count.col + "))",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS:
		return metricParts{
			partials:  []metricPartial{users},
			rankExpr:  "toFloat64(finalizeAggregation(" + users.col + "))",
			mergeExpr: "toFloat64(uniqMerge(" + users.col + "))",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_PER_USER_AVG:
		return metricParts{
			partials:  []metricPartial{count, users},
			rankExpr:  fmt.Sprintf("if(finalizeAggregation(%[2]s) = 0, 0, toFloat64(%[1]s) / toFloat64(finalizeAggregation(%[2]s)))", count.col, users.col),
			mergeExpr: fmt.Sprintf("if(uniqMerge(%[2]s) = 0, 0, toFloat64(sum(%[1]s)) / toFloat64(uniqMerge(%[2]s)))", count.col, users.col),
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_SUM:
		sum := s.partial("sum", number, "sum_num")
		return metricParts{
			partials:  []metricPartial{sum},
			rankExpr:  "ifNull(" + sum.col + ", 0)",
			mergeExpr: "ifNull(sum(" + sum.col + "), 0)",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_AVG:
		// avg is not re-mergeable from per-group avgs (groups contribute different event counts), so
		// carry numerator + non-NULL denominator separately.
		sum, numbers := s.partial("sum", number, "sum_num"), s.partial("count", number, "cnt_num")
		return metricParts{
			partials:  []metricPartial{sum, numbers},
			rankExpr:  fmt.Sprintf("if(%[2]s = 0, 0, %[1]s / %[2]s)", sum.col, numbers.col),
			mergeExpr: fmt.Sprintf("if(sum(%[2]s) = 0, 0, sum(%[1]s) / sum(%[2]s))", sum.col, numbers.col),
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_MIN:
		lowest := s.partial("min", number, "min_num")
		return metricParts{
			partials:  []metricPartial{lowest},
			rankExpr:  "ifNull(" + lowest.col + ", 0)",
			mergeExpr: "ifNull(min(" + lowest.col + "), 0)",
		}, nil
	case insightsv1.AggregationType_AGGREGATION_TYPE_MAX:
		highest := s.partial("max", number, "max_num")
		return metricParts{
			partials:  []metricPartial{highest},
			rankExpr:  "ifNull(" + highest.col + ", 0)",
			mergeExpr: "ifNull(max(" + highest.col + "), 0)",
		}, nil
	default:
		return metricParts{}, fmt.Errorf("unsupported metric %s", agg)
	}
}

// addsUp reports whether several groups' numbers of agg add up to the one of all their events, as
// counts and sums do. Numbers of people don't, since someone can be in two groups.
func addsUp(agg insightsv1.AggregationType) bool {
	return slices.Contains([]insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_UNSPECIFIED, // counts, as TOTAL does
		insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL,
		insightsv1.AggregationType_AGGREGATION_TYPE_SUM,
	}, agg)
}

// isAvgMinMax reports whether agg is the average, the min or the max of a property.
func isAvgMinMax(agg insightsv1.AggregationType) bool {
	return slices.Contains([]insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MIN,
		insightsv1.AggregationType_AGGREGATION_TYPE_MAX,
	}, agg)
}

// isStatistic reports whether agg is a statistic of a property that needs its values all together:
// two days' medians don't give the median of both.
func isStatistic(agg insightsv1.AggregationType) bool {
	return slices.Contains([]insightsv1.AggregationType{
		insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE,
		insightsv1.AggregationType_AGGREGATION_TYPE_TRIMMED_AVG,
		insightsv1.AggregationType_AGGREGATION_TYPE_MODE,
		insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT,
		insightsv1.AggregationType_AGGREGATION_TYPE_STDDEV,
	}, agg)
}

// statisticParts returns the parts of ev's statistic. DISTINCT counts any text but an empty one. The
// others are of the values that are finite numbers, and 0 where there are none.
func statisticParts(ev *insightsv1.EventQuery, s metricSource) (metricParts, error) {
	if ev.GetAggregation() == insightsv1.AggregationType_AGGREGATION_TYPE_DISTINCT {
		s = s.where(s.text + " != ''")
		different, count := s.partial("uniqState", s.text, "texts_state"), s.count("cnt_texts")
		return metricParts{
			partials:  []metricPartial{different, count},
			rankExpr:  count.col,
			mergeExpr: "toFloat64(uniqMerge(" + different.col + "))",
		}, nil
	}

	number := "ifNull(toFloat64OrNull(" + s.text + "), nan)"
	s = s.where("isFinite(" + number + ")")
	values, count := s.partial("groupArrayState", number, "nums_state"), s.count("cnt_nums")
	all := "groupArrayMerge(" + values.col + ")"

	var merged string
	// One statistic per type; any other is rejected.
	//exhaustive:ignore
	switch ev.GetAggregation() {
	case insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE:
		// Exact, and between two values where it falls there: the median of 1 and 2 is 1.5, where
		// an estimate such as t-digest answers 1.
		merged = fmt.Sprintf("arrayReduce('quantileExactInclusive(%s)', %s)", strconv.FormatFloat(ev.GetPercentile()/100, 'f', -1, 64), all)
	case insightsv1.AggregationType_AGGREGATION_TYPE_TRIMMED_AVG:
		cut := "intDiv(length(" + all + "), 20)" // 5% of them at each end
		merged = fmt.Sprintf("arrayAvg(arraySlice(arraySort(%[1]s), 1 + %[2]s, length(%[1]s) - 2 * %[2]s))", all, cut)
	case insightsv1.AggregationType_AGGREGATION_TYPE_MODE:
		// Each value with how often it has come so far. Of the most often, the lowest.
		merged = fmt.Sprintf("arrayReduce('argMax', %[1]s, arrayMap((v, times) -> (times, -v), %[1]s, arrayEnumerateUniq(%[1]s)))", all)
	case insightsv1.AggregationType_AGGREGATION_TYPE_STDDEV:
		values = s.partial("stddevSampStableState", number, "stddev_state")
		merged = "stddevSampStableMerge(" + values.col + ")" // infinite for a single value
	default:
		return metricParts{}, fmt.Errorf("unsupported statistic %s", ev.GetAggregation())
	}
	return metricParts{
		partials:  []metricPartial{values, count},
		rankExpr:  count.col,
		mergeExpr: "ifNotFinite(" + merged + ", 0)",
	}, nil
}

// sessionAverageParts returns the parts of a session metric that is an average or a rate, over rows
// of one session each. ok is false for one that counts sessions, whose points add up.
func sessionAverageParts(metric insightsv1.SessionMetric) (parts metricParts, ok bool) {
	var sum string
	// Any other metric has no parts.
	//exhaustive:ignore
	switch metric {
	case insightsv1.SessionMetric_SESSION_METRIC_AVG_DURATION:
		sum = "sum(dateDiff('second', start_time, end_time))"
	case insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE:
		sum = "100 * countIf(event_count = 1)"
	case insightsv1.SessionMetric_SESSION_METRIC_AVG_EVENTS_PER_SESSION:
		sum = "sum(event_count)"
	default:
		return metricParts{}, false
	}
	return metricParts{
		partials:  []metricPartial{{expr: sum, col: "sum_num"}, {expr: "count()", col: "session_count"}},
		rankExpr:  "session_count",
		mergeExpr: "sum(sum_num) / sum(session_count)",
	}, true
}
