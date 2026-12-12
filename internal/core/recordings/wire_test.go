package recordings

import (
	"math"
	"testing"
)

// A count past int32 saturates instead of wrapping negative on the wire.
func TestWireCountSaturates(t *testing.T) {
	for _, c := range []struct {
		in   int64
		want int32
	}{
		{0, 0},
		{42, 42},
		{math.MaxInt32, math.MaxInt32},
		{math.MaxInt32 + 1, math.MaxInt32},
		{math.MaxInt64, math.MaxInt32},
		{-1, 0},
	} {
		if got := WireCount(c.in); got != c.want {
			t.Errorf("WireCount(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}
