package templates

import (
	"fmt"
	"math"
	"time"
)

// SourceChart is a source's visitors beside everyone else's, in columns of one
// length, the last of which ends when they were counted.
type SourceChart struct {
	ColumnLength     time.Duration
	Visitors, Others []int64
}

// Title says how long a column is.
func (c SourceChart) Title() string {
	switch c.ColumnLength {
	case 30 * time.Minute:
		return "Visitors every half hour"
	case time.Hour:
		return "Visitors every hour"
	default:
		return fmt.Sprintf("Visitors every %d hours", c.ColumnLength/time.Hour)
	}
}

// stack is one column's parts in whole pixels: the source's, on top of everyone
// else's. A line of one pixel parts them when it has both.
type stack struct{ source, others int }

// stacks draws the columns to one scale, whose top is the column with the most
// visitors. A part with any visitor shows, and so does a column with none.
func (c SourceChart) stacks() []stack {
	var top int64 = 1
	for i := range c.Visitors {
		top = max(top, c.Visitors[i]+c.Others[i])
	}
	px := func(n int64) int { return int(math.Round(float64(n) / float64(top) * chartHeight)) }
	stacks := make([]stack, len(c.Visitors))
	for i, n := range c.Visitors {
		switch all := px(n + c.Others[i]); {
		case n == 0:
			stacks[i].others = max(all, minColumn)
		case c.Others[i] == 0:
			stacks[i].source = max(all, minColumn)
		default:
			parts := max(all-1, 2*minColumn)
			source := min(max(px(n), minColumn), parts-minColumn)
			stacks[i] = stack{source, parts - source}
		}
	}
	return stacks
}

// ChartTimes are when the chart starts, its middle and its end.
func (a TrafficSourceAlert) ChartTimes() (start, middle, end string) {
	n := len(a.Chart.Visitors)
	before := func(columns int) string {
		return a.clock(a.AsOf.Add(-time.Duration(columns) * a.Chart.ColumnLength))
	}
	return before(n), before(n / 2), before(0)
}
