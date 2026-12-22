package notes

import (
	"slices"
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
	c := gapCounts{first: blockStart(gapEnd, 4)}
	for k := 2; k <= 4; k++ {
		c.blocks[k] = 100
	}
	// Blocks 5 and on hold none, and would make the usual day 0 if they counted.
	if usual, ok := gapUsual(c, gapEnd); !ok || usual != 100 {
		t.Errorf("gapUsual = %d, %t; want 100, true", usual, ok)
	}
}

func TestGapUsualNeedsTwoCountedBlocks(t *testing.T) {
	one := gapCounts{first: blockStart(gapEnd, 2)}
	one.blocks[2] = 100
	if usual, ok := gapUsual(one, gapEnd); ok {
		t.Errorf("gapUsual = %d, true with one counted block, want false", usual)
	}

	two := gapCounts{first: blockStart(gapEnd, 3)}
	two.blocks[2], two.blocks[3] = 100, 100
	if usual, ok := gapUsual(two, gapEnd); !ok || usual != 100 {
		t.Errorf("gapUsual = %d, %t with two counted blocks; want 100, true", usual, ok)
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
		{"a usual day under 20", func(*gapCounts) {}, 19, false},
		{"exactly a fifth", func(c *gapCounts) { c.blocks[0], c.blocks[1] = 20, 20 }, 100, true},
		{"over a fifth today", func(c *gapCounts) { c.blocks[0] = 21 }, 100, false},
		{"over a fifth yesterday", func(c *gapCounts) { c.blocks[1] = 21 }, 100, false},
		{"over a fifth of a week ago", func(c *gapCounts) { c.blocks[7] = 14 }, 100, false},
		{"over a fifth of a week and a day ago", func(c *gapCounts) { c.blocks[8] = 14 }, 100, false},
		{"a fifth of the week before", func(c *gapCounts) { c.blocks[7], c.blocks[8] = 15, 15 }, 100, true},
		{"none, as the week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 0, 0, 0, 0 }, 100, false},
		{"none, after 4 a day the week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 0, 0, 4, 4 }, 100, false},
		{"none, after 5 a day the week before", func(c *gapCounts) { c.blocks[0], c.blocks[1], c.blocks[7], c.blocks[8] = 0, 0, 5, 5 }, 100, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			counts := quiet()
			c.edit(&counts)
			if got := isGap(counts, gapEnd, c.usual); got != c.want {
				t.Errorf("isGap = %t, want %t", got, c.want)
			}
		})
	}
}

func TestIsGapSkipsTheWeekBeforeWhenItDoesNotCount(t *testing.T) {
	// The project's first events were 7 days ago, so blocks 7 and 8, which
	// hold none, start before them.
	c := gapCounts{first: blockStart(gapEnd, 6)}
	for k := 2; k <= 6; k++ {
		c.blocks[k] = 100
	}
	c.blocks[0], c.blocks[1] = 3, 3
	if !isGap(c, gapEnd, 100) {
		t.Error("isGap = false, want true: blocks 7 and 8 don't count")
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
