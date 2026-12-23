package templates

import (
	"slices"
	"testing"
)

func TestGapChart(t *testing.T) {
	for _, tc := range []struct {
		name         string
		usual        int64
		days         []int64
		above, below int
		want         []column
	}{
		{"usual days", 60, []int64{60, 75, 90, 30, 3, 0}, 31, 61, []column{
			{below: 61}, {above: 16, below: 61}, {above: 31, below: 61}, {below: 31}, {below: 3, fell: true}, {below: 2, fell: true},
		}},
		{"a day at twice the usual", 60, []int64{120, 60, 30, 2, 1}, 46, 46, []column{
			{above: 46, below: 46}, {below: 46}, {below: 23}, {below: 2, fell: true}, {below: 2, fell: true},
		}},
		// A launch day is cut off at three times the usual, or the rest would be flat.
		{"a day at fifty times the usual", 60, []int64{3000, 60, 30, 6, 6}, 61, 31, []column{
			{above: 61, below: 31}, {below: 31}, {below: 15}, {below: 3, fell: true}, {below: 3, fell: true},
		}},
		{"a day with no visitors before the fall", 60, []int64{60, 0, 60, 0, 0}, 31, 61, []column{
			{below: 61}, {below: 2}, {below: 61}, {below: 2, fell: true}, {below: 2, fell: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newGapChart(TrafficGapAlert{UsualDailyVisitorCount: tc.usual, DailyVisitorCounts: tc.days})
			if got.above != tc.above || got.below != tc.below {
				t.Errorf("%d px above the usual day and %d below, want %d and %d", got.above, got.below, tc.above, tc.below)
			}
			if !slices.Equal(got.columns, tc.want) {
				t.Errorf("columns = %+v, want %+v", got.columns, tc.want)
			}
		})
	}
}
