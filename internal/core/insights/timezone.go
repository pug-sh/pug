package insights

import (
	"fmt"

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
