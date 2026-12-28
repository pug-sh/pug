package entitlement

import "testing"

// FreeRecordings may be 0, and then nothing else covers a free tier.
func TestRecordingsLimitFallsBackToTheFreeTier(t *testing.T) {
	for _, tc := range []struct{ own, free, want int64 }{
		{own: 0, free: 0, want: 0},
		{own: 0, free: 100, want: 100},
		{own: 20_000, free: 0, want: 20_000},
		{own: 20_000, free: 100, want: 20_000},
		{own: 1, free: 100, want: 1},
	} {
		got := recordingsLimit(tc.own, tc.free)
		if (got == nil) != (tc.want == 0) || got != nil && *got != tc.want {
			t.Errorf("recordingsLimit(%d, %d) = %v, want %d, or none for 0", tc.own, tc.free, got, tc.want)
		}
	}
}
