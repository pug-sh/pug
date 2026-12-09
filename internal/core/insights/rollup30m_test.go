package insights

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// TestRollup30mDimsMatchDailyMV pins the 30-minute MV's ARRAY JOIN to the live
// daily MV's (migration 012's MODIFY QUERY), tuple for tuple. While both rollups
// exist, a dimension can't then be added to one and not the other.
func TestRollup30mDimsMatchDailyMV(t *testing.T) {
	got := extractArrayJoinBlocks(rollup30mSelect())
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
	sel := rollup30mSelect()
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

func TestRollup30mCutover(t *testing.T) {
	now := time.Date(2026, 12, 9, 23, 14, 59, 400_000_000, time.UTC)
	if got, want := rollup30mCutover(now), time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("rollup30mCutover(%s) = %s, want %s", now, got, want)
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

	cases := []struct {
		name  string
		req   *insightsv1.QueryRequest
		table string // "" means raw events
	}{
		// IST midnight is 18:30 UTC, on the grid.
		{"kolkata day", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable},
		{"kolkata hour", rollup30mReq(trends, "Asia/Kolkata", "2026-12-08T18:30:00Z", "2026-12-09T12:00:00Z", hour), rollup30mTable},
		{"minute stays raw", rollup30mReq(trends, "Asia/Kolkata", "2026-12-09T09:30:00Z", "2026-12-09T12:00:00Z", min), ""},
		{"empty zone", rollup30mReq(trends, "", "2026-12-01T00:00:00Z", "2026-12-09T00:00:00Z", day), rollup30mTable},
		{"etc utc", rollup30mReq(trends, "Etc/UTC", "2026-12-01T00:00:00Z", "2026-12-09T00:00:00Z", day), rollup30mTable},
		// Kathmandu's +5:45 puts its midnights off the grid, even with an on-grid window.
		{"kathmandu", rollup30mReq(trends, "Asia/Kathmandu", "2026-12-01T18:00:00Z", "2026-12-09T12:00:00Z", day), ""},
		{"from off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:45:00Z", "2026-12-09T12:00:00Z", day), ""},
		{"past to off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-05T10:15:00Z", day), ""},
		{"past to on the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-05T10:30:00Z", day), rollup30mTable},
		{"live to off the grid", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:10:00Z", day), rollup30mTable},
		{"segmentation", rollup30mReq(segmentation, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable},
		{"top k", rollup30mReq(topK, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable},
		// Top K has no buckets, so the zone doesn't matter, only the window.
		{"top k kathmandu", rollup30mReq(topK, "Asia/Kathmandu", "2026-12-01T18:00:00Z", "2026-12-09T12:00:00Z", day), rollup30mTable},
		{"top k off the grid", rollup30mReq(topK, "Asia/Kathmandu", "2026-12-01T18:15:00Z", "2026-12-09T12:00:00Z", day), ""},
		// The app's windows. A live to is the browser's clock, which the server's now
		// has passed by the request's flight time.
		{"live to behind now", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T11:59:59.700Z", day), rollup30mTable},
		{"to past the live slack", rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-09T11:55:00Z", day), ""},
		// A closed preset ends at 23:59:59.999 local; ExecuteQuery moves it to midnight.
		{"inclusive end", normalizeInclusiveEnd(rollup30mReq(trends, "Asia/Kolkata", "2026-12-01T18:30:00Z", "2026-12-08T18:29:59.999Z", day)), rollup30mTable},
		{"helsinki midnight", rollup30mReq(trends, "Europe/Helsinki", "2026-12-01T22:00:00Z", "2026-12-09T11:59:59.700Z", day), rollup30mTable},
		// The app's Last 24 hours: HOUR granularity, from = now - 24h floored to the
		// hour in the reporting zone, to = the browser's clock. now - 24h is
		// 2026-12-08T12:00Z: 14:00 in Helsinki, and 17:30 in Kolkata, floored to 17:00.
		{"last 24 hours helsinki", rollup30mReq(trends, "Europe/Helsinki", "2026-12-08T12:00:00Z", "2026-12-09T11:59:59.700Z", hour), rollup30mTable},
		{"last 24 hours kolkata", rollup30mReq(trends, "Asia/Kolkata", "2026-12-08T11:30:00Z", "2026-12-09T11:59:59.700Z", hour), rollup30mTable},
		// An API caller sending from = now - 24h unfloored is off the grid.
		{"unaligned from", rollup30mReq(trends, "Asia/Kolkata", "2026-12-08T11:59:59.700Z", "2026-12-09T11:59:59.700Z", hour), ""},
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

// routedSQL runs the request through its insight type's router.
func routedSQL(t *testing.T, req *insightsv1.QueryRequest, now time.Time, choice rollupChoice) (string, bool) {
	t.Helper()
	var (
		sql  string
		used bool
		err  error
	)
	switch req.GetSpec().GetInsightType() {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS:
		var q TrendsQuery
		q, used, err = trendsQueryForExecution(req, "proj_123", now, choice)
		sql = q.SQL()
	case insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION:
		var q ScalarQuery
		q, used, err = segmentationQueryForExecution(req, "proj_123", now, choice)
		sql = q.SQL()
	case insightsv1.InsightType_INSIGHT_TYPE_TOP_K:
		var q TopKQuery
		q, used, err = topKQueryForExecution(req, "proj_123", now, choice)
		sql = q.SQL()
	case insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED, insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION, insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW,
		insightsv1.InsightType_INSIGHT_TYPE_MAP:
		t.Fatalf("no router for %s", req.GetSpec().GetInsightType())
	}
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
	if !strings.Contains(q.SQL(), "bucket >= ?") || !strings.Contains(q.SQL(), "bucket < ?") {
		t.Errorf("SQL lacks the bucket instant range:\n%s", q.SQL())
	}
	from, to := time.Date(2026, 12, 1, 18, 30, 0, 0, time.UTC), time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC)
	var sawFrom, sawTo bool
	for _, a := range q.args {
		if v, ok := a.(time.Time); ok {
			sawFrom = sawFrom || v.Equal(from)
			sawTo = sawTo || v.Equal(to)
		}
	}
	if !sawFrom || !sawTo {
		t.Errorf("args %v lack from %s and the rounded-up to %s", q.args, from, to)
	}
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
