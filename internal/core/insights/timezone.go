package insights

import (
	"fmt"
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// utcBucketing reports whether tz is "" or "UTC", the reporting timezones the daily
// rollup serves while the 30-minute rollup is off (see eventRollupFor).
// The daily table's day is the ClickHouse server's local date, which need not be UTC.
func utcBucketing(tz string) bool {
	return tzx.IsUTC(tz)
}

// bucketExpr returns the ClickHouse time-bucket expression for column at the
// request's granularity. The column is wrapped in toTimeZone() so every toStartOf*
// function truncates in the project's zone: this aligns day/week/month buckets (and
// hour buckets in fractional-offset zones) to the project's local calendar uniformly,
// with no per-function or week-mode special casing. "" and "UTC" name 'UTC' rather
// than leaving the expression zone-less, which would follow the ClickHouse server's
// zone. The result is cast back to a DateTime in that
// zone so it is the bucket's start instant: toStartOfWeek and toStartOfMonth return a
// Date, which the driver reads as midnight in the server's zone, not the project's. tz
// must already be charset- and existence-validated by the caller (ExecuteQuery runs
// tzx.Validate up front), which is what makes embedding it in the toTimeZone() and
// toDateTime() literals injection-safe.
func bucketExpr(g insightsv1.Granularity, column, tz string) (string, error) {
	fn, err := granularityFunc(g)
	if err != nil {
		return "", err
	}
	if utcBucketing(tz) {
		tz = "UTC"
	}
	return fmt.Sprintf("toDateTime(%s(toTimeZone(%s, '%s')), '%s')", fn, column, tz, tz), nil
}

// chartBuckets returns the start of each of the chart's buckets that [from, to) touches: the ones
// bucketExpr puts events in, in from's time zone.
func chartBuckets(g insightsv1.Granularity, from, to time.Time) []time.Time {
	var starts []time.Time
	y, m, d := from.Date()
	months, days := time.Month(0), 1
	switch g {
	case insightsv1.Granularity_GRANULARITY_MINUTE:
		for t := from.Truncate(time.Minute); t.Before(to); t = t.Add(time.Minute) {
			starts = append(starts, t)
		}
		return starts
	case insightsv1.Granularity_GRANULARITY_HOUR:
		return chartHours(from, to)
	case insightsv1.Granularity_GRANULARITY_DAY:
	case insightsv1.Granularity_GRANULARITY_WEEK:
		d, days = d-int(from.Weekday()), 7
	case insightsv1.Granularity_GRANULARITY_MONTH:
		d, days, months = 1, 0, 1
	}
	for t := tzx.DayStart(from.Location(), y, m, d); t.Before(to); t = tzx.DayStart(from.Location(), y, m, d) {
		// A day that the zone skips would start when the next one does.
		if len(starts) == 0 || t.After(starts[len(starts)-1]) {
			starts = append(starts, t)
		}
		m, d = m+months, d+days
	}
	return starts
}
