package findings

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

const (
	counts  = findingsv1.Exclusion_EXCLUSION_UNSPECIFIED
	noData  = findingsv1.Exclusion_EXCLUSION_NO_DATA_YET
	unusual = findingsv1.Exclusion_EXCLUSION_UNUSUAL
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// A week earlier is the same local time, whatever the clocks did in between, and no window
// overlaps the next.
func TestBaselineWeeks(t *testing.T) {
	kolkata, ny := zone(t, "Asia/Kolkata"), zone(t, "America/New_York")
	santiago, vostok := zone(t, "America/Santiago"), zone(t, "Antarctica/Vostok")
	day := func(loc *time.Location, month time.Month, d, hour, minute int) time.Time {
		return time.Date(2026, month, d, hour, minute, 0, 0, loc)
	}
	for name, tc := range map[string]struct {
		from, to time.Time
		count    int
		loc      *time.Location
		want     [][2]time.Time
	}{
		"a day": {day(kolkata, 12, 15, 0, 0), day(kolkata, 12, 16, 0, 0), 4, kolkata, [][2]time.Time{
			{day(kolkata, 12, 8, 0, 0), day(kolkata, 12, 9, 0, 0)},
			{day(kolkata, 12, 1, 0, 0), day(kolkata, 12, 2, 0, 0)},
			{day(kolkata, 11, 24, 0, 0), day(kolkata, 11, 25, 0, 0)},
			{day(kolkata, 11, 17, 0, 0), day(kolkata, 11, 18, 0, 0)},
		}},
		"a week": {day(kolkata, 12, 8, 0, 0), day(kolkata, 12, 15, 0, 0), 2, kolkata, [][2]time.Time{
			{day(kolkata, 12, 1, 0, 0), day(kolkata, 12, 8, 0, 0)},
			{day(kolkata, 11, 24, 0, 0), day(kolkata, 12, 1, 0, 0)},
		}},
		"31 days, so five weeks apart": {day(kolkata, 10, 1, 0, 0), day(kolkata, 11, 1, 0, 0), 2, kolkata, [][2]time.Time{
			{day(kolkata, 8, 27, 0, 0), day(kolkata, 9, 27, 0, 0)},
			{day(kolkata, 7, 23, 0, 0), day(kolkata, 8, 23, 0, 0)},
		}},
		"35 days with an hour more, still five": {day(ny, 10, 5, 0, 0), day(ny, 11, 9, 0, 0), 1, ny, [][2]time.Time{
			{day(ny, 8, 31, 0, 0), day(ny, 10, 5, 0, 0)},
		}},
		"an hour, after the clocks went back": {day(ny, 11, 3, 9, 0), day(ny, 11, 3, 10, 0), 1, ny, [][2]time.Time{
			{day(ny, 10, 27, 9, 0), day(ny, 10, 27, 10, 0)},
		}},
		// On 2026-03-08 New York's clocks went from 2:00 to 3:00, at 7:00 UTC. A window that starts
		// or ends in between keeps its length.
		"half an hour the clocks skipped": {day(ny, 3, 15, 2, 30), day(ny, 3, 15, 3, 0), 1, ny, [][2]time.Time{
			{day(time.UTC, 3, 8, 6, 30), day(time.UTC, 3, 8, 7, 0)},
		}},
		"half an hour that ends as they skip": {day(ny, 3, 15, 1, 30), day(ny, 3, 15, 2, 0), 1, ny, [][2]time.Time{
			{day(time.UTC, 3, 8, 6, 30), day(time.UTC, 3, 8, 7, 0)},
		}},
		"an hour and a half that ends in the skipped hour": {day(ny, 3, 15, 1, 0), day(ny, 3, 15, 2, 30), 1, ny, [][2]time.Time{
			{day(time.UTC, 3, 8, 6, 0), day(time.UTC, 3, 8, 7, 30)},
		}},
		// On 2026-11-01 New York's clocks went from 2:00 back to 1:00, so 1:30 came twice. A week
		// that ends at the second 1:30 meets the week before it, which ends at the 1:30 a week
		// earlier, the one there was.
		"a week that ends at the second of two 1:30s": {day(ny, 10, 25, 1, 30), time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).In(ny), 1, ny, [][2]time.Time{
			{day(ny, 10, 18, 1, 30), day(ny, 10, 25, 1, 30)},
		}},
		// The week before starts at the skipped 2:00, which reads as 6:00 UTC, and the one before
		// that would keep its length to 7:00: it ends where the newer one starts instead.
		"a week that starts as the clocks skip": {day(ny, 3, 15, 2, 0), day(ny, 3, 22, 2, 0), 2, ny, [][2]time.Time{
			{day(time.UTC, 3, 8, 6, 0), day(time.UTC, 3, 15, 6, 0)},
			{day(time.UTC, 3, 1, 7, 0), day(time.UTC, 3, 8, 6, 0)},
		}},
		// On 2023-12-18 Vostok's clocks went from 2:00 back to midnight.
		"a week after a day with two midnights": {time.Date(2023, 12, 25, 0, 0, 0, 0, vostok), time.Date(2024, 1, 1, 0, 0, 0, 0, vostok), 2, vostok, [][2]time.Time{
			{time.Date(2023, 12, 17, 17, 0, 0, 0, time.UTC), time.Date(2023, 12, 25, 0, 0, 0, 0, vostok)},
			{time.Date(2023, 12, 11, 0, 0, 0, 0, vostok), time.Date(2023, 12, 17, 17, 0, 0, 0, time.UTC)},
		}},
		// On 2026-09-06 Santiago's clocks go from midnight to 1:00.
		"a day after one with no midnight": {day(santiago, 9, 13, 0, 0), day(santiago, 9, 14, 0, 0), 1, santiago, [][2]time.Time{
			{day(santiago, 9, 6, 1, 0), day(santiago, 9, 7, 0, 0)},
		}},
		"the day with no midnight": {day(santiago, 9, 6, 1, 0), day(santiago, 9, 7, 0, 0), 1, santiago, [][2]time.Time{
			{day(santiago, 8, 30, 1, 0), day(santiago, 8, 31, 0, 0)},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			got := baselineWeeks(insights.TimeWindow{From: tc.from.UTC(), To: tc.to.UTC()}, tc.count, tc.loc)
			if len(got) != len(tc.want) {
				t.Fatalf("%d windows, want %d", len(got), len(tc.want))
			}
			for i, w := range got {
				if !w.window.From.Equal(tc.want[i][0]) || !w.window.To.Equal(tc.want[i][1]) || w.exclusion != counts {
					t.Errorf("window %d is %v to %v (%s), want %v to %v", i+1,
						w.window.From.In(tc.loc), w.window.To.In(tc.loc), w.exclusion, tc.want[i][0], tc.want[i][1])
				}
			}
		})
	}
	if d := day(ny, 11, 3, 9, 0).Sub(day(ny, 10, 27, 9, 0)); d != 169*time.Hour {
		t.Errorf("the hour before the clocks went back is %s earlier, so the case above tests nothing", d)
	}
}

