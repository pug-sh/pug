package recordings

import (
	"time"
)

// Kept is how long recordings are kept, on every deployment: retention drops a
// session day once it is this old.
const Kept = 30 * 24 * time.Hour

// SessionTables are the ClickHouse tables holding a recorded session's rows, each
// partitioned by the session's start day and keyed by (project_id, session_id).
var SessionTables = []string{"recording_chunks", "recording_sessions"}

// maxSearchDays bounds SessionSearchDays, so a session whose events claim to span
// months costs a few listings, not hundreds.
const maxSearchDays = 7

// SessionSearchDays are the UTC days a session's objects may be under, given only
// its events' first and last occur_time: its objects sit under the UTC day the
// session started, which the events don't hold. Upload takes a start up to 48
// hours old, so the days run from two before the first event's to the last
// event's, at most maxSearchDays of them.
func SessionSearchDays(first, last time.Time) []time.Time {
	from := utcDay(first).AddDate(0, 0, -2)
	to := utcDay(last)
	var out []time.Time
	for d := from; !d.After(to) && len(out) < maxSearchDays; d = d.AddDate(0, 0, 1) {
		out = append(out, d)
	}
	return out
}

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
