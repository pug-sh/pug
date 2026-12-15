package insights

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// TestAggregationsReadNumbersThroughChq pins the raw aggregations to chq's two
// reads of a number, the ones the numeric rollup's view reads each map value
// with, so the rollup and raw parse a value alike (numeric-rollup.md, section
// 1). A site that reads its number some other way, such as from the typed
// slots, fails it.
func TestAggregationsReadNumbersThroughChq(t *testing.T) {
	if got, want := chq.VariantTextExpr("v"), "ifNull(CAST(v AS Nullable(String)), '')"; got != want {
		t.Errorf("VariantTextExpr(v) = %s, want %s", got, want)
	}
	if got, want := chq.NumberExpr("x"), "toFloat64OrNull(x)"; got != want {
		t.Errorf("NumberExpr(x) = %s, want %s", got, want)
	}
	if got, want := chq.PropertyExpr("dur"), chq.VariantTextExpr("custom_properties['dur']"); got != want {
		t.Errorf("PropertyExpr(dur) = %s, want %s", got, want)
	}

	num := chq.NumberExpr(chq.PropertyExpr("dur"))
	kind := chq.Eq("kind", "play")
	for _, tc := range []struct {
		agg insightsv1.AggregationType
		// fn is the raw aggregate; partial is top K's first partial.
		fn, partial string
	}{
		{insightsv1.AggregationType_AGGREGATION_TYPE_SUM, "sum", "sum"},
		{insightsv1.AggregationType_AGGREGATION_TYPE_AVG, "avg", "sum"},
		{insightsv1.AggregationType_AGGREGATION_TYPE_MIN, "min", "min"},
		{insightsv1.AggregationType_AGGREGATION_TYPE_MAX, "max", "max"},
	} {
		t.Run(tc.agg.String(), func(t *testing.T) {
			expr, err := aggregationExpr(tc.agg, "dur")
			if err != nil {
				t.Fatal(err)
			}
			if want := "ifNull(" + tc.fn + "(" + num + "), 0)"; expr != want {
				t.Errorf("aggregationExpr = %s, want %s", expr, want)
			}

			exprIf, _, err := aggregationExprIf(kind, tc.agg, "dur")
			if err != nil {
				t.Fatal(err)
			}
			if want := "ifNull(" + tc.fn + "If(" + num + ", " + kind.SQL() + "), 0)"; exprIf != want {
				t.Errorf("aggregationExprIf = %s, want %s", exprIf, want)
			}

			parts, err := topKMetricPartsFor(insightsv1.TopKQuery_builder{
				Dimension:      insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum(),
				Metric:         tc.agg.Enum(),
				MetricProperty: proto.String("dur"),
			}.Build(), "")
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.partial + "(" + num + ")"; parts.partials[0].expr != want {
				t.Errorf("top K partial = %s, want %s", parts.partials[0].expr, want)
			}
		})
	}
}

// numericMetric is one event of a numeric spec: its kind, and agg of its
// property prop.
type numericMetric struct {
	kind string
	agg  insightsv1.AggregationType
	prop string
}

// numericSpec returns a spec of insight's type over ms.
func numericSpec(insight insightsv1.InsightType, ms ...numericMetric) *insightsv1.InsightQuerySpec {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insight.Enum()}.Build()
	for _, m := range ms {
		spec.SetEvents(append(spec.GetEvents(), insightsv1.EventQuery_builder{
			Event:               commonv1.EventFilter_builder{Kind: proto.String(m.kind)}.Build(),
			Aggregation:         m.agg.Enum(),
			AggregationProperty: proto.String(m.prop),
		}.Build()))
	}
	return spec
}

// numericTopKSpec returns a top K of agg of metricProperty along dim, by
// property when dim is DIMENSION_PROPERTY, over scope's events when scope isn't
// nil.
func numericTopKSpec(dim insightsv1.TopKQuery_Dimension, property string, agg insightsv1.AggregationType, metricProperty string, scope *commonv1.EventFilter) *insightsv1.InsightQuerySpec {
	tk := insightsv1.TopKQuery_builder{
		Dimension: dim.Enum(), Metric: agg.Enum(), MetricProperty: proto.String(metricProperty), Scope: scope,
	}.Build()
	if property != "" {
		tk.SetProperty(property)
	}
	return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), TopK: tk}.Build()
}