func TestLeaveOut(t *testing.T) {
	from := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	start := func(week int) time.Time { return from.AddDate(0, 0, -7*week) }
	longBefore := start(20)
	for _, tc := range []struct {
		name     string
		counts   []int64 // nearest first
		dataFrom time.Time
		want     []findingsv1.Exclusion
	}{
		{"alike", []int64{1000, 1100, 900, 1050}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"an outage", []int64{1000, 1100, 100, 1050}, longBefore, []findingsv1.Exclusion{counts, counts, unusual, counts}},
		{"a burst", []int64{1000, 4000, 900, 1050}, longBefore, []findingsv1.Exclusion{counts, unusual, counts, counts}},
		{"nothing at all", []int64{1000, 0, 1100, 1050}, longBefore, []findingsv1.Exclusion{counts, unusual, counts, counts}},
		{"a steady climb", []int64{900, 300, 100, 30}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"a steady fall", []int64{30, 100, 300, 900}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"odd even for a climb", []int64{800, 1600, 20, 100}, longBefore, []findingsv1.Exclusion{counts, counts, unusual, counts}},
		{"two odd ones leave one out, the odder", []int64{1000, 4000, 100, 1050}, longBefore, []findingsv1.Exclusion{counts, counts, unusual, counts}},
		{"a fall that can start a trend", []int64{400, 1000, 1000, 900}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"exactly double is not over double", []int64{1000, 2000, 1000, 1000}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"exactly half is not under half", []int64{1000, 500, 1000, 1000}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"one event over double is", []int64{1000, 2001, 1000, 1000}, longBefore, []findingsv1.Exclusion{counts, unusual, counts, counts}},
		{"one event under half is", []int64{1000, 499, 1000, 1000}, longBefore, []findingsv1.Exclusion{counts, unusual, counts, counts}},
		{"one event over double of a billion is", []int64{1_000_000_000, 2_000_000_001, 1_000_000_000, 1_000_000_000}, longBefore, []findingsv1.Exclusion{counts, unusual, counts, counts}},
		{"too few to call one odd", []int64{50, 60, 5, 70}, longBefore, []findingsv1.Exclusion{counts, counts, counts, counts}},
		{"three weeks can't call one odd", []int64{1000, 1100, 100}, longBefore, []findingsv1.Exclusion{counts, counts, counts}},
		{"the oldest starts on the first day", []int64{1000, 1100, 900, 0}, start(4).Add(15 * time.Hour), []findingsv1.Exclusion{counts, counts, counts, noData}},
		{"the oldest starts after it", []int64{1000, 1100, 900, 0}, start(4), []findingsv1.Exclusion{counts, counts, counts, unusual}},
		{"no day before the window", []int64{1000, 1100, 900, 1050}, from, []findingsv1.Exclusion{noData, noData, noData, noData}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := make([]week, len(tc.counts))
			for i := range ws {
				ws[i].window = insights.TimeWindow{From: start(i + 1), To: start(i+1).AddDate(0, 0, 1)}
			}
			leaveOut(ws, tc.counts, tc.dataFrom, nil)
			var got []findingsv1.Exclusion
			for _, w := range ws {
				got = append(got, w.exclusion)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("left out %v, want %v", got, tc.want)
			}
		})
	}
}

