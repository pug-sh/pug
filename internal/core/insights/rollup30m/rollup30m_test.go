package rollup30m

import (
	"testing"
	"time"
)

func TestCeilSecond(t *testing.T) {
	for _, c := range []struct{ in, want time.Time }{
		{time.Date(2026, 12, 9, 23, 19, 59, 400_000_000, time.UTC), time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC)},
		{time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC), time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC)},
	} {
		if got := ceilSecond(c.in); !got.Equal(c.want) {
			t.Errorf("ceilSecond(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestUTCDateTime64(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	if got, want := utcDateTime64(time.Date(2026, 12, 10, 5, 30, 0, 0, ist)), "toDateTime64('2026-12-10 00:00:00', 3, 'UTC')"; got != want {
		t.Errorf("utcDateTime64 = %s, want %s", got, want)
	}
}
