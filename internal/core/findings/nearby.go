package findings

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

const (
	// nearbyBefore is how long before the window a note may start and still be near it.
	nearbyBefore = 24 * time.Hour
	// maxNearby is how many notes an answer lists.
	maxNearby = 20
	// titleLength is how many characters of a note's first line its title keeps.
	titleLength = 100
)

// noteReader reads a project's notes. It is *annotations.Service, but in tests.
type noteReader interface {
	annotations.Lister
	Get(ctx context.Context, projectID, id string) (*annotationsv1.Annotation, error)
	PugNotesByKey(ctx context.Context, projectID string, origin annotationsv1.Origin, keys []string) (map[string][]annotations.KeyedNote, error)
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

// notesNear returns the notes near w, the nearest to its start first.
func notesNear(notes []*annotationsv1.Annotation, w insights.TimeWindow) []*annotationsv1.Annotation {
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
	return near
}

// listable returns the at most maxNearby of near that an answer lists, in the same order. Pug can
// write 20 notes a day from traffic sources alone, so its notes get only the places that people's
// leave.
func listable(near []*annotationsv1.Annotation) []*annotationsv1.Annotation {
	people := 0
	for _, n := range near {
		if n.GetOrigin() == annotationsv1.Origin_ORIGIN_PERSON {
			people++
		}
	}
	places := map[bool]int{true: maxNearby, false: maxNearby - people} // by whether a person wrote the note
	var listed []*annotationsv1.Annotation
	for _, n := range near {
		if person := n.GetOrigin() == annotationsv1.Origin_ORIGIN_PERSON; places[person] > 0 {
			places[person]--
			listed = append(listed, n)
		}
	}
	return listed
}

// nearby returns every note near w, for a finding's hypotheses, and those of them that the finding
// lists, both the nearest to w's start first.
func nearby(notes []*annotationsv1.Annotation, w insights.TimeWindow) (all, listed []*findingsv1.NearbyNote) {
	near := notesNear(notes, w)
	for _, n := range near {
		all = append(all, nearbyNote(n, w))
	}
	for _, n := range listable(near) {
		listed = append(listed, nearbyNote(n, w))
	}
	return all, listed
}

func nearbyNote(n *annotationsv1.Annotation, w insights.TimeWindow) *findingsv1.NearbyNote {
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
	return b.Build()
}

// title returns a person's note's first line, cut at titleLength characters, or the fixed title
// of a note pug wrote.
func title(n *annotationsv1.Annotation) string {
	if n.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON {
		// Its text quotes what visitors sent. shared.annotations.v1 returns that in fields of its own.
		return annotations.PugTitle(n.GetOrigin())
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
// a gap. A milestone, a page launch or new content doesn't: a project that grows has them in most of
// its weeks. Nor does a cookieless shift: it lasts, so the weeks either side of its note differ as
// much as the note's own. A new version says nothing about the traffic.
func marksWeek(n *annotationsv1.Annotation) bool {
	switch n.GetOrigin() {
	case annotationsv1.Origin_ORIGIN_BURST, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:
		return true
	case annotationsv1.Origin_ORIGIN_MILESTONE, annotationsv1.Origin_ORIGIN_PAGE_LAUNCH,
		annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH, annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT,
		annotationsv1.Origin_ORIGIN_RELEASE:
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

// minFallWindow is the shortest window of which pug's note of a fall says that few came: a day, which has 23 hours when the
// clocks go forward. While it lasts, a night hour with nobody can still be as usual.
const minFallWindow = 23 * time.Hour

// fallNoted reports whether pug noted that the project's visitors stayed far below usual in w. The note has to cover half of
// it: it starts up to two hours before they fell, so one that starts later in w leaves most of its visitors before it.
func fallNoted(notes []*annotationsv1.Annotation, w insights.TimeWindow) bool {
	long := w.To.Sub(w.From)
	return long >= minFallWindow && slices.ContainsFunc(notes, func(n *annotationsv1.Annotation) bool {
		return n.GetOrigin() == annotationsv1.Origin_ORIGIN_TRAFFIC_GAP && 2*covered(n, w) >= long
	})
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
