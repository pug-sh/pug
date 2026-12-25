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
	var referred int64
	for _, b := range bursts {
		if !b.Span.End.Before(surge.Start) && b.Span.Start.Before(surge.End) {
			referred += b.Referred
		}
	}
	return referred > 0 && 2*referred >= visitors
}
