package insights

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// TestRollup30mDimsMatchDailyMV pins the 30-minute MV's ARRAY JOIN to the live
// daily MV's (migration 012's MODIFY QUERY), tuple for tuple. While both rollups
// exist, a dimension can't then be added to one and not the other.
func TestRollup30mDimsMatchDailyMV(t *testing.T) {
	got := extractArrayJoinBlocks(rollup30m.Select)
	if len(got) != 1 {
		t.Fatalf("30-minute select has %d ARRAY JOIN blocks, want 1", len(got))
	}
	daily := extractArrayJoinBlocks(migrationUpSection(t, migration012Path))
	if len(daily) != 1 {
		t.Fatalf("012 Up has %d ARRAY JOIN blocks, want 1", len(daily))
	}
	squash := func(s string) string { return strings.Join(strings.Fields(s), "") }
	if squash(got[0]) != squash(daily[0]) {
		t.Errorf("30-minute ARRAY JOIN differs from 012's:\n got %s\nwant %s", squash(got[0]), squash(daily[0]))
	}
}

// TestRollup30mSelectBucketsInUTC pins the bucket to a 30-minute UTC grid that
// names its zone, so the server's zone never moves it.
func TestRollup30mSelectBucketsInUTC(t *testing.T) {
	sel := rollup30m.Select
	for _, want := range []string{
		"toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC') AS bucket",
		"toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless",
		"toUInt8(bot) AS bot",
		"uniqState(distinct_id) AS uniq_state",
	} {
		if !strings.Contains(sel, want) {
			t.Errorf("30-minute select lacks %q:\n%s", want, sel)
		}
	}
}

// rollup30mReq is a trends request in zone tz over [from, to) at granularity g.
func rollup30mReq(spec *insightsv1.InsightQuerySpec, tz, from, to string, g insightsv1.Granularity) *insightsv1.QueryRequest {
	return insightsv1.QueryRequest_builder{
		Spec:        spec,
		TimeRange:   rollupTimeRange(from, to),
		Granularity: g.Enum(),
		Timezone:    proto.String(tz),
	}.Build()
}

