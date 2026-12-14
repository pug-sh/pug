package verify

import (
	"testing"
	"time"
)

// A wait reads hosted at most every 15 s. Hosted completes erasures on a pass every few minutes,
// so reading faster would only add calls through Cloudflare. A short timeout still reads often,
// which keeps the tests fast.
func TestPollInterval(t *testing.T) {
	for _, tc := range []struct{ timeout, want time.Duration }{
		{20 * time.Minute, 15 * time.Second},
		{2 * time.Minute, 6 * time.Second},
		{300 * time.Millisecond, 15 * time.Millisecond},
		{100 * time.Millisecond, 10 * time.Millisecond},
	} {
		if got := pollInterval(tc.timeout); got != tc.want {
			t.Errorf("pollInterval(%s) = %s, want %s", tc.timeout, got, tc.want)
		}
	}
}