// The first day is judged on the days before the window: a spike, whenever it came, must not
// make an event look new, and a few events from wrong clocks must not make a new one look old.
func TestDataFrom(t *testing.T) {
	from := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	const before = 56 // days, the last of them the 56th
	dayEnd := func(d int) time.Time { return from.AddDate(0, 0, d-before) }
	for _, tc := range []struct {
		name string
		on   func(day int) float64
		want int // the first day, 0 for none
	}{
		{"1,000 a day", func(int) float64 { return 1000 }, 1},
		{"10 a day, and a spike in the window", func(int) float64 { return 10 }, 1},
		{"10 a day, and a spike days before", func(d int) float64 { return map[bool]float64{true: 100_000}[d == 52] + 10 }, 1},
		{"10 a day, and a spike of three days", func(d int) float64 { return map[bool]float64{true: 100_000}[d > 53] + 10 }, 1},
		{"a spike of five days reads as a launch", func(d int) float64 { return map[bool]float64{true: 100_000}[d > 51] + 10 }, 52},
		{"a newsletter a week", func(d int) float64 { return map[bool]float64{true: 100_000}[d%7 == 3] }, 3},
		{"weekdays only", func(d int) float64 { return map[bool]float64{true: 1000}[d%7 != 6 && d%7 != 0] }, 1},
		{"strays, then a launch ten days ago", func(d int) float64 { return map[bool]float64{true: 9_999}[d > 46] + 1 }, 47},
		{"strays, then a launch five days ago", func(d int) float64 { return map[bool]float64{true: 9_999}[d > 51] + 1 }, 52},
		{"one stray, then a launch two days ago", func(d int) float64 {
			return map[bool]float64{true: 1}[d == 10] + map[bool]float64{true: 10_000}[d > 54]
		}, 10},
		{"a rare event", func(d int) float64 { return map[bool]float64{true: 1}[d%14 == 4] }, 4},
		{"none", func(int) float64 { return 0 }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The window's own day, which isn't over and doesn't count.
			days := []insights.DayCount{{Day: insights.TimeWindow{From: from, To: from.AddDate(0, 0, 1)}, Count: 100_000}}
			for d := before; d >= 1; d-- {
				if n := int64(tc.on(d)); n > 0 { // a day without events has no row
					days = append(days, insights.DayCount{Day: insights.TimeWindow{From: dayEnd(d - 1), To: dayEnd(d)}, Count: n})
				}
			}
			slices.Reverse(days)
			want := from
			if tc.want > 0 {
				want = dayEnd(tc.want)
			}
			if got := dataFrom(days, from); !got.Equal(want) {
				t.Errorf("data from %v, want %v", got, want)
			}
		})
	}
	t.Run("three times more each week", func(t *testing.T) {
		var days []insights.DayCount
		for d := 1; d <= before; d++ {
			if n := int64(math.Round(10_000 * math.Pow(3, float64(d-before)/7))); n > 0 {
				days = append(days, insights.DayCount{Day: insights.TimeWindow{From: dayEnd(d - 1), To: dayEnd(d)}, Count: n})
			}
		}
		if got, oldestWeek := dataFrom(days, from), dayEnd(28); got.After(oldestWeek) {
			t.Errorf("data from %v, which leaves out the week from %v", got, oldestWeek)
		}
	})
}

func TestUsual(t *testing.T) {
	for _, tc := range []struct {
		kept              []int64
		usual, notAnyMore []int64
	}{
		{[]int64{1000, 1100, 900, 1050}, []int64{800, 1080}, []int64{700, 1400}},
		{[]int64{1000}, []int64{850, 1190}, []int64{800, 1210}},
		{[]int64{3, 5, 2, 4}, []int64{0, 9}, []int64{10}}, // chance alone moves 5 by about 2
		{[]int64{0, 0, 0, 0}, []int64{0, 2}, []int64{3}},
		{[]int64{24}, []int64{32}, []int64{61}},
		{[]int64{5}, []int64{4}, []int64{0}},
		{[]int64{4}, []int64{0}, []int64{9}},
	} {
		for _, n := range tc.usual {
			if !Usual(n, tc.kept) {
				t.Errorf("%d against %v isn't usual", n, tc.kept)
			}
		}
		for _, n := range tc.notAnyMore {
			if Usual(n, tc.kept) {
				t.Errorf("%d against %v is usual", n, tc.kept)
			}
		}
	}
}
