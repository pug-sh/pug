package lastknown

import "time"

// SetInsertWait changes how long Backfill waits for the inserts that run as it
// starts, and returns what puts it back.
func SetInsertWait(d time.Duration) (restore func()) {
	was := insertWait
	insertWait = d
	return func() { insertWait = was }
}

// SetErasureMargin changes how long before migration 022 the erasures start that
// Backfill goes by, and returns what puts it back.
func SetErasureMargin(d time.Duration) (restore func()) {
	was := erasureMargin
	erasureMargin = d
	return func() { erasureMargin = was }
}

// ErasedBy is erasedBy.
var ErasedBy = erasedBy
