package rollups

import "time"

const (
	// tolerance is how much earlier than a whole interval after the listing of
	// the last run that cleared anything a run may rebuild again. A daily CronJob
	// starts a few minutes either side of its hour, and one that starts a little
	// earlier than that run did would otherwise wait a whole extra day.
	tolerance = time.Hour

	// overdueAfter is how far past an interval a request may wait before the run
	// fails for it. One failed run leaves a request waiting at most the interval
	// plus a day and the rebuild; two in a row, or a job that keeps not rebuilding,
	// go past it (docs/architecture/rollup-erasure.md, section 2).
	overdueAfter = 48 * time.Hour
)

// waitingRequest is a completed erase request whose values no rebuild has cleared
// from the 30-minute rollups yet.
type waitingRequest struct {
	id          string
	completedAt time.Time
}

// due reports whether a run that listed at listedAt rebuilds, given the listing
// time of the last run that cleared anything, zero if none has.
func due(listedAt, last time.Time, interval time.Duration) bool {
	return last.IsZero() || !listedAt.Before(nextDue(last, interval))
}

// nextDue is the first listing time at which a run rebuilds again.
func nextDue(last time.Time, interval time.Duration) time.Time {
	return last.Add(interval - tolerance)
}

// overdue returns the requests of w, in order, that completed more than the
// interval and overdueAfter before listedAt.
func overdue(listedAt time.Time, w []waitingRequest, interval time.Duration) []waitingRequest {
	cut := listedAt.Add(-interval - overdueAfter)
	var late []waitingRequest
	for _, r := range w {
		if r.completedAt.Before(cut) {
			late = append(late, r)
		}
	}
	return late
}
