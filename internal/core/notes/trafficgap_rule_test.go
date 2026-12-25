package notes

import (
	"slices"
	"strconv"
	"testing"
)

// gapEnd is when the gap rule tests' blocks end: Saturday, Mar 14 2026, 12:00
// UTC.
var gapEnd = at(14, 12, 0)

func TestUpperMedian(t *testing.T) {
	for _, c := range []struct {
		vs   []int64
		want int64
	}{
		{[]int64{1, 2, 3, 4}, 3},
		{[]int64{5}, 5},
		{[]int64{4, 1, 3, 2}, 3},
		{[]int64{30, 300, 30}, 30},
	} {
		in := slices.Clone(c.vs)
		if got := upperMedian(c.vs); got != c.want {
			t.Errorf("upperMedian(%v) = %d, want %d", in, got, c.want)
		}
		if !slices.Equal(c.vs, in) {
			t.Errorf("upperMedian reordered its argument to %v", c.vs)
		}
	}
}

func TestGapUsualLeavesOutBlocksBeforeFirstEvents(t *testing.T) {
	c := gapCounts{first: blockStart(gapEnd, 9)}
	for k := 2; k <= 9; k++ {
		c.blocks[k] = 100
	}
	// Blocks 10 and on hold none, and would make the usual day 0 if they counted.
	if usual, ok := gapUsual(c, gapEnd); !ok || usual != 100 {
		t.Errorf("gapUsual = %d, %t; want 100, true", usual, ok)
	}
}

// Block 8 starts nine days before the blocks end.
func TestGapUsualNeedsNineDays(t *testing.T) {
	c := gapCounts{first: blockStart(gapEnd, 8)}
	for k := 2; k <= 8; k++ {
		c.blocks[k] = 100
	}
	if usual, ok := gapUsual(c, gapEnd); !ok || usual != 100 {
		t.Errorf("gapUsual = %d, %t after nine days; want 100, true", usual, ok)
	}
	c.first = c.first.Add(halfHour)
	if usual, ok := gapUsual(c, gapEnd); ok {
		t.Errorf("gapUsual = %d, true half an hour short of nine days, want false", usual)
	}
}

func TestGapUsualTakesTheSmallerMedian(t *testing.T) {
	for _, c := range []struct {
		name       string
		high, want int64 // blocks 2 to 6 hold high and the rest 30
	}{
		{"a surge before", 300, 30},
		{"a slump before", 3, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			counts := gapCounts{first: blockStart(gapEnd, 30)}
			for k := 2; k < len(counts.blocks); k++ {
				counts.blocks[k] = 30
				if k <= 6 {
					counts.blocks[k] = c.high
				}
			}
			if usual, ok := gapUsual(counts, gapEnd); !ok || usual != c.want {
				t.Errorf("gapUsual = %d, %t; want %d, true", usual, ok, c.want)
			}
		})
	}
}

func TestGapUsualsWeekIsBlocks2To8(t *testing.T) {
	c := gapCounts{first: blockStart(gapEnd, 30)}
	for k := 2; k < len(c.blocks); k++ {
		c.blocks[k] = 200
		if k <= 8 {
			c.blocks[k] = int64(100 - k)
		}
	}
	if usual, _ := gapUsual(c, gapEnd); usual != 95 {
		t.Errorf("gapUsual = %d, want 95, the middle of 92 to 98", usual)
	}
}

