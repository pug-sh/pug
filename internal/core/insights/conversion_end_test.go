package insights

import (
	"testing"
	"time"
)

func TestConversionEnd(t *testing.T) {
	const day, year = 24 * time.Hour, 365 * 24 * time.Hour
	to := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		limit     time.Duration
		now       time.Time
		wantEnd   time.Time
		wantFinal time.Time // zero for none
	}{
		{"the limit is over", 3 * day, to.Add(9 * day), to.Add(3 * day), time.Time{}},
		{"it is over right now", 3 * day, to.Add(3 * day), to.Add(3 * day), time.Time{}},
		{"it isn't", 3 * day, to.Add(day), to.Add(day), to.Add(3 * day)},
		{"it has a second left", 3 * day, to.Add(3*day - time.Second), to.Add(3*day - time.Second), to.Add(3 * day)},
		{"without a limit", 0, to.Add(day), to, time.Time{}},
		{"the dates end now", 3 * day, to, to, time.Time{}},
		{"they ended while the request was on its way", 3 * day, to.Add(2 * time.Minute), to.Add(2 * time.Minute), time.Time{}},
		{"they ended just before", 3 * day, to.Add(2*time.Minute + 1), to.Add(2*time.Minute + 1), to.Add(3 * day)},
		{"they go on after now", 3 * day, to.Add(-day), to, time.Time{}},
		{"a limit of a century", 100 * year, to.Add(day), to.Add(day), to.Add(7 * year)},
		{"a limit of a century, seven years on", 100 * year, to.Add(20 * year), to.Add(7 * year), time.Time{}},
	} {
		if got := conversionEnd(to, tc.limit, tc.now); !got.Equal(tc.wantEnd) {
			t.Errorf("%s: events count until %v, want %v", tc.name, got, tc.wantEnd)
		}
		if got := finalTime(to, tc.limit, tc.now); !got.Equal(tc.wantFinal) {
			t.Errorf("%s: the counts are final at %v, want %v", tc.name, got, tc.wantFinal)
		}
	}
}
