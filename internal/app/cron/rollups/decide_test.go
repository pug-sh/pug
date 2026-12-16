package rollups

import (
	"slices"
	"testing"
	"time"
)

func TestDue(t *testing.T) {
	const interval = 720 * time.Hour
	listed := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		last time.Time
		want bool
	}{
		{"no rebuild yet", time.Time{}, true},
		{"10 days after the last", listed.Add(-10 * 24 * time.Hour), false},
		{"exactly the interval", listed.Add(-interval), true},
		{"the interval less 5 minutes", listed.Add(-interval + 5*time.Minute), true},
		{"the interval less 2 hours", listed.Add(-interval + 2*time.Hour), false},
		{"before the last listing", listed.Add(time.Minute), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := due(listed, c.last, interval); got != c.want {
				t.Errorf("due(%s, %s) = %v, want %v", listed, c.last, got, c.want)
			}
		})
	}
}

// The time a run logs as the next rebuild's is the first listing time that is due.
func TestNextDueIsTheFirstDueListing(t *testing.T) {
	const interval = 720 * time.Hour
	last := time.Date(2026, 11, 16, 3, 0, 0, 0, time.UTC)
	next := nextDue(last, interval)
	if !due(next, last, interval) {
		t.Errorf("not due at nextDue %s", next)
	}
	if early := next.Add(-time.Nanosecond); due(early, last, interval) {
		t.Errorf("due at %s, before nextDue %s", early, next)
	}
}

// A daily run that stamps its listing time rebuilds every 30 days, even when the
// run 30 days after a rebuild starts a few minutes earlier in the day than the
// rebuild's own listing did.
func TestDailyScheduleRebuildsOnDay30(t *testing.T) {
	const interval = 720 * time.Hour
	base := time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
	// Day 0 lists at 03:03, day 30 at 03:01 and day 60 at 02:59.
	jitter := func(d int) time.Duration { return time.Duration(3-d%7) * time.Minute }

	var last time.Time
	var days []int
	for d := 0; d <= 70; d++ {
		listed := base.Add(time.Duration(d)*24*time.Hour + jitter(d))
		if due(listed, last, interval) {
			days = append(days, d)
			last = listed
		}
	}
	if want := []int{0, 30, 60}; !slices.Equal(days, want) {
		t.Errorf("rebuilt on days %v, want %v", days, want)
	}
}

func TestOverdue(t *testing.T) {
	const interval = 720 * time.Hour
	listed := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	w := []waitingRequest{
		{id: "late-1", completedAt: listed.Add(-interval - overdueAfter - time.Minute)},
		{id: "in-time", completedAt: listed.Add(-interval - 47*time.Hour)},
		{id: "late-2", completedAt: listed.Add(-interval - overdueAfter - time.Hour)},
	}
	if got, want := overdue(listed, w, interval), []waitingRequest{w[0], w[2]}; !slices.Equal(got, want) {
		t.Errorf("overdue = %v, want %v", got, want)
	}
}
