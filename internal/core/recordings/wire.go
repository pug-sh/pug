package recordings

import "math"

// WireCount is n as the API's int32 counts carry it: saturated at the int32
// range rather than wrapped, and never negative.
func WireCount(n int64) int32 {
	return int32(min(max(n, 0), math.MaxInt32))
}
