package notes

import (
	"slices"
	"testing"
	"time"
)

func mustLoad(t *testing.T, zone string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func checkStarts(t *testing.T, got []time.Time, want ...time.Time) {
	t.Helper()
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("dayStarts = %v, want %v", got, want)
	}
}

func TestDayStartsUTC(t *testing.T) {
	got := dayStarts(time.UTC, time.Date(2026, 3, 4, 20, 5, 0, 0, time.UTC), 3)
	checkStarts(t, got,
		time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC))
}

// Kolkata's offset is a whole number of half hours, so its days start at its
// midnights: Mar 4 at Mar 3 18:30 UTC.
func TestDayStartsKolkata(t *testing.T) {
	got := dayStarts(mustLoad(t, "Asia/Kolkata"), time.Date(2026, 3, 4, 6, 0, 0, 0, time.UTC), 2)
	checkStarts(t, got,
		time.Date(2026, 3, 2, 18, 30, 0, 0, time.UTC),
		time.Date(2026, 3, 3, 18, 30, 0, 0, time.UTC))
}

// Kathmandu's midnight is at 18:15 UTC, so its days start at 18:00 UTC: at
// 18:10 UTC, five minutes before its local midnight, Mar 5 has started.
func TestDayStartsKathmandu(t *testing.T) {
	got := dayStarts(mustLoad(t, "Asia/Kathmandu"), time.Date(2026, 3, 4, 18, 10, 0, 0, time.UTC), 2)
	checkStarts(t, got,
		time.Date(2026, 3, 3, 18, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 4, 18, 0, 0, 0, time.UTC))
}

// A day the clocks change on is as long as it is locally: from midnight to
// midnight.
func TestDayStartsAcrossDST(t *testing.T) {
	ny := mustLoad(t, "America/New_York")
	for _, c := range []struct {
		name  string
		day   time.Time // in the day the clocks change on
		hours float64
	}{
		{"spring forward", time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC), 23},
		{"fall back", time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), 25},
	} {
		t.Run(c.name, func(t *testing.T) {
			starts := dayStarts(ny, c.day.Add(24*time.Hour), 2)
			if got := starts[1].Sub(starts[0]).Hours(); got != c.hours {
				t.Errorf("the day is %v hours, want %v", got, c.hours)
			}
			for _, s := range starts {
				if local := s.In(ny); local.Hour() != 0 || local.Minute() != 0 {
					t.Errorf("a day starts at %s, not at midnight", local)
				}
			}
		})
	}
}

// Santiago's clocks skip from midnight to 1:00 on Sep 6, 2026, and Go places
// the missing midnight on Sep 5. The day starts at its first instant.
func TestDayStartsMidnightGap(t *testing.T) {
	loc := mustLoad(t, "America/Santiago")
	starts := dayStarts(loc, time.Date(2026, 9, 6, 18, 0, 0, 0, time.UTC), 2)
	if got := starts[1].In(loc); got.Day() != 6 {
		t.Errorf("Sep 6 starts at %s", got)
	}
	if got := starts[1].Add(-time.Nanosecond).In(loc); got.Day() != 5 {
		t.Errorf("the instant before Sep 6 starts is %s, want on Sep 5", got)
	}
}

func TestHoldsDay(t *testing.T) {
	newYork, kathmandu := mustLoad(t, "America/New_York"), mustLoad(t, "Asia/Kathmandu")
	for _, c := range []struct {
		name     string
		loc      *time.Location
		start, t time.Time
		want     bool
	}{
		{"the note's first day, from before it starts", time.UTC, time.Date(2025, 12, 5, 14, 0, 0, 0, time.UTC), time.Date(2025, 12, 5, 0, 0, 0, 0, time.UTC), true},
		{"the day before", time.UTC, time.Date(2025, 12, 5, 14, 0, 0, 0, time.UTC), time.Date(2025, 12, 4, 23, 59, 0, 0, time.UTC), false},
		{"the 90th day's end", time.UTC, time.Date(2025, 12, 5, 14, 0, 0, 0, time.UTC), time.Date(2026, 3, 4, 23, 59, 0, 0, time.UTC), true},
		{"the 91st day's start", time.UTC, time.Date(2025, 12, 5, 14, 0, 0, 0, time.UTC), time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC), false},
		{"the 90th day, an hour short", newYork, time.Date(2025, 12, 9, 0, 0, 0, 0, newYork), time.Date(2026, 3, 8, 23, 59, 0, 0, newYork), true},
		{"the 91st day, after an hour short", newYork, time.Date(2025, 12, 9, 0, 0, 0, 0, newYork), time.Date(2026, 3, 9, 0, 0, 0, 0, newYork), false},
		{"the 90th day, with an hour more", newYork, time.Date(2025, 8, 5, 0, 0, 0, 0, newYork), time.Date(2025, 11, 2, 23, 59, 0, 0, newYork), true},
		{"the 91st day, after an hour more", newYork, time.Date(2025, 8, 5, 0, 0, 0, 0, newYork), time.Date(2025, 11, 3, 0, 0, 0, 0, newYork), false},
		{"the 91st day, from the half hour holding its midnight", kathmandu, time.Date(2025, 12, 5, 14, 0, 0, 0, kathmandu), time.Date(2026, 3, 4, 23, 45, 0, 0, kathmandu), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := holdsDay(c.loc, c.start, c.t); got != c.want {
				t.Errorf("holdsDay(%s, %s) = %v, want %v", c.start, c.t, got, c.want)
			}
		})
	}
}