// TestNumericRollupRouting pins which requests the numeric rollup serves once
// both 30-minute rollups are on: SUM, AVG, MIN and MAX of a custom property over
// kinds alone, in a window and zone the event rollup's checks admit. Every
// other request reads what it read before.
func TestNumericRollupRouting(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	const (
		trends       = insightsv1.InsightType_INSIGHT_TYPE_TRENDS
		segmentation = insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION
		sum          = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		avg          = insightsv1.AggregationType_AGGREGATION_TYPE_AVG
		maxOf        = insightsv1.AggregationType_AGGREGATION_TYPE_MAX
		total        = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		day          = insightsv1.Granularity_GRANULARITY_DAY
		hour         = insightsv1.Granularity_GRANULARITY_HOUR
		minute       = insightsv1.Granularity_GRANULARITY_MINUTE
	)
	play := numericMetric{"play", sum, "dur"}
	country := commonv1.PropertyFilter_builder{
		Property: proto.String("$country"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("US"),
	}.Build()
	filtered := numericSpec(trends, play)
	filtered.SetFilterGroups([]*insightsv1.FilterGroup{
		insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{country}}.Build(),
	})
	eventFiltered := numericSpec(trends, play)
	eventFiltered.GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{country})
	brokenDown := numericSpec(trends, play)
	brokenDown.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
	byKind := insightsv1.TopKQuery_DIMENSION_EVENT_KIND
	inPlay := commonv1.EventFilter_builder{Kind: proto.String("play")}.Build()
	inFilteredPlay := commonv1.EventFilter_builder{Kind: proto.String("play"), Filters: []*commonv1.PropertyFilter{country}}.Build()
	topKFiltered := numericTopKSpec(byKind, "", sum, "dur", nil)
	topKFiltered.SetFilterGroups(filtered.GetFilterGroups())

	// IST midnight is 18:30 UTC, on the grid.
	const from, to = "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z"
	cases := []struct {
		name  string
		req   *insightsv1.QueryRequest
		table string // "" means raw events
		edges bool   // the table's window reads its partial buckets from events
	}{
		{"trends day", rollup30mReq(numericSpec(trends, play), "Asia/Kolkata", from, to, day), numericRollupTable, false},
		{"trends hour", rollup30mReq(numericSpec(trends, play), "Asia/Kolkata", "2026-12-08T18:30:00Z", to, hour), numericRollupTable, false},
		{"two events", rollup30mReq(numericSpec(trends, play, numericMetric{"view", maxOf, "load.time-ms"}), "Asia/Kolkata", from, to, day), numericRollupTable, false},
		// Raw gives each event of a kind named twice its own point per bucket,
		// and the zero fill gives a kind one.
		{"kind named twice", rollup30mReq(numericSpec(trends, play, numericMetric{"play", maxOf, "dur"}), "Asia/Kolkata", from, to, day), "", false},
		// A segmentation total has no points to fill.
		{"segmentation kind named twice", rollup30mReq(numericSpec(segmentation, numericMetric{"play", avg, "dur"}, numericMetric{"play", avg, "dur"}), "Asia/Kolkata", from, to, day), numericRollupTable, false},
		{"segmentation", rollup30mReq(numericSpec(segmentation, numericMetric{"play", avg, "dur"}), "Asia/Kolkata", from, to, day), numericRollupTable, false},
		{"from off the grid", rollup30mReq(numericSpec(trends, play), "Asia/Kolkata", "2026-12-01T18:45:00Z", to, day), numericRollupTable, true},
		{"$ property", rollup30mReq(numericSpec(trends, numericMetric{"play", sum, "$duration"}), "Asia/Kolkata", from, to, day), "", false},
		{"segmentation $ property", rollup30mReq(numericSpec(segmentation, numericMetric{"play", avg, "$duration"}), "Asia/Kolkata", from, to, day), "", false},
		{"filter group", rollup30mReq(filtered, "Asia/Kolkata", from, to, day), "", false},
		{"event filter", rollup30mReq(eventFiltered, "Asia/Kolkata", from, to, day), "", false},
		{"breakdown", rollup30mReq(brokenDown, "Asia/Kolkata", from, to, day), "", false},
		{"minute", rollup30mReq(numericSpec(trends, play), "Asia/Kolkata", "2026-12-09T09:30:00Z", to, minute), "", false},
		// An event with no kind means every event, which the table keys by kind.
		{"no kind", rollup30mReq(numericSpec(trends, numericMetric{"", sum, "dur"}), "Asia/Kolkata", from, to, day), "", false},
		// Neither table holds both metrics.
		{"sum with total", rollup30mReq(numericSpec(trends, play, numericMetric{"view", total, ""}), "Asia/Kolkata", from, to, day), "", false},
		// Kathmandu's +5:45 puts its midnights off the grid.
		{"kathmandu", rollup30mReq(numericSpec(trends, play), "Asia/Kathmandu", "2026-12-01T18:15:00Z", to, day), "", false},
		{"no whole bucket", rollup30mReq(numericSpec(trends, play), "Asia/Kolkata", "2026-12-05T10:05:00Z", "2026-12-05T10:55:00Z", hour), "", false},
		{"top k by kind", rollup30mReq(numericTopKSpec(byKind, "", sum, "dur", nil), "Asia/Kolkata", from, to, day), numericRollupTable, false},
		{"top k in a kind", rollup30mReq(numericTopKSpec(byKind, "", avg, "dur", inPlay), "Asia/Kolkata", from, to, day), numericRollupTable, false},
		// Top K has no time buckets, so any zone serves: Kathmandu's midnight is
		// off the grid, so its partial bucket comes from events.
		{"top k in kathmandu", rollup30mReq(numericTopKSpec(byKind, "", maxOf, "dur", nil), "Asia/Kathmandu", "2026-12-01T18:15:00Z", to, day), numericRollupTable, true},
		{"top k by user", rollup30mReq(numericTopKSpec(insightsv1.TopKQuery_DIMENSION_USER, "", sum, "dur", nil), "Asia/Kolkata", from, to, day), "", false},
		{"top k by property", rollup30mReq(numericTopKSpec(insightsv1.TopKQuery_DIMENSION_PROPERTY, "$country", sum, "dur", nil), "Asia/Kolkata", from, to, day), "", false},
		{"top k scope filter", rollup30mReq(numericTopKSpec(byKind, "", sum, "dur", inFilteredPlay), "Asia/Kolkata", from, to, day), "", false},
		{"top k filter group", rollup30mReq(topKFiltered, "Asia/Kolkata", from, to, day), "", false},
		{"top k $ metric", rollup30mReq(numericTopKSpec(byKind, "", sum, "$duration", nil), "Asia/Kolkata", from, to, day), "", false},
		// The event rollup still serves its own metrics, top K's too, which tries
		// the numeric rollup first.
		{"total", rollup30mReq(rollupTrendsSpec(total, "page_view", ""), "Asia/Kolkata", from, to, day), rollup30mTable, false},
		{"top k total by kind", rollup30mReq(numericTopKSpec(byKind, "", total, "", nil), "Asia/Kolkata", from, to, day), rollup30mTable, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sql, used := routedSQL(t, c.req, now, use30mRollup|useNumericRollup)
			if used != (c.table != "") {
				t.Fatalf("usedRollup = %v, want %v; SQL:\n%s", used, c.table != "", sql)
			}
			for _, table := range []string{numericRollupTable, rollup30mTable, rollupTable} {
				if table != c.table && strings.Contains(sql, table) {
					t.Errorf("reads %s, want only %q; SQL:\n%s", table, c.table, sql)
				}
			}
			if c.table == "" {
				return
			}
			if !strings.Contains(sql, "FROM "+c.table) {
				t.Errorf("want %s; SQL:\n%s", c.table, sql)
			}
			if got := strings.Contains(sql, "FROM events"); got != c.edges {
				t.Errorf("reads events = %v, want %v; SQL:\n%s", got, c.edges, sql)
			}
			// Each read of the numeric table comes with its two edge reads, the
			// event rows' and the property's, so no read bypasses them.
			if tables, events := strings.Count(sql, "FROM "+c.table), strings.Count(sql, "FROM events"); c.edges && events != 2*tables {
				t.Errorf("%d reads of %s, %d of events; SQL:\n%s", tables, c.table, events, sql)
			}
		})
	}

	// Off, the event rollup alone serves no SUM.
	req := rollup30mReq(numericSpec(trends, play), "Asia/Kolkata", from, to, day)
	if sql, used := routedSQL(t, req, now, use30mRollup); used || strings.Contains(sql, numericRollupTable) {
		t.Errorf("numeric rollup off: usedRollup = %v, want raw; SQL:\n%s", used, sql)
	}
}

