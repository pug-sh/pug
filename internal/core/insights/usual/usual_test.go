package usual_test

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/usual"
)

// before returns the numbers of the days before one that is an on. values lists them from the first to the last, so with an on of
// Monday a line of seven is a week.
func before(on time.Weekday, values ...float64) []usual.Past {
	near := make([]usual.Past, 0, len(values))
	for _, v := range slices.Backward(values) {
		on = (on + 6) % 7
		near = append(near, usual.Past{Value: v, Weekend: on == time.Saturday || on == time.Sunday})
	}
	return near
}

// with returns values with another number on one day.
func with(values []float64, day int, value float64) []float64 {
	values = slices.Clone(values)
	values[day] = value
	return values
}

func TestRange(t *testing.T) {
	steady := []float64{
		100, 104, 98, 102, 101, 60, 58,
		103, 99, 100, 105, 97, 62, 59,
		98, 101, 103, 100, 102, 57, 61,
		102, 100, 99, 104, 101, 60, 63,
	}
	uneven := []float64{
		40, 18, 75, 30, 62, 20, 34,
		61, 24, 35, 90, 27, 22, 48,
		25, 70, 33, 84, 52, 41, 19,
		44, 28, 80, 21, 66, 23, 50,
	}
	refunds := []float64{
		120, -80, -30, 95, 140, 60, -20,
		75, -110, 130, -15, 90, 45, 70,
		-100, 85, -40, 125, 60, -30, 55,
		95, 150, -70, 105, -20, 40, 65,
	}
	averages := []float64{
		12.5, 13.25, 12, 12.75, 13, 11.5, 11.75,
		12.25, 13.5, 12.5, 12, 13.25, 11.25, 12,
		13, 12.75, 12.5, 13.5, 12, 11.75, 11.5,
		12.75, 13, 12.25, 12.5, 13.25, 12, 11.5,
	}
	growing := []float64{
		100, 102, 104, 106, 108, 110, 113, 115, 117, 120, 122, 124, 127, 129,
		132, 135, 137, 140, 143, 146, 149, 152, 155, 158, 161, 164, 167, 171,
	}
	weeks := func(values ...float64) []usual.Past {
		near := before(time.Monday, values...)
		for i := range near {
			near[i].Weekend = false
		}
		return near
	}

	for _, c := range []struct {
		name      string
		rule      usual.Rule
		near      []usual.Past
		weekend   bool
		average   bool // or a sum: no count
		low, high float64
		none      bool
	}{
		{name: "a weekday goes with weekdays", rule: usual.Days, near: before(time.Monday, steady...), low: 95, high: 107},
		{name: "a weekend day with weekend days", rule: usual.Days, near: before(time.Saturday, slices.Concat(steady[5:], []float64{101, 102, 99, 103, 100})...), weekend: true, low: 54, high: 66},
		{name: "one day with nine times as many hardly counts", rule: usual.Days, near: before(time.Monday, with(steady, 22, 900)...), low: 96, high: 108},
		{name: "nor does one with nobody", rule: usual.Days, near: before(time.Monday, with(steady, 22, 0)...), low: 95, high: 107},
		{name: "a site that grows is no surprise", rule: usual.Days, near: before(time.Monday, growing...), low: 122, high: 194},

		{name: "13 days are too few", rule: usual.Days, near: before(time.Monday, steady[15:]...), none: true},
		{name: "14 are enough", rule: usual.Days, near: before(time.Monday, steady[14:]...), low: 96, high: 106},
		{name: "one weekend day so far says nothing of the next", rule: usual.Days, near: append(slices.Repeat([]usual.Past{{Value: 100}}, 14), usual.Past{Value: 60, Weekend: true}), weekend: true, none: true},

		{name: "one more or less is nothing for a count", rule: usual.Days, near: before(time.Monday, slices.Repeat([]float64{10}, 28)...), low: 9, high: 11},
		{name: "an average can be the same every day", rule: usual.Days, near: before(time.Monday, slices.Repeat([]float64{10}, 28)...), average: true, low: 10, high: 10},
		{name: "an average keeps its fractions", rule: usual.Days, near: before(time.Monday, averages...), average: true, low: 11.625, high: 13.875},
		{name: "the largest there is", rule: usual.Days, near: before(time.Monday, slices.Repeat([]float64{math.MaxFloat64}, 28)...), average: true, low: math.MaxFloat64, high: math.MaxFloat64},
		{name: "an end that would be larger", rule: usual.Days, near: before(time.Monday, slices.Repeat([]float64{1e307, 7e307}, 14)...), average: true, none: true},
		{name: "a low end that would be", rule: usual.Days, near: before(time.Monday, slices.Repeat([]float64{-1e307, -7e307}, 14)...), average: true, none: true},

		{name: "never under half of the lowest day", rule: usual.Days, near: before(time.Monday, uneven...), low: 9, high: 119},
		{name: "so nobody is less than usual, even after a day with one", rule: usual.Days, near: before(time.Monday, with(uneven, 9, 1)...), low: 1, high: 119},
		{name: "but not after a day with nobody", rule: usual.Days, near: before(time.Monday, with(uneven, 9, 0)...), low: 0, high: 119},
		{name: "a sum with refunds can be negative", rule: usual.Days, near: before(time.Monday, refunds...), average: true, low: -85, high: 275},

		{name: "five weeks are too few", rule: usual.Weeks, near: weeks(700, 720, 690, 710, 705), none: true},
		{name: "six are enough", rule: usual.Weeks, near: weeks(700, 720, 690, 710, 705, 730), low: 665, high: 755},
		{name: "a week goes with the three before", rule: usual.Weeks, near: weeks(700, 720, 690, 710, 705, 730, 715, 699), low: 676, high: 754},
	} {
		t.Run(c.name, func(t *testing.T) {
			low, high, ok := c.rule.Range(c.near, c.weekend, !c.average)
			if ok == c.none || low != c.low || high != c.high {
				t.Errorf("Range = %v to %v, %t; want %v to %v, %t", low, high, ok, c.low, c.high, !c.none)
			}
		})
	}
}

func TestMedian(t *testing.T) {
	for _, c := range []struct {
		values []float64
		want   float64
	}{
		{[]float64{7}, 7},
		{[]float64{9, 1, 4}, 4},
		{[]float64{9, 1, 4, 6}, 5},
		{[]float64{math.MaxFloat64}, math.MaxFloat64},
		{[]float64{math.MaxFloat64, math.MaxFloat64}, math.MaxFloat64},
	} {
		if got := usual.Median(c.values); got != c.want {
			t.Errorf("Median(%v) = %v, want %v", c.values, got, c.want)
		}
	}
}