func TestIsGap(t *testing.T) {
	// quiet is two quiet blocks after four weeks at 100 visitors a day.
	quiet := func() gapCounts {
		c := gapCounts{first: blockStart(gapEnd, 30)}
		for k := 2; k < len(c.blocks); k++ {
			c.blocks[k] = 100
		}
		c.blocks[0], c.blocks[1] = 3, 3
		return c
	}
	for _, c := range []struct {
		name  string
		edit  func(*gapCounts)
		usual int64
		want  bool
	}{
		{"two quiet days", func(*gapCounts) {}, 100, true},
		{"a usual day under 20", func(c *gapCounts) { c.blocks[0], c.blocks[1] = 1, 1 }, 19, false},
		{"a usual day of 20", func(c *gapCounts) { c.blocks[0], c.blocks[1] = 1, 1 }, 20, true},
		{"exactly a tenth", func(c *gapCounts) { c.blocks[0], c.blocks[1] = 10, 10 }, 100, true},
		{"over a tenth today", func(c *gapCounts) { c.blocks[0] = 11 }, 100, false},
		{"over a tenth yesterday", func(c *gapCounts) { c.blocks[1] = 11 }, 100, false},
		{"over a fifth of a week ago", func(c *gapCounts) { c.blocks[7] = 14 }, 100, false},
		{"over a fifth of a week and a day ago", func(c *gapCounts) { c.blocks[8] = 14 }, 100, false},
		{"a fifth of the week before", func(c *gapCounts) { c.blocks[7], c.blocks[8] = 15, 15 }, 100, true},
		{"a fifth of the same day a week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 1, 10, 5, 50 }, 100, true},
		{"none, as the week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 0, 0, 0, 0 }, 100, false},
		{"none, after 4 a day the week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 0, 0, 4, 4 }, 100, false},
		{"none, after 5 a day the week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 0, 0, 5, 5 }, 100, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			counts := quiet()
			c.edit(&counts)
			if got := isGap(counts, c.usual); got != c.want {
				t.Errorf("isGap = %t, want %t", got, c.want)
			}
		})
	}
}

func TestFellTogether(t *testing.T) {
	// day is a project with a usual day of 100, by its visitors in blocks 0 and 1.
	day := func(today, before int64) judgedGap {
		c := gapCounts{first: blockStart(gapEnd, 30)}
		for k := 2; k < len(c.blocks); k++ {
			c.blocks[k] = 100
		}
		c.blocks[0], c.blocks[1] = today, before
		return judgedGap{counts: c, usual: 100}
	}
	busy, gone := day(100, 100), day(0, 0)
	weekend := day(0, 0)
	weekend.counts.blocks[7], weekend.counts.blocks[8] = 0, 0
	for _, c := range []struct {
		name     string
		judged   []judgedGap
		fell     int
		together bool
	}{
		{"none judged", nil, 0, false},
		{"two of two", []judgedGap{gone, gone}, 2, false},
		{"three of three", []judgedGap{gone, gone, gone}, 3, true},
		{"three of six", []judgedGap{gone, gone, gone, busy, busy, busy}, 3, true},
		{"three of seven", []judgedGap{gone, gone, gone, busy, busy, busy, busy}, 3, false},
		{"in block 0 only", []judgedGap{day(0, 100), day(0, 100), day(0, 100)}, 3, true},
		{"in block 1 only", []judgedGap{day(100, 0), day(100, 0), day(100, 0)}, 3, true},
		{"two in each block", []judgedGap{day(0, 100), day(0, 100), day(100, 0), day(100, 0)}, 2, false},
		{"to a fifth", []judgedGap{day(20, 100), day(20, 100), day(20, 100)}, 3, true},
		{"to over a fifth", []judgedGap{day(21, 100), day(21, 100), day(21, 100)}, 0, false},
		{"quiet a week before too", []judgedGap{weekend, weekend, weekend}, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			judged := make(map[string]judgedGap, len(c.judged))
			for i, j := range c.judged {
				judged[strconv.Itoa(i)] = j
			}
			if fell, together := fellTogether(judged); fell != c.fell || together != c.together {
				t.Errorf("fellTogether = %d, %t, want %d, %t", fell, together, c.fell, c.together)
			}
		})
	}
}

func TestBlockStart(t *testing.T) {
	if got, want := blockStart(gapEnd, 0), at(13, 12, 0); !got.Equal(want) {
		t.Errorf("block 0 starts at %s, want %s", got, want)
	}
	if got, want := blockStart(gapEnd, 29), at(13-29, 12, 0); !got.Equal(want) {
		t.Errorf("block 29 starts at %s, want %s", got, want)
	}
}
