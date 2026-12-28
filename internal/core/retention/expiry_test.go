package retention

import (
	"math"
	"slices"
	"testing"
	"time"
)

func TestRecordingsCutoff(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	// 9 December in Auckland, and still the 8th in UTC.
	auckland := now.Add(10 * time.Hour).In(time.FixedZone("NZDT", 13*3600))
	for _, tc := range []struct {
		name string
		now  time.Time
		days int64
		want time.Time
	}{
		{"30 days", now, 30, day(2026, 11, 8)},
		{"a year", now, 365, day(2025, 12, 8)},
		{"by the UTC date", auckland, 30, day(2026, 11, 8)},
		{"past 1970", now, 30_000, time.Time{}},
		{"the largest", now, math.MaxInt64, time.Time{}},
	} {
		if got := recordingsCutoff(tc.now, tc.days); !got.Equal(tc.want) {
			t.Errorf("%s: cutoff = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestExpiryDue(t *testing.T) {
	e := expiry{cutoff: day(2026, 11, 8), longer: map[string]time.Time{
		"year": day(2025, 12, 8), "forever": {},
	}}
	projects := []string{"usual", "year", "forever"}
	for _, tc := range []struct {
		day  time.Time
		want []string
	}{
		{day(2026, 11, 8), nil},
		{day(2026, 11, 7), []string{"usual"}},
		{day(2025, 12, 8), []string{"usual"}},
		{day(2025, 12, 7), []string{"usual", "year"}},
	} {
		if got := e.due(projects, tc.day); !slices.Equal(got, tc.want) {
			t.Errorf("%s: due = %v, want %v", tc.day.Format(time.DateOnly), got, tc.want)
		}
	}
}
