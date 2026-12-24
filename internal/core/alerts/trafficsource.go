package alerts

import (
	"cmp"
	"slices"
	"time"
)

const (
	// sourceQuiet is how long ago a surge's note can have ended for people still
	// to be emailed about it.
	sourceQuiet = time.Hour
	// A project gets at most sourceMaxEmails about its surges in sourceWindow.
	sourceWindow    = 24 * time.Hour
	sourceMaxEmails = 2
	// usualDayPart is how much of the project's usual day a surge must have
	// brought: at least one part in usualDayPart.
	usualDayPart = 5
)

// sourceNote is a traffic source note that people may be emailed about.
type sourceNote struct {
	id, projectID string
	visitors      int64
	// The project's visitors in the usualDays before the surge, and false for
	// counted while the notes pass hasn't counted them.
	usualVisitors int64
	usualDays     float64
	counted       bool
	end, created  time.Time
}

// heardSource is a surge that people were emailed about.
type heardSource struct {
	id, projectID string
	visitors      int64 // by now
	queued        time.Time
}

// sourcesToEmail picks the notes worth an email: of a surge that is still going
// on, is big for its project, and isn't one of too many. held counts the ones
// that only the last rule leaves out.
func sourcesToEmail(notes []sourceNote, heard []heardSource, now time.Time) (send []sourceNote, held int) {
	// The biggest first, since a second one has to be bigger than the first.
	notes = slices.SortedStableFunc(slices.Values(notes), func(a, b sourceNote) int { return cmp.Compare(b.visitors, a.visitors) })
	heard = slices.Clone(heard)
	for _, n := range notes {
		big := n.counted && float64(n.visitors)*usualDayPart*n.usualDays >= float64(n.usualVisitors)
		if !big || now.Sub(n.end) > sourceQuiet {
			continue
		}
		// Who already has an email about it gets no other, but someone who began to
		// get alerts since does.
		if slices.ContainsFunc(heard, func(h heardSource) bool { return h.id == n.id }) {
			send = append(send, n)
			continue
		}
		// The window ends when the note was written. If it ended now, a surge that
		// was held back would get its email a day late.
		var others []heardSource
		for _, h := range heard {
			if h.projectID == n.projectID && h.queued.After(n.created.Add(-sourceWindow)) {
				others = append(others, h)
			}
		}
		if len(others) >= sourceMaxEmails || len(others) > 0 && n.visitors <= others[0].visitors {
			held++
			continue
		}
		send = append(send, n)
		heard = append(heard, heardSource{id: n.id, projectID: n.projectID, visitors: n.visitors, queued: now})
	}
	return send, held
}
