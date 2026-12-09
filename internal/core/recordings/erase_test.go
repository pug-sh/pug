package recordings

import (
	"reflect"
	"testing"
	"time"
)

func utcDays(from string, n int) []time.Time {
	d, _ := time.Parse(time.DateOnly, from)
	out := make([]time.Time, n)
	for i := range n {
		out[i] = d.AddDate(0, 0, i)
	}
	return out
}

// The search days are UTC days, as object keys are, whatever zone the instants
// arrive in: an instant past local midnight but before UTC midnight is still the
// earlier day, and one before local midnight but past UTC midnight the later.
func TestSessionSearchDaysAreUTCDays(t *testing.T) {
	ist := time.FixedZone("UTC+5:30", 5*3600+1800)
	est := time.FixedZone("UTC-5", -5*3600)
	for _, tc := range []struct {
		name        string
		first, last time.Time
		want        []time.Time
	}{
		{"ahead of UTC, past local midnight", time.Date(2026, 12, 10, 0, 30, 0, 0, ist), time.Date(2026, 12, 10, 1, 0, 0, 0, ist), utcDays("2026-12-07", 3)},
		{"behind UTC, before local midnight", time.Date(2026, 12, 9, 20, 0, 0, 0, est), time.Date(2026, 12, 9, 21, 0, 0, 0, est), utcDays("2026-12-08", 3)},
		{"across UTC midnight", time.Date(2026, 12, 9, 23, 50, 0, 0, time.UTC), time.Date(2026, 12, 10, 0, 10, 0, 0, time.UTC), utcDays("2026-12-07", 4)},
		{"a long span is capped", time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC), utcDays("2026-11-29", 7)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SessionSearchDays(tc.first, tc.last)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
