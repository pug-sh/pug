// Package usual says where a chart's next number usually lies, going by the ones before it. See docs/architecture/insights.md
// (Usual range of a chart).
package usual

import (
	"math"
	"slices"
)

// Past is the number of an hour, a day or a week that came before.
type Past struct {
	Value   float64
	Weekend bool // whether it is an hour or a day of a weekend; weeks are all alike
}

// Rule is how many of the numbers before count.
type Rule struct {
	Back   int // how many days or weeks back they may lie
	least  int // how many there must be
	recent int // how many like ones, the most recent, a guess goes by
}

var (
	// Days is the rule for a day, and for an hour, which goes with the same hour of the days before.
	Days = Rule{Back: 28, least: 14, recent: 5}
	// Weeks is the rule for a week.
	Weeks = Rule{Back: 8, least: 6, recent: 3}
)

const (
	// spread is how many of the usual misses a number may lie off its guess.
	spread = 3
	// smallestMiss is what a count is off by at least, or one more would lie outside after days that were all the same.
	smallestMiss = 0.5
)

// Range returns the lowest and the highest that is usual for a number, and false when too little came before it, or when one of
// them would be larger than a number can be. near are the numbers before, the most recent first, from at most Back days or weeks
// back and without the ones that had none. weekend is whether the number is a weekend's, and count whether it counts something:
// the ends are whole then.
//
// The guess is the middle one of the most recent like numbers. The range is that, give or take three times the middle one of what
// the same guess missed the numbers before by. So one odd day hardly moves it, and a site that grows isn't odd all the time.
func (r Rule) Range(near []Past, weekend, count bool) (low, high float64, ok bool) {
	guess, ok := r.guess(near, weekend)
	if !ok || len(near) < r.least {
		return 0, 0, false
	}
	var misses []float64 // never empty: least leaves some with two like ones before them
	lowest := near[0].Value
	for i, p := range near {
		if before, ok := r.guess(near[i+1:], p.Weekend); ok {
			misses = append(misses, math.Abs(p.Value-before))
		}
		lowest = min(lowest, p.Value)
	}
	miss := Median(misses)
	if count {
		miss = max(miss, smallestMiss)
	}
	low, high = guess-spread*miss, guess+spread*miss
	if lowest >= 0 {
		// A small site's days differ so much that a day with nobody would be usual, though there never was one.
		low = max(low, lowest/2)
	}
	if count {
		low, high = math.Ceil(low), math.Floor(high)
	}
	if math.IsInf(low, 0) || math.IsInf(high, 0) {
		return 0, 0, false
	}
	return low, high, true
}

// guess returns the middle one of the most recent like numbers, and false when there are under two.
func (r Rule) guess(near []Past, weekend bool) (float64, bool) {
	like := make([]float64, 0, r.recent)
	for _, p := range near {
		if p.Weekend == weekend {
			like = append(like, p.Value)
		}
		if len(like) == r.recent {
			break
		}
	}
	if len(like) < 2 {
		return 0, false
	}
	return Median(like), true
}

// Median returns the middle one of values, or the mean of the middle two. There must be one.
func Median(values []float64) float64 {
	sorted := slices.Sorted(slices.Values(values))
	n := len(sorted)
	return sorted[(n-1)/2]/2 + sorted[n/2]/2 // the sum of the two can be too large
}
