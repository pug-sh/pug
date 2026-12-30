// Package rollingrange turns the ranges that Insights offers by name, such as "Last 30 days", into dates, and says how a
// chart over some dates is drawn. It follows the app (src/lib/date-presets.ts and src/lib/granularity.ts), or a link's
// numbers would differ from those of the chart it was made from.
package rollingrange

import (
	"time"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// Dates returns the dates of a range in loc, and false for a name this version doesn't know.
//
// A range that ends now ends at the start of the minute, so that everybody who asks within it asks the same. Only in the
// range's own first minute, which would leave nothing of it, does it end at now itself.
func Dates(name commonv1.RollingRange, now time.Time, loc *time.Location) (from, to time.Time, ok bool) {
	minute := now.Truncate(time.Minute).In(loc)
	y, m, d := minute.Date()
	monday := d - (int(minute.Weekday())+6)%7
	day := func(m time.Month, d int) time.Time { return tzx.DayStart(loc, y, m, d) }
	// The day after the same date n months ago, or after that month's last day if it has no such date.
	monthsAgo := func(n time.Month) time.Time {
		lastDay := time.Date(y, m-n+1, 0, 0, 0, 0, 0, time.UTC).Day()
		return day(m-n, min(d, lastDay)+1)
	}
	until := func(next time.Time) time.Time { return next.Add(-time.Millisecond) }

	switch name {
	case commonv1.RollingRange_ROLLING_RANGE_LAST_24_HOURS:
		from = minute.Add(-24 * time.Hour)
	case commonv1.RollingRange_ROLLING_RANGE_TODAY:
		from = day(m, d)
	case commonv1.RollingRange_ROLLING_RANGE_YESTERDAY:
		return day(m, d-1), until(day(m, d)), true
	case commonv1.RollingRange_ROLLING_RANGE_LAST_7_DAYS:
		from = day(m, d-7)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_14_DAYS:
		from = day(m, d-14)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS:
		from = day(m, d-30)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_3_MONTHS:
		from = monthsAgo(3)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_6_MONTHS:
		from = monthsAgo(6)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_12_MONTHS:
		from = monthsAgo(12)
	case commonv1.RollingRange_ROLLING_RANGE_THIS_WEEK:
		from = day(m, monday)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_WEEK:
		return day(m, monday-7), until(day(m, monday)), true
	case commonv1.RollingRange_ROLLING_RANGE_THIS_MONTH:
		from = day(m, 1)
	case commonv1.RollingRange_ROLLING_RANGE_LAST_MONTH:
		return day(m-1, 1), until(day(m, 1)), true
	case commonv1.RollingRange_ROLLING_RANGE_THIS_YEAR:
		from = day(time.January, 1)
	default:
		return time.Time{}, time.Time{}, false
	}
	if !from.Before(minute) {
		return from, now, true
	}
	return from, minute, true
}

// longest is how long a range can be for each granularity, as QueryRequest's rules have it.
var longest = map[insightsv1.Granularity]time.Duration{
	insightsv1.Granularity_GRANULARITY_MINUTE: 6 * time.Hour,
	insightsv1.Granularity_GRANULARITY_HOUR:   336 * time.Hour,
	insightsv1.Granularity_GRANULARITY_DAY:    8760 * time.Hour,
	insightsv1.Granularity_GRANULARITY_WEEK:   35064 * time.Hour,
	insightsv1.Granularity_GRANULARITY_MONTH:  87660 * time.Hour,
}

// Fits reports whether a chart from from to to can have bars of that size.
func Fits(granularity insightsv1.Granularity, from, to time.Time) bool {
	return to.Sub(from) <= longest[granularity]
}

// Fit returns the granularity, or, when the range is too long for it, the finest that isn't: this month by the hour
// becomes this month by the day after two weeks.
func Fit(granularity insightsv1.Granularity, from, to time.Time) insightsv1.Granularity {
	for _, g := range []insightsv1.Granularity{
		granularity,
		insightsv1.Granularity_GRANULARITY_HOUR,
		insightsv1.Granularity_GRANULARITY_DAY,
		insightsv1.Granularity_GRANULARITY_WEEK,
	} {
		if Fits(g, from, to) {
			return g
		}
	}
	return insightsv1.Granularity_GRANULARITY_MONTH
}

// FirstBar returns the start of the bar that holds from, so that the chart's first bar is a whole one. It returns from
// itself when the range would then be too long for the granularity.
func FirstBar(granularity insightsv1.Granularity, from, to time.Time, loc *time.Location) time.Time {
	local := from.In(loc)
	y, m, d := local.Date()
	start := from
	switch granularity {
	case insightsv1.Granularity_GRANULARITY_MINUTE:
		start = from.Truncate(time.Minute)
	case insightsv1.Granularity_GRANULARITY_HOUR:
		// By how much of it has passed, since two hours have the same name when the clocks go back.
		_, minutes, seconds := local.Clock()
		start = from.Add(-time.Duration(minutes)*time.Minute - time.Duration(seconds)*time.Second - time.Duration(local.Nanosecond()))
	case insightsv1.Granularity_GRANULARITY_DAY:
		start = tzx.DayStart(loc, y, m, d)
	case insightsv1.Granularity_GRANULARITY_WEEK:
		start = tzx.DayStart(loc, y, m, d-int(local.Weekday())) // from Sunday, as ClickHouse has them
	case insightsv1.Granularity_GRANULARITY_MONTH:
		start = tzx.DayStart(loc, y, m, 1)
	}
	if !Fits(granularity, start, to) {
		return from
	}
	return start
}
