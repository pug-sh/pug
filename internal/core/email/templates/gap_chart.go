package templates

import (
	"math"
	"slices"
)

const (
	// chartHeight is the chart's, in px, without its labels.
	chartHeight = 92
	// minColumn is what a day with no visitors gets, so that it doesn't look like a
	// day left out.
	minColumn = 2
)

// gapChart is the chart in the traffic gap email. A mail app may block an image
// and drop an SVG, so its columns are table cells with a height in whole pixels.
type gapChart struct {
	// The heights above and below the usual day's line.
	above, below int
	columns      []column
}

// column is one day's height above and below the usual day's line, and whether
// it is one of the two days of the gap.
type column struct {
	above, below int
	fell         bool
}

// newGapChart draws every day to one scale. Its top is the busiest day, but at
// least one and a half usual days, to leave the usual day's line some room, and
// at most three: a launch day is cut off there, or it would flatten the rest.
func newGapChart(a TrafficGapAlert) gapChart {
	usual, busiest := float64(a.UsualDailyVisitorCount), float64(slices.Max(a.DailyVisitorCounts))
	top := min(max(busiest, 1.5*usual), 3*usual)
	px := func(visitors float64) int { return int(math.Round(min(visitors, top) / top * chartHeight)) }
	c := gapChart{below: px(usual)}
	c.above = chartHeight - c.below
	for i, n := range a.DailyVisitorCounts {
		h := max(px(float64(n)), minColumn)
		c.columns = append(c.columns, column{
			above: max(h-c.below, 0),
			below: min(h, c.below),
			fell:  i >= len(a.DailyVisitorCounts)-2,
		})
	}
	return c
}
