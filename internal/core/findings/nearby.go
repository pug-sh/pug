package findings

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

const (
	// nearbyBefore is how long before the window a note may start and still be near it.
	nearbyBefore = 24 * time.Hour
	// maxNearby is how many notes a finding lists.
	maxNearby = 20
	// titleLength is how many characters of a note's first line its title keeps.
	titleLength = 100
	// notePageSize is how many notes a read of them asks for at once.
	notePageSize = 500
)

// noteLister lists a project's notes. It is *annotations.Service, but in tests.
type noteLister interface {
	List(ctx context.Context, projectID string, start, end time.Time, pageSize int32, pageToken string) ([]*annotationsv1.Annotation, string, error)
}

// listNotes returns every note of the project that overlaps span.
func listNotes(ctx context.Context, l noteLister, projectID string, span insights.TimeWindow) ([]*annotationsv1.Annotation, error) {
	var all []*annotationsv1.Annotation
	token := ""
	for {
		notes, next, err := l.List(ctx, projectID, span.From, span.To, notePageSize, token)
		if err != nil {
			return nil, fmt.Errorf("list notes: %w", err)
		}
		all = append(all, notes...)
		if next == "" {
			return all, nil
		}
		token = next
	}
}

// noteSpan returns the instants a note covers, [from, to): from == to for a point, and open for a
// range that hasn't ended. A burst note's end is its last arrival, which it covers.
func noteSpan(n *annotationsv1.Annotation) (from, to time.Time, open bool) {
	from = n.GetStartTime().AsTime()
	switch {
	case n.GetOngoing():
		return from, time.Time{}, true
	case !n.HasEndTime():
		return from, from, false
	case n.GetOrigin() == annotationsv1.Origin_ORIGIN_BURST:
		return from, n.GetEndTime().AsTime().Add(time.Nanosecond), false
	default:
		return from, n.GetEndTime().AsTime(), false
	}
}

// isNearby reports whether a note starts up to nearbyBefore before w or overlaps it.
func isNearby(n *annotationsv1.Annotation, w insights.TimeWindow) bool {
	from, to, open := noteSpan(n)
	if !from.Before(w.To) {
		return false
	}
	return !from.Before(w.From.Add(-nearbyBefore)) || open || to.After(w.From)
}

// nearby returns every note near w, for a finding's hypotheses, and the at most maxNearby of them
// that the finding lists, both the nearest to w's start first. Pug can write 20 notes a day from
// traffic sources alone, so its notes are listed only in the places that people's leave.
func nearby(notes []*annotationsv1.Annotation, w insights.TimeWindow) (all, listed []*findingsv1.NearbyNote) {
	distance := func(n *annotationsv1.Annotation) time.Duration {
		d := n.GetStartTime().AsTime().Sub(w.From)
		return max(d, -d)
	}
	var near []*annotationsv1.Annotation
	for _, n := range notes {
		if isNearby(n, w) {
			near = append(near, n)
		}
	}
	slices.SortFunc(near, func(a, b *annotationsv1.Annotation) int {
		return cmp.Or(cmp.Compare(distance(a), distance(b)), cmp.Compare(a.GetId(), b.GetId()))
	})
	people := 0
	for _, n := range near {
		if n.GetOrigin() == annotationsv1.Origin_ORIGIN_PERSON {
			people++
		}
	}
	places := map[bool]int{true: maxNearby, false: maxNearby - people} // by whether a person wrote the note
	for _, n := range near {
		b := findingsv1.NearbyNote_builder{
			AnnotationId: proto.String(n.GetId()),
			Emoji:        proto.String(n.GetEmoji()),
			Title:        proto.String(title(n)),
			Category:     n.GetCategory().Enum(),
			StartTime:    n.GetStartTime(),
			Ongoing:      proto.Bool(n.GetOngoing()),
		}
		if !n.GetOngoing() && n.HasEndTime() {
			b.EndTime = n.GetEndTime()
		}
		if start := n.GetStartTime().AsTime(); start.Before(w.From) {
			b.BeforeWindow = durationpb.New(w.From.Sub(start))
		}
		note := b.Build()
		all = append(all, note)
		if person := n.GetOrigin() == annotationsv1.Origin_ORIGIN_PERSON; places[person] > 0 {
			places[person]--
			listed = append(listed, note)
		}
	}
	return all, listed
}

// pugTitles are the titles of the notes pug writes, by origin. Their text says what a pass saw,
// such as a referrer's domain, and findings show none of that.
var pugTitles = map[annotationsv1.Origin]string{
	annotationsv1.Origin_ORIGIN_BURST:            "Likely automated traffic",
	annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE:   "Traffic from one source",
	annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:      "Visitors far below usual",
	annotationsv1.Origin_ORIGIN_MILESTONE:        "A milestone",
	annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:      "A new page drew many visitors",
	annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT: "Cookieless share shifted",
}

// title returns a person's note's first line, cut at titleLength characters, or the fixed title
// of a note pug wrote.
func title(n *annotationsv1.Annotation) string {
	if n.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON {
		// Its text is what a pass saw, which API keys and assistants don't read.
		return pugTitles[n.GetOrigin()]
	}
	line, _, _ := strings.Cut(n.GetText(), "\n")
	line = strings.TrimSuffix(line, "\r")
	if r := []rune(line); len(r) > titleLength {
		return string(r[:titleLength])
	}
	return line
}

// marksWeek reports whether a note says its time was unusual, which leaves a week it covers out of
// the baseline: a person's incident note does, and a note pug wrote of a burst, a traffic source or
// a gap. A milestone or a page launch doesn't: a project that grows has them in most of its weeks.
// Nor does a cookieless shift: it lasts, so the weeks either side of its note differ as much as the
// note's own.
func marksWeek(n *annotationsv1.Annotation) bool {
	switch n.GetOrigin() {
	case annotationsv1.Origin_ORIGIN_BURST, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:
		return true
	case annotationsv1.Origin_ORIGIN_MILESTONE, annotationsv1.Origin_ORIGIN_PAGE_LAUNCH,
		annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT:
		return false
	case annotationsv1.Origin_ORIGIN_PERSON:
		return n.GetCategory() == commonannotationsv1.Category_CATEGORY_INCIDENT
	}
	return false
}

// markingNote returns the id of the note that marks a week (marksWeek) and covers at least a tenth
// of w, the one that covers most if several do, and "" if none does.
func markingNote(notes []*annotationsv1.Annotation, w insights.TimeWindow) string {
	best, most := "", time.Duration(0)
	for _, n := range notes {
		if !marksWeek(n) {
			continue
		}
		c := covered(n, w)
		if c*10 < w.To.Sub(w.From) || c == 0 {
			continue
		}
		if c > most || (c == most && n.GetId() < best) {
			best, most = n.GetId(), c
		}
	}
	return best
}

// covered returns how much of w a note covers.
func covered(n *annotationsv1.Annotation, w insights.TimeWindow) time.Duration {
	from, to, open := noteSpan(n)
	if open || to.After(w.To) {
		to = w.To
	}
	if from.Before(w.From) {
		from = w.From
	}
	if !to.After(from) {
		return 0
	}
	return to.Sub(from)
}
