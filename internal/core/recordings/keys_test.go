package recordings_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

// The S3 store is what the server, the crons and the workers hand around as a Store.
var _ recordings.Store = (*s3store.Store)(nil)

func TestChunkKeyTakesTheDayInUTC(t *testing.T) {
	// 01:00 on Dec 8 in India is still Dec 7 in UTC, and the key must say Dec 7.
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	got := recordings.ChunkKey(start, "proj1", "0193b1a2-0000-7000-8000-00000000000a", "0193b1a2-0000-7000-8000-00000000000b", 42)
	require.Equal(t, "recordings/2026-12-07/proj1/0193b1a2-0000-7000-8000-00000000000a/0193b1a2-0000-7000-8000-00000000000b/42.gz", got)
}

func TestPrefixesNestUnderTheDay(t *testing.T) {
	day := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	require.Equal(t, "recordings/2026-12-07/", recordings.DayPrefix(day))
	require.Equal(t, "recordings/2026-12-07/proj1/", recordings.ProjectDayPrefix(day, "proj1"))
	require.Equal(t, "recordings/2026-12-07/proj1/s1/", recordings.SessionPrefix(day, "proj1", "s1"))
}