// TestRollup30mRouting pins which requests the 30-minute rollup serves once
// PUG_ROLLUP_30M_ENABLED is on, and that with it off routing is today's.
func TestRollup30mRouting(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	const (
		day  = insightsv1.Granularity_GRANULARITY_DAY
		hour = insightsv1.Granularity_GRANULARITY_HOUR
		min  = insightsv1.Granularity_GRANULARITY_MINUTE
	)
	trends := rollupTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "page_view", "$country")
	segmentation := rollupTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "page_view", "")
	segmentation.SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION)
	topK := rollupTopKSpec(insightsv1.TopKQuery_DIMENSION_PROPERTY, "$browser", "", insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL)
	countries := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_MAP.Enum(),
		Map:         insightsv1.MapQuery_builder{Metric: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum()}.Build(),
	}.Build()

	cases := []struct {
		name  string
		req   *insightsv1.QueryRequest
		table string // "" means raw events
		edges bool   // the table's window reads its partial buckets from events
	}{
		// IST midnight is 18:30 UTC, on the grid.
		{"kolkata day", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, false},
		{"kolkata hour", rollup30mReq(trends, "Asia/Kolkata", "2026-12-08T18:30:00Z", "2026-12-09T12:00:00Z", hour), rollup30mTable, false},
		{"minute stays raw", rollup30mReq(trends, "Asia/Kolkata", "2026-12-09T09:30:00Z", "2026-12-09T12:00:00Z", min), "", false},
		{"empty zone", rollup30mReq(trends, "", "2026-12-01T00:00:00Z", "2026-12-09T00:00:00Z", day), rollup30mTable, false},
		{"etc utc", rollup30mReq(trends, "Etc/UTC", "2026-12-01T00:00:00Z", "2026-12-09T00:00:00Z", day), rollup30mTable, false},
		// Kathmandu's +5:45 puts its midnights off the grid, even with an on-grid window.
		{"kathmandu", rollup30mReq(trends, "Asia/Kathmandu", "2026-12-01T18:00:00Z", "2026-12-09T12:00:00Z", day), "", false},
		// St. John's went from -2:30 to -3:30 at 00:01 local on 2010-11-07, 02:31 UTC:
		// both offsets are on the grid, the change is not.
		{"st johns 2010", rollup30mReq(trends, "America/St_Johns", "2010-11-06T02:30:00Z", "2010-11-08T03:30:00Z", day), "", false},
		// Off the grid, the partial buckets at either end come from events.
		{"from off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:45:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, true},
		{"past to off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-05T10:15:00Z", day), rollup30mTable, true},
		{"both ends off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:45:00Z", "2026-12-05T10:15:00Z", hour), rollup30mTable, true},
		// The app's previous-period comparison: a live window shifted back by its
		// own length ends on the grid and starts anywhere.
		{"previous period", rollup30mReq(segmentation, "Asia/Kolkata", "2026-12-08T11:30:00.300Z", "2026-12-08T18:30:00Z", day), rollup30mTable, true},
		// No whole bucket, so nothing for the table to serve.
		{"no whole bucket", rollup30mReq(trends, "Asia/Kolkata", "2026-12-05T10:05:00Z", "2026-12-05T10:55:00Z", hour), "", false},
		{"no whole bucket, live", rollup30mReq(trends, "Asia/Kolkata", "2026-12-09T11:40:00Z", "2026-12-09T11:59:59.700Z", hour), "", false},
		{"one whole bucket", rollup30mReq(trends, "Asia/Kolkata", "2026-12-05T09:55:00Z", "2026-12-05T10:35:00Z", hour), rollup30mTable, true},
		{"past to on the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-05T10:30:00Z", day), rollup30mTable, false},
		{"live to off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:10:00Z", day), rollup30mTable, false},
		{"segmentation", rollup30mReq(segmentation, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, false},
		{"top k", rollup30mReq(topK, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, false},
		// Top K has no buckets, so the zone doesn't matter, only the window.
		{"top k kathmandu", rollup30mReq(topK, "Asia/Kathmandu", "2026-12-01T18:00:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, false},
		{"top k off the grid", rollup30mReq(topK, "Asia/Kathmandu", "2026-12-01T18:15:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, true},
		{"map off the grid", rollup30mReq(countries, "Asia/Kathmandu", "2026-12-01T18:15:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable, true},
		{"kathmandu off the grid", rollup30mReq(trends, "Asia/Kathmandu", "2026-12-01T18:15:00Z", "2026-12-09T12:00:00Z", day), "", false},
		// The app's windows. A live to is the browser's clock, which the server's now
		// has passed by the request's flight time.
		{"live to behind now", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T11:59:59.700Z", day), rollup30mTable, false},
		{"to past the live slack", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T11:55:00Z", day), rollup30mTable, true},
		// A closed preset ends at 23:59:59.999 local; ExecuteQuery moves it to midnight.
		{"inclusive end", normalizeInclusiveEnd(rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-08T18:29:59.999Z", day)), rollup30mTable, false},
		{"helsinki midnight", rollup30mReq(trends, "Europe/Helsinki", "2026-12-01T22:00:00Z", "2026-12-09T11:59:59.700Z", day), rollup30mTable, false},
		// The app's Last 24 hours: HOUR granularity, from = now - 24h floored to the
		// hour in the reporting zone, to = the browser's clock. now - 24h is
		// 2026-12-08T12:00Z: 14:00 in Helsinki, and 17:30 in Kolkata, floored to 17:00.
		{"last 24 hours helsinki", rollup30mReq(trends, "Europe/Helsinki", "2026-12-08T12:00:00Z", "2026-12-09T11:59:59.700Z", hour), rollup30mTable, false},
		{"last 24 hours kolkata", rollup30mReq(trends, "Asia/Kolkata", "2026-12-08T11:30:00Z", "2026-12-09T11:59:59.700Z", hour), rollup30mTable, false},
		// An API caller sending from = now - 24h unfloored is off the grid.
		{"unaligned from", rollup30mReq(trends, "Asia/Kolkata", "2026-12-08T11:59:59.700Z", "2026-12-09T11:59:59.700Z", hour), rollup30mTable, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sql, used := routedSQL(t, c.req, now, use30mRollup)
			if used != (c.table != "") {
				t.Fatalf("usedRollup = %v, want %v; SQL:\n%s", used, c.table != "", sql)
			}
			if c.table == "" {
				return
			}
			if !strings.Contains(sql, "FROM "+c.table) || strings.Contains(sql, rollupTable) {
				t.Errorf("want only %s; SQL:\n%s", c.table, sql)
			}
			if got := strings.Contains(sql, "FROM events"); got != c.edges {
				t.Errorf("reads events = %v, want %v; SQL:\n%s", got, c.edges, sql)
			}
			// Each read of the table's body comes with its edges, so no read
			// bypasses them.
			if tables, events := strings.Count(sql, "FROM "+c.table), strings.Count(sql, "FROM events"); c.edges && tables != events {
				t.Errorf("%d reads of %s, %d of events; SQL:\n%s", tables, c.table, events, sql)
			}
		})
	}

	// Off, today's routing: the daily table serves "" over a UTC-midnight window,
	// and a non-UTC zone's trends stay raw.
	if sql, used := routedSQL(t, rollup30mReq(trends, "", "2026-12-01T00:00:00Z", "2026-12-09T00:00:00Z", day), now, useDailyRollup); !used || !strings.Contains(sql, "FROM "+rollupTable) {
		t.Errorf("flag off, \"\": usedRollup=%v, want the daily table; SQL:\n%s", used, sql)
	}
	if _, used := routedSQL(t, rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), now, useDailyRollup); used {
		t.Error("flag off, Asia/Kolkata: served from a rollup, want raw")
	}
}

// TestSplitRollup30m pins where a window is cut: the body runs from the first
// boundary at or after from to the last at or before a past to, or to the
// boundary at or after a live one, and the rest are edges.
func TestSplitRollup30m(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	type span struct{ from, to string }
	cases := []struct {
		name     string
		from, to string
		body     span // empty when nothing is served
		edges    []span
	}{
		{"on the grid", "2026-12-05T10:00:00Z", "2026-12-05T12:00:00Z", span{"2026-12-05T10:00:00Z", "2026-12-05T12:00:00Z"}, nil},
		{"from off the grid", "2026-12-05T10:05:00Z", "2026-12-05T12:00:00Z", span{"2026-12-05T10:30:00Z", "2026-12-05T12:00:00Z"},
			[]span{{"2026-12-05T10:05:00Z", "2026-12-05T10:30:00Z"}}},
		{"past to off the grid", "2026-12-05T10:00:00Z", "2026-12-05T11:59:59.999Z", span{"2026-12-05T10:00:00Z", "2026-12-05T11:30:00Z"},
			[]span{{"2026-12-05T11:30:00Z", "2026-12-05T11:59:59.999Z"}}},
		{"both ends off the grid", "2026-12-05T10:00:00.001Z", "2026-12-05T12:10:00Z", span{"2026-12-05T10:30:00Z", "2026-12-05T12:00:00Z"},
			[]span{{"2026-12-05T10:00:00.001Z", "2026-12-05T10:30:00Z"}, {"2026-12-05T12:00:00Z", "2026-12-05T12:10:00Z"}}},
		{"one whole bucket", "2026-12-05T09:55:00Z", "2026-12-05T10:35:00Z", span{"2026-12-05T10:00:00Z", "2026-12-05T10:30:00Z"},
			[]span{{"2026-12-05T09:55:00Z", "2026-12-05T10:00:00Z"}, {"2026-12-05T10:30:00Z", "2026-12-05T10:35:00Z"}}},
		{"no whole bucket", "2026-12-05T10:05:00Z", "2026-12-05T10:55:00Z", span{}, nil},
		{"live to, from off the grid", "2026-12-08T11:59:59.700Z", "2026-12-09T11:59:59.700Z", span{"2026-12-08T12:00:00Z", "2026-12-09T12:00:00Z"},
			[]span{{"2026-12-08T11:59:59.700Z", "2026-12-08T12:00:00Z"}}},
		{"live, inside one bucket", "2026-12-09T11:40:00Z", "2026-12-09T11:59:59.700Z", span{}, nil},
		{"to at the live slack", "2026-12-09T10:00:00Z", "2026-12-09T11:58:00Z", span{"2026-12-09T10:00:00Z", "2026-12-09T12:00:00Z"}, nil},
		{"to just past the live slack", "2026-12-09T10:00:00Z", "2026-12-09T11:57:59.999Z", span{"2026-12-09T10:00:00Z", "2026-12-09T11:30:00Z"},
			[]span{{"2026-12-09T11:30:00Z", "2026-12-09T11:57:59.999Z"}}},
		// A closed range ends 1 ms before local midnight, which no live to
		// marks: inside the slack, it still reads its last bucket from events.
		{"closed end inside the live slack", "2026-12-09T10:00:00Z", "2026-12-09T11:59:59.999Z", span{"2026-12-09T10:00:00Z", "2026-12-09T11:30:00Z"},
			[]span{{"2026-12-09T11:30:00Z", "2026-12-09T11:59:59.999Z"}}},
		// So does one whose midnight is off the grid, as at +5:45.
		{"closed end off the grid inside the live slack", "2026-12-09T10:00:00Z", "2026-12-09T11:58:59.999Z", span{"2026-12-09T10:00:00Z", "2026-12-09T11:30:00Z"},
			[]span{{"2026-12-09T11:30:00Z", "2026-12-09T11:58:59.999Z"}}},
	}
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := splitRollup30m(rollupTimeRange(c.from, c.to), now)
			if ok != (c.body != span{}) {
				t.Fatalf("served = %v, want %v", ok, c.body != span{})
			}
			if !ok {
				return
			}
			var want rollup30mSplit
			want.bodyFrom, want.bodyTo = at(c.body.from), at(c.body.to)
			for _, e := range c.edges {
				want.edges = append(want.edges, timeSpan{at(e.from), at(e.to)})
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("split = %+v, want %+v", got, want)
			}
		})
	}
}

// TestDimColumnsCoversEveryDimension keeps the edges readable for every
// dimension the rollup builders ask for.
func TestDimColumnsCoversEveryDimension(t *testing.T) {
	for _, name := range append([]string{totalDimName}, materializedDims...) {
		if _, ok := rollup30m.DimColumns(name); !ok {
			t.Errorf("rollup30m.DimColumns(%q) has no columns", name)
		}
	}
}

// routedSQL runs the request through its insight type's router.
func routedSQL(t *testing.T, req *insightsv1.QueryRequest, now time.Time, choice rollupChoice) (string, bool) {
	t.Helper()
	sql, used, err := route(req, now, choice)
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	return sql, used
}

// TestRollup30mBucketsInTheProjectsZone pins the 30-minute path's SQL: buckets
// come from the same bucketExpr as the raw path, over the UTC bucket column, and
// the window is an instant range with a live to rounded up to the next bucket.
func TestRollup30mBucketsInTheProjectsZone(t *testing.T) {
	req := rollup30mReq(rollupTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "page_view", ""),
		"Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:10:00Z", insightsv1.Granularity_GRANULARITY_DAY)
	q, used, err := trendsQueryForExecution(req, "proj_123", time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), use30mRollup)
	if err != nil || !used {
		t.Fatalf("route: used=%v err=%v", used, err)
	}
	if want := "toDateTime(toStartOfDay(toTimeZone(bucket, 'Asia/Kolkata')), 'Asia/Kolkata') AS t"; !strings.Contains(q.SQL(), want) {
		t.Errorf("SQL lacks %q:\n%s", want, q.SQL())
	}
	// The bucket range is an instant range from the request's from to its to
	// rounded up to the grid. Building it with chq as the query does keeps the
	// test to the instants, whatever form chq binds a time in.
	from, to := time.Date(2026, 12, 1, 18, 30, 0, 0, time.UTC), time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC)
	for _, c := range []chq.Condition{chq.Gte("bucket", from), chq.Lt("bucket", to)} {
		if !strings.Contains(q.SQL(), c.SQL()) {
			t.Errorf("SQL lacks %q:\n%s", c.SQL(), q.SQL())
		}
		for _, want := range c.Args() {
			if !slices.ContainsFunc(q.args, func(a any) bool { return sameArg(a, want) }) {
				t.Errorf("args %v lack %v, bound by %q", q.args, want, c.SQL())
			}
		}
	}
}

// sameArg reports whether two bound args are equal, comparing instants as
// instants.
func sameArg(a, b any) bool {
	if at, ok := a.(time.Time); ok {
		bt, ok := b.(time.Time)
		return ok && at.Equal(bt)
	}
	return reflect.DeepEqual(a, b)
}

// TestNormalizeInclusiveEnd moves a to one millisecond before a 30-minute boundary
// onto the boundary, on a copy, and leaves every other to alone.
func TestNormalizeInclusiveEnd(t *testing.T) {
	cases := []struct{ to, want string }{
		{"2026-12-08T18:29:59.999Z", "2026-12-08T18:30:00Z"},
		{"2026-12-08T23:59:59.999Z", "2026-12-09T00:00:00Z"},
		{"2026-12-08T18:30:00Z", "2026-12-08T18:30:00Z"},
		{"2026-12-08T18:29:59.998Z", "2026-12-08T18:29:59.998Z"},
		{"2026-12-08T10:15:00Z", "2026-12-08T10:15:00Z"},
	}
	for _, c := range cases {
		req := rollup30mReq(rollupTrendsSpec(insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL, "page_view", ""),
			"Asia/Kolkata", "2026-12-01T18:30:00Z", c.to, insightsv1.Granularity_GRANULARITY_DAY)
		got := normalizeInclusiveEnd(req)
		if g := got.GetTimeRange().GetTo().AsTime().Format(time.RFC3339Nano); g != c.want {
			t.Errorf("normalizeInclusiveEnd(%s) = %s, want %s", c.to, g, c.want)
		}
		if g := req.GetTimeRange().GetTo().AsTime().Format(time.RFC3339Nano); g != c.to {
			t.Errorf("normalizeInclusiveEnd changed its argument's to to %s", g)
		}
	}
}

// The comparison period is normalized like time_range, so a session stats
// comparison_total keeps matching a SEGMENTATION over the same range.
func TestNormalizeInclusiveEnd_ComparisonRange(t *testing.T) {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.Enum(),
		Session: insightsv1.SessionQuery_builder{
			Metrics: []insightsv1.SessionMetric{insightsv1.SessionMetric_SESSION_METRIC_SESSIONS},
		}.Build(),
	}.Build()
	for _, c := range []struct{ to, cto, wantTo, wantCto string }{
		{"2026-12-09T00:00:00Z", "2026-12-07T23:59:59.999Z", "2026-12-09T00:00:00Z", "2026-12-08T00:00:00Z"},
		{"2026-12-08T23:59:59.999Z", "2026-12-07T23:59:59.999Z", "2026-12-09T00:00:00Z", "2026-12-08T00:00:00Z"},
		{"2026-12-08T23:59:59.999Z", "2026-12-07T10:15:00Z", "2026-12-09T00:00:00Z", "2026-12-07T10:15:00Z"},
	} {
		req := rollup30mReq(spec, "UTC", "2026-12-08T00:00:00Z", c.to, insightsv1.Granularity_GRANULARITY_HOUR)
		req.SetComparisonTimeRange(rollupTimeRange("2026-12-07T00:00:00Z", c.cto))
		got := normalizeInclusiveEnd(req)
		if g := got.GetTimeRange().GetTo().AsTime().Format(time.RFC3339Nano); g != c.wantTo {
			t.Errorf("to %s: got %s, want %s", c.to, g, c.wantTo)
		}
		if g := got.GetComparisonTimeRange().GetTo().AsTime().Format(time.RFC3339Nano); g != c.wantCto {
			t.Errorf("comparison to %s: got %s, want %s", c.cto, g, c.wantCto)
		}
		if g := req.GetComparisonTimeRange().GetTo().AsTime().Format(time.RFC3339Nano); g != c.cto {
			t.Errorf("normalizeInclusiveEnd changed its argument's comparison to to %s", g)
		}
	}
}
