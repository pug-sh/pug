package weeksummary

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// on is an hour of a day in 2026, in UTC.
func on(m time.Month, d, hh int) time.Time { return time.Date(2026, m, d, hh, 0, 0, 0, time.UTC) }

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load the zone: %v", err)
	}
	return loc
}

func TestWeekOf(t *testing.T) {
	kathmandu := func(d int) time.Time { return on(3, d, 0).Add(-5*time.Hour - 45*time.Minute) }
	for _, tc := range []struct {
		name, zone string
		date       time.Time
		want       week
	}{
		{"a Wednesday", "UTC", on(3, 11, 0), week{on(3, 9, 0), on(3, 10, 0), on(3, 11, 0), on(3, 12, 0), on(3, 13, 0), on(3, 14, 0), on(3, 15, 0), on(3, 16, 0)}},
		{"its Monday, 5:45 ahead of UTC", "Asia/Kathmandu", on(3, 9, 0), week{
			kathmandu(9), kathmandu(10), kathmandu(11), kathmandu(12), kathmandu(13), kathmandu(14), kathmandu(15), kathmandu(16),
		}},
		{"its Sunday, when the clocks go forward", "America/New_York", on(3, 8, 0), week{
			on(3, 2, 5), on(3, 3, 5), on(3, 4, 5), on(3, 5, 5), on(3, 6, 5), on(3, 7, 5), on(3, 8, 5), on(3, 9, 4),
		}},
		{"a Sunday that starts at 1:00", "America/Santiago", on(9, 2, 0), week{
			on(8, 31, 4), on(9, 1, 4), on(9, 2, 4), on(9, 3, 4), on(9, 4, 4), on(9, 5, 4), on(9, 6, 4), on(9, 7, 3),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, weekOf(zone(t, tc.zone), tc.date)); diff != "" {
				t.Errorf("weekOf (-want +got):\n%s", diff)
			}
		})
	}
}

func TestLastWeek(t *testing.T) {
	kolkata := zone(t, "Asia/Kolkata")
	for _, tc := range []struct{ now, want time.Time }{
		{time.Date(2026, 3, 16, 0, 0, 0, 0, kolkata), on(3, 9, 0)},
		{time.Date(2026, 3, 16, 8, 0, 0, 0, kolkata), on(3, 9, 0)},
		{time.Date(2026, 3, 15, 23, 59, 0, 0, kolkata), on(3, 2, 0)},
		{time.Date(2026, 3, 11, 12, 0, 0, 0, kolkata), on(3, 2, 0)},
	} {
		if got := LastWeek(kolkata, tc.now.UTC()); !got.Equal(tc.want) {
			t.Errorf("LastWeek(%v) = %v, want %v", tc.now, got, tc.want)
		}
	}
}
