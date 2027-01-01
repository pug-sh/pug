package tilecache

import (
	"fmt"
	"strconv"
	"time"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// liveSlack is how far from the server's clock a window's end still counts as now, the
// slack that package insights uses under the same name.
const liveSlack = 2 * time.Minute

// minWindow is the shortest window whose answer is stored.
const minWindow = 48 * time.Hour

// boardDays are the ranges a board can have that are long enough to store, in days.
var boardDays = []int{7, 14, 30, 90, 180, 365}

// Range is a window the cron can keep warm: a board's range, from some days back to now, or
// the period of the same length just before it, which a tile with a comparison also asks for.
type Range struct {
	Days int
	// Shift is how many days earlier than Days the window starts. The app's starts Days
	// back (0), a public link's a day later (-1), and the app's can start a day earlier
	// when it is opened from another timezone (1).
	Shift  int
	Before bool
}

// shifts lists every Shift, the app's first: on a chart by week or month two of them often
// start the same window, which then has the app's name.
var shifts = []int{0, -1, 1}

// rangeNames holds every Range by its name in Redis.
var rangeNames = func() map[string]Range {
	out := map[string]Range{}
	for _, days := range boardDays {
		for _, shift := range shifts {
			for _, before := range []bool{false, true} {
				r := Range{Days: days, Shift: shift, Before: before}
				out[r.String()] = r
			}
		}
	}
	return out
}()

func (r Range) String() string {
	s := strconv.Itoa(r.Days) + "d"
	if r.Shift != 0 {
		s += fmt.Sprintf("%+d", r.Shift)
	}
	if r.Before {
		s = "before-" + s
	}
	return s
}

// At returns the window r is at now, on a chart by g in the project's zone loc.
func (r Range) At(now time.Time, g insightsv1.Granularity, loc *time.Location) (from, to time.Time) {
	start := r.start(now, g, loc)
	if r.Before {
		return start.Add(-now.Sub(start)), start
	}
	return start, now
}

// start is the project's midnight that begins r, or ends it when r is a period before. On a
// chart by week or month the app goes back to the first day of that week or month; a public
// link doesn't.
func (r Range) start(now time.Time, g insightsv1.Granularity, loc *time.Location) time.Time {
	y, m, d := now.In(loc).Date()
	// A calendar day, in UTC so that no change of the clock moves it.
	day := time.Date(y, m, d-r.Days-r.Shift, 0, 0, 0, 0, time.UTC)
	if r.Shift >= 0 {
		switch g {
		case insightsv1.Granularity_GRANULARITY_WEEK:
			day = day.AddDate(0, 0, -tzx.SinceMonday(day))
		case insightsv1.Granularity_GRANULARITY_MONTH:
			day = day.AddDate(0, 0, 1-day.Day())
		case insightsv1.Granularity_GRANULARITY_MINUTE, insightsv1.Granularity_GRANULARITY_HOUR, insightsv1.Granularity_GRANULARITY_DAY:
		}
	}
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
}

// Midnight is when the day begins in loc that comes days after the one now is in.
func Midnight(now time.Time, days int, loc *time.Location) time.Time {
	y, m, d := now.In(loc).Date()
	start := time.Date(y, m, d+days, 0, 0, 0, 0, loc)
	if start.Hour() == 23 {
		start = start.Add(time.Hour) // the clock skips that midnight, and Date returned the hour before it
	}
	return start
}

// rangesStarting lists the ranges that start at start, at most one for each length. On a
// chart by week or month two lengths can start together.
func rangesStarting(start, now time.Time, g insightsv1.Granularity, loc *time.Location, before bool) []Range {
	var out []Range
	for _, days := range boardDays {
		for _, shift := range shifts {
			r := Range{Days: days, Shift: shift, Before: before}
			if r.start(now, g, loc).Equal(start) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// nameWindow names [from, to) as a question asked at now: by the ranges it is, which it also
// returns, by its start when it is none and ends now, else by both its times. It reports
// false for a window too short to store.
func nameWindow(from, to, now time.Time, g insightsv1.Granularity, loc *time.Location) (string, []Range, bool) {
	if to.Sub(from) < minWindow {
		return "", nil, false
	}
	var ranges []Range
	live := to.Sub(now).Abs() <= liveSlack
	if live {
		ranges = rangesStarting(from, now, g, loc, false)
	} else if (now.Sub(to) - to.Sub(from)).Abs() <= liveSlack {
		// As long as the time since it ended, so the period just before one that ends now.
		ranges = rangesStarting(to, now, g, loc, true)
	}
	switch {
	case len(ranges) > 0:
		return ranges[0].String(), ranges, true
	case live:
		return exact(from) + "-now", nil, true
	default:
		return exact(from) + "-" + exact(to), nil, true
	}
}

// exact writes t to the nanosecond. UnixNano overflows outside the years 1678 to 2262.
func exact(t time.Time) string { return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond()) }
