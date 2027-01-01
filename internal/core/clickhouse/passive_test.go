package clickhouse_test

import (
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/clickhouse"
)

// TestLastTime also pins what nothing can tell apart: an event stamped exactly at the epoch, as from a clock that was never
// set, reads as no event.
func TestLastTime(t *testing.T) {
	epoch, visit := time.UnixMilli(0), time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ found, want time.Time }{
		{epoch, time.Time{}},
		{epoch.Add(time.Millisecond), epoch.Add(time.Millisecond)},
		{epoch.Add(-time.Millisecond), epoch.Add(-time.Millisecond)},
		{visit, visit},
	} {
		if got := clickhouse.LastTime(tc.found); !got.Equal(tc.want) {
			t.Errorf("LastTime(%s) = %s, want %s", tc.found.UTC(), got.UTC(), tc.want.UTC())
		}
	}
}
