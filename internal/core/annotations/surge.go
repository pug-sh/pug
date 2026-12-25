package annotations

import (
	"time"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

const (
	// usualDayPart is how much of its project's usual day a big surge brings: at
	// least one part in usualDayPart.
	usualDayPart = 5
	// A note's usual visitors came in the usualHistory before its surge, or since
	// the project was created, but never count as less than a day's.
	usualHistory = 28 * 24 * time.Hour
)

// BigSurge reports whether visitors is enough of a project's usual day to email
// its people about: all those of the surge from began that d's note is about, or
// of a part of it. It is false while the notes pass hasn't counted a usual day.
func BigSurge(visitors int64, d *annotationsv1.TrafficSourceDetails, began, projectCreated time.Time) bool {
	usual := d.GetOutcome()
	days := min(max(began.Sub(projectCreated), 24*time.Hour), usualHistory).Hours() / 24
	return usual.HasUsualVisitorCount() && float64(visitors)*usualDayPart*days >= float64(usual.GetUsualVisitorCount())
}

// MostlyAutomated reports whether at least half of a surge's visitors look
// automated: as many as came with a referrer in the project's bursts over the
// same time. A burst's note doesn't tell which referrer.
func MostlyAutomated(visitors int64, surge Span, bursts []BurstVisitors) bool {
	_, referred := inBursts(surge, bursts)
	return atLeastHalf(referred, visitors)
}

// MostlyAutomatedPage is the same for a new page and its note's span. A burst's
// note doesn't tell the pages either, so any of its visitors may be the page's.
func MostlyAutomatedPage(visitors int64, during Span, bursts []BurstVisitors) bool {
	all, _ := inBursts(during, bursts)
	return atLeastHalf(all, visitors)
}

func atLeastHalf(automated, visitors int64) bool { return automated > 0 && 2*automated >= visitors }

// inBursts returns how many visitors came in the bursts that reach into during,
// and how many of them with a referrer.
func inBursts(during Span, bursts []BurstVisitors) (all, referred int64) {
	for _, b := range bursts {
		// A burst ends when its last visitor came.
		if !b.Span.End.Before(during.Start) && b.Span.Start.Before(during.End) {
			all += b.Count
			referred += b.Referred
		}
	}
	return all, referred
}
