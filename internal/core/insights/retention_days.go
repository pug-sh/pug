package insights

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// retentionInDays reports whether spec counts days since each person joined, and not buckets.
func retentionInDays(spec *insightsv1.InsightQuerySpec) bool {
	return spec.GetRetentionRollingDays() || len(spec.GetRetentionDayRanges()) > 0
}

// retentionDayBuckets is retentionTotalsBuckets for a spec that counts days since each person joined.
func retentionDayBuckets(spec *insightsv1.InsightQuerySpec, g insightsv1.Granularity, from, to, now time.Time) (buckets []time.Time, over []int, until time.Time) {
	var days []int // the last one of each value
	for _, r := range spec.GetRetentionDayRanges() {
		days = append(days, int(r.GetLastDay()))
	}
	if len(days) == 0 {
		for n := range 91 {
			days = append(days, n)
		}
	}
	// isOver is when the n-th day is over for everybody who joined before end.
	isOver := func(end time.Time, n int) time.Time {
		if spec.GetRetentionRollingDays() {
			return end.Add(time.Duration(n+1) * 24 * time.Hour)
		}
		y, m, d := end.Add(-time.Nanosecond).Date()
		return tzx.DayStart(end.Location(), y, m, d+n+1)
	}
	buckets = chartBuckets(g, from, to)
	for i := range buckets {
		end := to
		if i+1 < len(buckets) {
			end = buckets[i+1]
		}
		over = append(over, sort.Search(len(days), func(n int) bool { return isOver(end, days[n]).After(now) }))
	}
	return buckets, over, slices.MinFunc([]time.Time{now, isOver(to, days[len(days)-1])}, time.Time.Compare)
}

// retentionDaysExpr turns counted, an array of (occur_time, currency, amount), into one of the same with the
// day since joined_time instead of the time, or with the index of each of spec's ranges that this day is in.
func retentionDaysExpr(spec *insightsv1.InsightQuerySpec, counted, tz string) string {
	if utcBucketing(tz) {
		tz = "UTC"
	}
	day := "dateDiff('day', joined_time, c.1, '" + tz + "')"
	if spec.GetRetentionRollingDays() {
		day = "intDiv(toUnixTimestamp64Milli(c.1) - toUnixTimestamp64Milli(joined_time), 86400000)"
	}
	byDay := "arrayMap(c -> (toInt64(" + day + "), c.2, c.3), " + counted + ")"
	var ranges []string
	for i, r := range spec.GetRetentionDayRanges() {
		ranges = append(ranges, fmt.Sprintf("(toInt64(%d), %d, %d)", i, r.GetFirstDay(), r.GetLastDay()))
	}
	if len(ranges) == 0 {
		return byDay
	}
	// An event without an amount is only in the first of its ranges, so that it counts as skipped once.
	return fmt.Sprintf("arrayFlatten(arrayMap(c -> arrayMap(r -> (r.1, c.2, c.3), arraySlice(arrayFilter(r -> c.1 BETWEEN r.2 AND r.3, [%s]), 1, if(isFinite(c.3), %d, 1))), %s))",
		strings.Join(ranges, ", "), len(ranges), byDay)
}
