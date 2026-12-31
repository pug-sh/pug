package insights

import "time"

// maxAfterDates is how long after the dates a later step can count at most, whatever the time limit is. Dates span up to
// ten years, and placesExpr has room for 17.
const maxAfterDates = 7 * 365 * 24 * time.Hour

// conversionEnd is until when the events count that somebody needs to finish within limit, if they had to start before to.
// Whoever started in time has all of limit for the rest, so it is limit after to, but not past now. Without a limit, and
// for dates that go on until now, it is to.
func conversionEnd(to time.Time, limit time.Duration, now time.Time) time.Time {
	end := to.Add(min(limit, maxAfterDates))
	if end.After(now) {
		end = now
	}
	if end.Before(to) {
		return to
	}
	return end
}

// finalTime is when the last of those who started before to has had all of limit, or as much of it as conversionEnd
// counts, so that no more of them can finish. It is zero once that is over, and for dates that go on until now, whose
// counts rise anyway.
func finalTime(to time.Time, limit time.Duration, now time.Time) time.Time {
	final := to.Add(min(limit, maxAfterDates))
	if !to.Before(now.Add(-liveSlack)) || !final.After(now) {
		return time.Time{}
	}
	return final
}