// TestNumericRollupAloneRouting pins routing with only the numeric rollup on,
// as on a server whose event rollup view isn't built. The numeric rollup serves
// its metrics, and every other request reads what it read with the setting off,
// over the window as sent: a closed UTC preset's to of 23:59:59.999 stays off
// midnight, so the daily table, whose day is the server's, serves none of it.
func TestNumericRollupAloneRouting(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	const (
		trends = insightsv1.InsightType_INSIGHT_TYPE_TRENDS
		sum    = insightsv1.AggregationType_AGGREGATION_TYPE_SUM
		total  = insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL
		day    = insightsv1.Granularity_GRANULARITY_DAY
		byKind = insightsv1.TopKQuery_DIMENSION_EVENT_KIND
		from   = "2026-12-01T00:00:00Z"
		to     = "2026-12-07T23:59:59.999Z"
	)
	cases := []struct {
		name    string
		req     *insightsv1.QueryRequest
		numeric bool // served by the numeric rollup, else as with the setting off
	}{
		{"sum", rollup30mReq(numericSpec(trends, numericMetric{"play", sum, "dur"}), "UTC", from, to, day), true},
		{"top k sum by kind", rollup30mReq(numericTopKSpec(byKind, "", sum, "dur", nil), "UTC", from, to, day), true},
		{"total", rollup30mReq(rollupTrendsSpec(total, "page_view", ""), "UTC", from, to, day), false},
		{"top k total by kind", rollup30mReq(numericTopKSpec(byKind, "", total, "", nil), "UTC", from, to, day), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sql, used := routedSQL(t, useNumericRollup.queryWindow(c.req), now, useNumericRollup)
			if c.numeric {
				if !used || !strings.Contains(sql, "FROM "+numericRollupTable) {
					t.Errorf("usedRollup = %v, want the numeric rollup; SQL:\n%s", used, sql)
				}
				return
			}
			off, offUsed := routedSQL(t, useDailyRollup.queryWindow(c.req), now, useDailyRollup)
			if sql != off || used != offUsed {
				t.Errorf("routes unlike the setting off:\n got (rollup %v) %s\nwant (rollup %v) %s", used, sql, offUsed, off)
			}
		})
	}
}

// TestRollupChoiceWith pins setting and clearing one rollup's bit, as the
// server does for each rollup from its start check.
func TestRollupChoiceWith(t *testing.T) {
	c := useDailyRollup.with(use30mRollup, true).with(useNumericRollup, true)
	if !c.has(use30mRollup) || !c.has(useNumericRollup) {
		t.Fatalf("both on = %b, want both bits", c)
	}
	c = c.with(use30mRollup, false)
	if c.has(use30mRollup) || !c.has(useNumericRollup) {
		t.Errorf("event rollup cleared = %b, want the numeric bit alone", c)
	}
	if c.with(useNumericRollup, false) != useDailyRollup {
		t.Errorf("both cleared = %b, want none", c.with(useNumericRollup, false))
	}
}
