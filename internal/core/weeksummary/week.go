// Package weeksummary puts together how one week went for a project: its visitors and goals beside their usual numbers,
// what worked, what went wrong and what else moved.
package weeksummary

import (
	"slices"
	"time"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// LastWeek returns the Monday of the last whole week before now in loc. A date here is its UTC midnight.
func LastWeek(loc *time.Location, now time.Time) time.Time {
	y, m, d := now.In(loc).Date()
	return monday(time.Date(y, m, d, 0, 0, 0, 0, time.UTC)).AddDate(0, 0, -7)
}

// monday returns the Monday of the week that holds date.
func monday(date time.Time) time.Time {
	since := (int(date.Weekday()) + 6) % 7
	return date.AddDate(0, 0, -since)
}

// week is a week in a project's zone: the start of each of its days, and of the Monday after.
type week [8]time.Time

// weekOf returns the week that holds date.
func weekOf(loc *time.Location, date time.Time) week {
	y, m, d := monday(date).Date()
	var w week
	for i := range w {
		w[i] = tzx.DayStart(loc, y, m, d+i)
	}
	return w
}

func (w week) holds(t time.Time) bool { return !t.Before(w[0]) && t.Before(w[7]) }

// holdsDay reports whether w holds the day a note says starts at start. It goes by the day's noon, because the notes
// start a day at the half hour that holds its midnight, which can be in the week before.
func (w week) holdsDay(start time.Time) bool { return w.holds(noon(start)) }

// day returns which of w's days a note says starts at start, 0 for its Monday. w holds that day.
func (w week) day(start time.Time) int { return slices.IndexFunc(w[1:], noon(start).Before) }

func noon(start time.Time) time.Time { return start.Add(12 * time.Hour) }

// overlaps reports whether w holds a part of n, whose end is exclusive.
func (w week) overlaps(n *annotationsv1.Annotation) bool {
	start := n.GetStartTime().AsTime()
	if n.GetOngoing() || n.HasEndTime() {
		return start.Before(w[7]) && (n.GetOngoing() || n.GetEndTime().AsTime().After(w[0]))
	}
	return w.holds(start)
}
