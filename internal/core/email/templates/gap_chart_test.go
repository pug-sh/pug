package templates

import (
	"slices"
	"testing"
)

func TestDayChart(t *testing.T) {
	for _, tc := range []struct {
		name         string
		usual        int64
		days         []int64
		fell         int
		above, below int
		want         []column
	}{
		{"usual days", 60, []int64{60, 75, 90, 30, 3, 0}, 2, 31, 61, []column{
			{below: 61}, {above: 16, below: 61}, {above: 31, below: 61}, {below: 31}, {below: 3, fell: true}, {below: 2, fell: true},
		}},
		{"a day at twice the usual", 60, []int64{120, 60, 30, 2, 1}, 2, 46, 46, []column{
			{above: 46, below: 46}, {below: 46}, {below: 23}, {below: 2, fell: true}, {below: 2, fell: true},
		}},
		// A launch day is cut off at three times the usual, or the rest would be flat.
		{"a day at fifty times the usual", 60, []int64{3000, 60, 30, 6, 6}, 2, 61, 31, []column{
			{above: 61, below: 31}, {below: 31}, {below: 15}, {below: 3, fell: true}, {below: 3, fell: true},
		}},
		{"a day with no visitors before the fall", 60, []int64{60, 0, 60, 0, 0}, 2, 31, 61, []column{
			{below: 61}, {below: 2}, {below: 61}, {below: 2, fell: true}, {below: 2, fell: true},
		}},
		// A week's best day is what its chart is about, so nothing is cut off there.
		{"a week with a day at fifty times the usual", 60, []int64{3000, 1500, 30, 0}, 0, 90, 2, []column{
			{above: 90, below: 2}, {above: 44, below: 2}, {below: 2}, {below: 2},
		}},
		{"a week with no usual day", 0, []int64{30, 60, 0}, 0, 0, 92, []column{{below: 46}, {below: 92}, {below: 2}}},
		{"an empty week with no usual day", 0, []int64{0, 0}, 0, 0, 92, []column{{below: 2}, {below: 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newDayChart(tc.days, tc.usual, tc.fell)
			if got.above != tc.above || got.below != tc.below {
				t.Errorf("%d px above the usual day and %d below, want %d and %d", got.above, got.below, tc.above, tc.below)
			}
			if !slices.Equal(got.columns, tc.want) {
				t.Errorf("columns = %+v, want %+v", got.columns, tc.want)
			}
		})
	}
}

func TestDayChartLabels(t *testing.T) {
	for _, tc := range []struct {
		name         string
		days         []int64
		above, below string
	}{
		{"the usual day's line in the middle", []int64{60, 75}, "usual", "60"},
		{"near the foot", []int64{3000, 60}, "usual 60", ""},
	} {
		if above, below := newDayChart(tc.days, 60, 0).labels(); above != tc.above || below != tc.below {
			t.Errorf("%s: %q over %q, want %q over %q", tc.name, above, below, tc.above, tc.below)
		}
	}
}
