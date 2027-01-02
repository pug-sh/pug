package insights

import (
	"context"
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// nestedTotals answers a trend with nest_breakdowns: the total over all of its range, and what each breakdown makes of
// each value of the one before it. See docs/architecture/insights.md (Nested totals).
func (e *Executor) nestedTotals(ctx context.Context, projectID string, req *insightsv1.QueryRequest) (*insightsv1.TrendsResult, error) {
	sql, args, err := nestedTotalsQuery(req, projectID)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "nested totals", false, err)
	}
	var totals []*insightsv1.NestedTotal
	err = e.ch.eachRow(ctx, "query nested totals", projectID, sql, args, func(rows driver.Rows) error {
		var values []string
		var isOthers uint8
		var total float64
		if err := rows.Scan(&values, &isOthers, &total); err != nil {
			return err
		}
		if isOthers == 1 {
			values[len(values)-1] = othersBucket // it came with the name of one that is in it
		}
		totals = append(totals, insightsv1.NestedTotal_builder{
			BreakdownValues: values,
			Total:           proto.Float64(total),
			IsOthers:        proto.Bool(isOthers == 1),
		}.Build())
		return nil
	})
	if err != nil {
		return nil, queryFailed(err)
	}
	return insightsv1.TrendsResult_builder{NestedTotals: totals}.Build(), nil
}

// nestedLimit is how many values of the next breakdown each value keeps. The more breakdowns, the fewer, so that the
// last one never has more than 10,000 in all. The contract names these numbers.
func nestedLimit(spec *insightsv1.InsightQuerySpec) int {
	limit := effectiveBreakdownLimit(spec.GetBreakdownLimit())
	switch len(spec.GetBreakdowns()) {
	case 3:
		return min(limit, 21)
	case 4:
		return min(limit, 10)
	case 5:
		return min(limit, 6)
	}
	return limit
}

// nestedTotalsQuery is the statement behind nested totals. Its rows are (values, is_others, total), in the order of the
// answer. ClickHouse ranks and folds the values, so that pug reads no more rows than it answers with. Each step names
// the one before once, as ClickHouse runs a CTE again wherever it is named:
//
//	cells:   the total of each combination of values
//	weighed: each cell with the total of each of its values
//	ranked:  each cell with the place of each of its values among those of the same parent, the largest first. All
//	         those behind the limit share the place after it.
//	placed:  each cell once for everything, once for its first value, once for the second within it and so on, down to
//	         the first that is behind the limit. So [2, 1] is the place of the largest part of the second largest value.
//	outer:   the total of each place. In their order each row comes before its parts.
func nestedTotalsQuery(req *insightsv1.QueryRequest, projectID string) (string, []any, error) {
	cellsOf := eventCells
	if req.GetSpec().HasSession() {
		cellsOf = sessionCells
	}
	cells, err := cellsOf(req, projectID)
	if err != nil {
		return "", nil, err
	}

	weighed := chq.NewQuery().Select("*").From("cells")
	rest := nestedLimit(req.GetSpec()) + 1 // the place of all the values behind the limit
	var values, places []string
	for i := range req.GetSpec().GetBreakdowns() {
		value, weight, parent := fmt.Sprintf("breakdown_%d", i), fmt.Sprintf("weight_%d", i), ""
		if i > 0 {
			parent = "PARTITION BY " + strings.Join(values, ", ") + " "
		}
		values = append(values, value)
		weighed.Select(fmt.Sprintf("sum(cell) OVER (PARTITION BY %s) AS %s", strings.Join(values, ", "), weight))
		// The frame changes no place but lets ClickHouse free each block once numbered, as in withTotals.
		places = append(places, fmt.Sprintf("least(dense_rank() OVER (%sORDER BY %s DESC, %s RANGE BETWEEN CURRENT ROW AND CURRENT ROW), %d)",
			parent, weight, value, rest))
	}

	return chq.NewQuery().
		With("cells", cells).
		With("weighed", weighed).
		With("ranked", chq.NewQuery().
			Select("["+strings.Join(values, ", ")+"] AS path", "["+strings.Join(places, ", ")+"] AS places", "cell").
			From("weighed")).
		With("placed", chq.NewQuery().
			Select("path", "arraySlice(places, 1, depth) AS place", "cell").
			From(fmt.Sprintf("ranked ARRAY JOIN range(if(has(places, %[1]d), indexOf(places, %[1]d), %[2]d) + 1) AS depth", rest, len(values)))).
		// A total can be more than a number can hold.
		Select("arraySlice(any(path), 1, length(place)) AS values", fmt.Sprintf("has(place, %d) AS is_others", rest), "ifNotFinite(sum(cell), 0) AS total").
		From("placed").
		GroupBy("place").
		OrderBy("place").
		WithQueryCache(analyticsCacheTTL).
		WithSpillThreshold(insightsSpillThresholdBytes).
		Build()
}

// eventCells counts the events of each combination of values (breakdown_0, breakdown_1 and so on), or adds up their
// aggregation_property.
func eventCells(req *insightsv1.QueryRequest, projectID string) (*chq.Query, error) {
	conds, err := eventConditions(req, projectID, requested(req))
	if err != nil {
		return nil, err
	}
	total := "toFloat64(count())"
	if aggregationType(req) == insightsv1.AggregationType_AGGREGATION_TYPE_SUM {
		number := "ifNull(toFloat64OrNull(" + chq.PropertyExpr(req.GetSpec().GetEvents()[0].GetAggregationProperty()) + "), nan)"
		conds = append(conds, chq.RawCond("isFinite("+number+")"))
		total = "sum(" + number + ")"
	}
	cells := chq.NewQuery().
		Select(total+" AS cell").
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Gte("occur_time", req.GetTimeRange().GetFrom().AsTime()),
			chq.Lt("occur_time", req.GetTimeRange().GetTo().AsTime()),
		).
		Where(conds...)
	for i, bd := range req.GetSpec().GetBreakdowns() {
		value := fmt.Sprintf("breakdown_%d", i)
		cells.Select(chq.PropertyExpr(bd.GetProperty()) + " AS " + value).GroupBy(value)
	}
	return cells, nil
}

// sessionCells counts the sessions of each combination of values instead. They are the sessions that the trend's lines
// count, each with the values of its first event.
func sessionCells(req *insightsv1.QueryRequest, projectID string) (*chq.Query, error) {
	sessions, err := buildSessionRowsCTE(req, projectID)
	if err != nil {
		return nil, err
	}
	cells := chq.NewQuery().With("sessions", sessions).Select("toFloat64(count()) AS cell").From("sessions")
	for i := range req.GetSpec().GetBreakdowns() {
		value := fmt.Sprintf("breakdown_%d", i)
		cells.Select(value).GroupBy(value)
	}
	return cells, nil
}
