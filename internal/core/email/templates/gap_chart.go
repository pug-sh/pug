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
	// labelHeight is what a line of the chart's labels takes.
	labelHeight = 15
)

// dayChart is a chart of visitors a day. A mail app may block an image and drop
// an SVG, so its columns are table cells with a height in whole pixels.
type dayChart struct {
	usual int64 // the usual day's visitors, 0 while they aren't known
	// The heights above and below the usual day's line. Without one, all of the
	// chart is below.
	above, below int
	columns      []column
}

// column is one day's height above and below the usual day's line, and whether
// it is one of the days of a gap.
type column struct {
	above, below int
	fell         bool
}

// newDayChart draws every day to one scale. The last fell of them are a gap.
//
// Its top is the busiest day, but at least one and a half usual days, to leave the
// usual day's line some room. Above a gap it is at most three: a launch day is cut
// off there, or it would flatten the rest.
func newDayChart(days []int64, usual int64, fell int) dayChart {
	top := max(float64(slices.Max(days)), 1.5*float64(usual))
	if fell > 0 {
		top = min(top, 3*float64(usual))
	}
	px := func(visitors int64) int {
		// Of an empty week without a usual day, the top is 0.
		return int(math.Round(min(float64(visitors), top) / max(top, 1) * chartHeight))
	}
	c := dayChart{usual: usual, below: chartHeight}
	if usual > 0 {
		c.below = px(usual)
	}
	c.above = chartHeight - c.below
	for i, n := range days {
		h := max(px(n), minColumn)
		c.columns = append(c.columns, column{
			above: max(h-c.below, 0),
			below: min(h, c.below),
			fell:  i >= len(days)-fell,
		})
	}
	return c
}

// labels are the words at the right end of the usual day's line, above and below
// it. A line near the foot has no room for any below.
func (c dayChart) labels() (above, below string) {
	if c.below < labelHeight {
		return "usual " + Count(c.usual), ""
	}
	return "usual", Count(c.usual)
}
