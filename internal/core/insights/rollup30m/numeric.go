package rollup30m

import chq "github.com/pug-sh/pug/internal/core/clickhouse"

const (
	// NumericTable is the numeric property rollup, which migration 021 creates
	// empty (docs/architecture/numeric-rollup.md).
	NumericTable = "dashboard_numeric_rollup_30m"
	// NumericColumns is NumericTable's column list, in the view's order.
	NumericColumns = "project_id, bucket, kind, property, bot, cnt, value_sum, value_min, value_max"
	// NumericKeys are the columns the numeric rollup's view groups by: every
	// column but the aggregates.
	NumericKeys = "project_id, bucket, kind, property, bot"
	// EventRowProperty is the property of the numeric rollup's event rows, which
	// count every event of a kind whatever it holds, with value columns of 0.
	// custom_properties never holds a $ key, so no property shares the name.
	EventRowProperty = "$__events__"
)

// Numeric is the 30-minute numeric property rollup. Per project, bucket, kind
// and bot it holds an event row, and a row for each custom property whose value
// reads as a number on some event, with the count, sum, minimum and maximum of
// those values. Values read the way the raw SUM, AVG, MIN and MAX read them,
// through chq.VariantTextExpr and chq.NumberExpr.
var Numeric = &Rollup{
	label: "the 30-minute numeric rollup",
	flag:  "numeric",
	table: NumericTable,
	columns: []Column{
		{Name: "project_id", Type: "String"},
		{Name: "bucket", Type: "DateTime('UTC')"},
		{Name: "kind", Type: "LowCardinality(String)"},
		{Name: "property", Type: "LowCardinality(String)"},
		{Name: "bot", Type: "UInt8"},
		{Name: "cnt", Type: "SimpleAggregateFunction(sum, UInt64)"},
		{Name: "value_sum", Type: "SimpleAggregateFunction(sum, Float64)"},
		{Name: "value_min", Type: "SimpleAggregateFunction(min, Float64)"},
		{Name: "value_max", Type: "SimpleAggregateFunction(max, Float64)"},
	},
	// One row per event and property: the event row, then each custom property
	// whose value reads as a number.
	selectSQL: "SELECT\n    " + numericColumns("p.1", "sum(p.2)", "min(p.2)", "max(p.2)") + `
FROM events
ARRAY JOIN arrayConcat(
    [('` + EventRowProperty + `', 0.)],
    arrayMap(kv -> (kv.1, assumeNotNull(kv.2)),
        arrayFilter(kv -> isNotNull(kv.2),
            arrayMap((k, v) -> (k, ` + chq.NumberExpr(chq.VariantTextExpr("v")) + `),
                mapKeys(custom_properties), mapValues(custom_properties))))
) AS p`,
	keys: NumericKeys,
}

// numericColumns are the numeric rollup's select expressions, with property
// read from property, and value_sum, value_min and value_max from valueSum,
// valueMin and valueMax.
func numericColumns(property, valueSum, valueMin, valueMax string) string {
	return `project_id,
    ` + bucketSQL + ` AS bucket,
    kind,
    ` + property + ` AS property,
    toUInt8(bot) AS bot,
    count() AS cnt,
    ` + valueSum + ` AS value_sum,
    ` + valueMin + ` AS value_min,
    ` + valueMax + ` AS value_max`
}

// NumericEdgeColumns returns the numeric rollup's rows for one property over
// events, with no ARRAY JOIN, from which insights reads a window's partial
// buckets (numeric-rollup.md, section 5): the event row's select list, the
// property row's, and the condition that keeps the events whose value reads as
// a number, which the property row's query must add. Grouped by NumericKeys,
// each gives the view's rows over the same events, in NumericColumns' order.
// The property is read with chq.PropertyExpr, as the raw aggregations read it.
//
// SAFETY: property is interpolated into SQL, so the contract on
// chq.PropertyExpr applies.
func NumericEdgeColumns(property string) (events, values, hasValue string) {
	n := chq.NumberExpr(chq.PropertyExpr(property))
	events = numericColumns("'"+EventRowProperty+"'", "0.", "0.", "0.")
	values = numericColumns("'"+property+"'",
		"sum(assumeNotNull("+n+"))", "min(assumeNotNull("+n+"))", "max(assumeNotNull("+n+"))")
	return events, values, "isNotNull(" + n + ")"
}
