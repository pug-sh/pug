package recordings_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
)

// The S3 store is what the server, the crons and the workers hand around as a Store.
var _ recordings.Store = (*s3store.Store)(nil)

func TestChunkKeyTakesTheDayInUTC(t *testing.T) {
	// 01:00 on Dec 8 in India is still Dec 7 in UTC, and the key must say Dec 7.
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	got := recordings.ChunkKey(start, "proj1", "0193b1a2-0000-7000-8000-00000000000a", "0193b1a2-0000-7000-8000-00000000000b", 42)
	if got, want := got, "recordings/2026-12-07/proj1/0193b1a2-0000-7000-8000-00000000000a/0193b1a2-0000-7000-8000-00000000000b/42.gz"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Erasure deletes a session through s3store.SessionPrefix, so a key outside that
// folder would outlive the session's erasure.
func TestChunkKeyLiesInItsSessionFolder(t *testing.T) {
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	session, stream := "0193b1a2-0000-7000-8000-00000000000a", "0193b1a2-0000-7000-8000-00000000000b"
	folder, err := s3store.SessionPrefix(start, "proj1", session)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if key := recordings.ChunkKey(start, "proj1", session, stream, 0); !strings.HasPrefix(key, folder.String()) {
		t.Fatalf("key %q is outside %q", key, folder.String())
	}
}
