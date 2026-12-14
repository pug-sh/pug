// Package bursts finds bursts of new visitors that share one setup, and notes
// each on the project's charts.
package bursts

import "slices"

// MinVisitors is the fewest new visitors above a setup's usual peak that make a
// burst.
const MinVisitors = 50

// holds reports whether newVisitors from one setup make a burst. Their excess
// over the setup's usual peak must reach MinVisitors. When the whole project
// also rose above its median, the excess must make up at least half of that
// rise, so a launch that lifts every setup is not taken for one.
func holds(newVisitors, setupPeak, projectVisitors, projectMedian int64) bool {
	excess := newVisitors - setupPeak
	if excess < MinVisitors {
		return false
	}
	jump := projectVisitors - projectMedian
	return jump <= 0 || 2*excess >= jump
}

// upperMedian returns the element at len/2 of a sorted copy of counts, or 0
// for none. counts is left as it was.
func upperMedian(counts []int64) int64 {
	if len(counts) == 0 {
		return 0
	}
	sorted := slices.Clone(counts)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}
