package notes

import (
	"time"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/tzx"
)

// halfHour is the 30-minute rollup's bucket.
const halfHour = 30 * time.Minute

// dayStarts returns the starts of the n local days in loc ending with the last
// one that starts at or before now, oldest first. A day starts at local
// midnight, or at the start of the half hour holding it when loc's offset then
// isn't a whole number of half hours, so every day is whole rollup buckets.
func dayStarts(loc *time.Location, now time.Time, n int) []time.Time {
	y, m, d := dayOf(loc, now)
	starts := make([]time.Time, n)
	for i := range starts {
		starts[i] = dayStart(loc, y, m, d-(n-1-i))
	}
	return starts
}

// dayOf returns the local date of the day holding t: its date in loc, or the
// next one when that day has started, as a day can start up to 15 minutes
// before its midnight.
func dayOf(loc *time.Location, t time.Time) (int, time.Month, int) {
	y, m, d := t.In(loc).Date()
	if !dayStart(loc, y, m, d+1).After(t) {
		return time.Date(y, m, d+1, 12, 0, 0, 0, time.UTC).Date()
	}
	return y, m, d
}

// dayHolding returns the local day in loc that holds t: dayOf's, so one that
// starts before its midnight holds those minutes too.
func dayHolding(loc *time.Location, t time.Time) coreannotations.Span {
	y, m, d := dayOf(loc, t)
	return coreannotations.Span{Start: dayStart(loc, y, m, d), End: dayStart(loc, y, m, d+1)}
}

// maxNoteDays is how many of a project's days a note judged day by day holds at
// most.
const maxNoteDays = 90

// holdsDay reports whether a note that starts at start can hold the local day
// holding t: one from the note's first day to its maxNoteDays'th. It counts
// dates, so no limit falls within a day, whose visitors are counted whole.
func holdsDay(loc *time.Location, start, t time.Time) bool {
	since := localDate(loc, t).Sub(localDate(loc, start))
	return since >= 0 && since < maxNoteDays*24*time.Hour
}

// dayStart returns when the local day y-m-d starts in loc, in UTC: its first
// instant, moved back to the start of the UTC half hour holding it. A day out
// of its month's range normalizes, as time.Date's does.
func dayStart(loc *time.Location, y int, m time.Month, d int) time.Time {
	return tzx.DayStart(loc, y, m, d).Truncate(halfHour).UTC()
}
