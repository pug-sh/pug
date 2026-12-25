package findings

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

// fakeNotes answers List from notes, two at a time, and keeps the span it was asked for.
type fakeNotes struct {
	notes []*annotationsv1.Annotation
	err   error // List's

	keyed    map[string][]annotations.KeyedNote // what PugNotesByKey finds, by key
	keyedErr error

	mu         sync.Mutex
	start, end time.Time
}

func (f *fakeNotes) List(_ context.Context, _ string, start, end time.Time, _ int32, pageToken string) ([]*annotationsv1.Annotation, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.start, f.end = start, end
	if f.err != nil {
		return nil, "", f.err
	}
	from := 0
	if pageToken != "" {
		var err error
		if from, err = strconv.Atoi(pageToken); err != nil {
			return nil, "", err
		}
	}
	to := min(from+2, len(f.notes))
	next := ""
	if to < len(f.notes) {
		next = strconv.Itoa(to)
	}
	return f.notes[from:to], next, nil
}

func (f *fakeNotes) Get(_ context.Context, _, id string) (*annotationsv1.Annotation, error) {
	for _, n := range f.notes {
		if n.GetId() == id {
			return n, nil
		}
	}
	return nil, annotations.ErrNotFound
}

func (f *fakeNotes) PugNotesByKey(_ context.Context, _ string, origin annotationsv1.Origin, keys []string) (map[string][]annotations.KeyedNote, error) {
	if origin != annotationsv1.Origin_ORIGIN_RELEASE {
		return nil, fmt.Errorf("asked for %s notes", origin)
	}
	out := make(map[string][]annotations.KeyedNote)
	for _, key := range keys {
		if notes, ok := f.keyed[key]; ok {
			out[key] = notes
		}
	}
	return out, f.keyedErr
}

// note is a person's note: a point when end is zero, otherwise a range.
func note(id string, category commonannotationsv1.Category, text string, start, end time.Time) *annotationsv1.Annotation {
	b := annotationsv1.Annotation_builder{
		Id:        proto.String(id),
		Text:      proto.String(text),
		Category:  category.Enum(),
		Origin:    annotationsv1.Origin_ORIGIN_PERSON.Enum(),
		StartTime: timestamppb.New(start),
	}
	if !end.IsZero() {
		b.EndTime = timestamppb.New(end)
	}
	return b.Build()
}

func ongoing(id string, category commonannotationsv1.Category, start time.Time) *annotationsv1.Annotation {
	n := note(id, category, id, start, time.Time{})
	n.SetOngoing(true)
	return n
}

// burstNote is a note the burst pass wrote, with what it saw. Its end is its last arrival,
// inclusive.
func burstNote(id string, start, end time.Time) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{
		Id:        proto.String(id),
		Text:      proto.String("Likely automated: 412 new visitors in 30 minutes from one setup (Windows, Chrome 120, 800x600), none with a referrer, about 1 page each, on shop.example"),
		Category:  commonannotationsv1.Category_CATEGORY_TRAFFIC.Enum(),
		Origin:    annotationsv1.Origin_ORIGIN_BURST.Enum(),
		StartTime: timestamppb.New(start),
		EndTime:   timestamppb.New(end),
		Burst:     annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(40), Hostname: proto.String("shop.example")}.Build(),
	}.Build()
}

func ids(notes []*findingsv1.NearbyNote) []string {
	var out []string
	for _, n := range notes {
		out = append(out, n.GetAnnotationId())
	}
	return out
}

// rocket is the emoji of a release.
const rocket = "\U0001F680"

func TestNearby(t *testing.T) {
	window := insights.TimeWindow{From: noon, To: noon.Add(time.Hour)}
	release := note("release", commonannotationsv1.Category_CATEGORY_RELEASE, "iOS 2.4.0\nPhased rollout to 10%", noon.Add(-40*time.Minute), time.Time{})
	release.SetEmoji(rocket)
	notes := []*annotationsv1.Annotation{
		ongoing("outage", commonannotationsv1.Category_CATEGORY_INCIDENT, noon.AddDate(0, -1, 0)),
		note("yesterday", commonannotationsv1.Category_CATEGORY_OTHER, "too early", noon.Add(-25*time.Hour), time.Time{}),
		note("ended", commonannotationsv1.Category_CATEGORY_CAMPAIGN, "over before", noon.Add(-30*time.Hour), noon.Add(-2*time.Hour)),
		burstNote("burst", noon.Add(-15*time.Minute), noon.Add(-5*time.Minute)),
		release,
		note("campaign", commonannotationsv1.Category_CATEGORY_CAMPAIGN, strings.Repeat("a", 150), noon.Add(10*time.Minute), noon.Add(40*time.Minute)),
		note("after", commonannotationsv1.Category_CATEGORY_OTHER, "after the window", noon.Add(time.Hour), time.Time{}),
	}

	got, _ := nearby(notes, window)
	if want := []string{"campaign", "burst", "release", "outage"}; !slices.Equal(ids(got), want) {
		t.Fatalf("nearby %v, want %v", ids(got), want)
	}
	campaign, burst, rel, outage := got[0], got[1], got[2], got[3]
	if campaign.HasBeforeWindow() || campaign.GetTitle() != strings.Repeat("a", 100) || !campaign.GetEndTime().AsTime().Equal(noon.Add(40*time.Minute)) {
		t.Errorf("campaign = %v", campaign)
	}
	if rel.GetBeforeWindow().AsDuration() != 40*time.Minute || rel.GetTitle() != "iOS 2.4.0" || rel.GetEmoji() != rocket ||
		rel.GetCategory() != commonannotationsv1.Category_CATEGORY_RELEASE || !rel.GetStartTime().AsTime().Equal(noon.Add(-40*time.Minute)) || rel.HasEndTime() {
		t.Errorf("release = %v", rel)
	}
	if !outage.GetOngoing() || outage.HasEndTime() || outage.GetBeforeWindow().AsDuration() != noon.Sub(noon.AddDate(0, -1, 0)) {
		t.Errorf("outage = %v", outage)
	}
	// A burst reaches API keys and assistants too, so it shows only what any note shows.
	// Its text is what the pass saw, so its title is a fixed one.
	if burst.GetTitle() != "Likely automated traffic" || burst.GetCategory() != commonannotationsv1.Category_CATEGORY_TRAFFIC ||
		strings.Contains(fmt.Sprint(burst), "shop.example") || strings.Contains(fmt.Sprint(burst), "412") || strings.Contains(fmt.Sprint(burst), "Chrome") {
		t.Errorf("burst = %v", burst)
	}
}

// nearby keeps every note, nearest first: Explain shows 20, and the hypotheses read them all.
func TestNearby_AllNearestFirst(t *testing.T) {
	var notes []*annotationsv1.Annotation
	for i := range 25 {
		notes = append(notes, note(fmt.Sprintf("n%02d", 24-i), commonannotationsv1.Category_CATEGORY_OTHER, "x", noon.Add(time.Duration(24-i)*time.Minute), time.Time{}))
	}
	got, _ := nearby(notes, insights.TimeWindow{From: noon, To: noon.Add(time.Hour)})
	if len(got) != 25 || got[0].GetAnnotationId() != "n00" || got[24].GetAnnotationId() != "n24" {
		t.Errorf("nearby %v, want n00 to n24", ids(got))
	}
}

func TestExplain_ShowsAtMost20Nearby(t *testing.T) {
	notes := &fakeNotes{}
	for i := range 25 {
		notes.notes = append(notes.notes, note(fmt.Sprintf("n%02d", i), commonannotationsv1.Category_CATEGORY_OTHER, "x", noon.Add(time.Duration(i)*time.Minute), time.Time{}))
	}
	f := &fakeCounter{counts: []int64{1000, 1000, 1000, 1000, 1000}, total: value("", 1000, 1000), newest: longAgo.Add(-time.Minute)}
	got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
	if err != nil {
		t.Fatal(err)
	}
	if n := got.GetNearby(); len(n) != 20 || n[0].GetAnnotationId() != "n00" || n[19].GetAnnotationId() != "n19" {
		t.Errorf("nearby %v, want n00 to n19", ids(n))
	}
}

func TestNotesLeaveWeeksOut(t *testing.T) {
	day := insights.TimeWindow{From: noon.Truncate(24 * time.Hour), To: noon.Truncate(24*time.Hour).AddDate(0, 0, 1)}
	weekOf := func(i int) time.Time { return day.From.AddDate(0, 0, -7*i) } // week i's 00:00
	incident := commonannotationsv1.Category_CATEGORY_INCIDENT
	// Week 2 is odd, so the unusual rule leaves it out when it runs.
	counts := []int64{1000, 100, 1000, 1000}
	for _, tc := range []struct {
		name  string
		notes []*annotationsv1.Annotation
		want  []findingsv1.Exclusion // weeks 1 to 4
		ids   []string
	}{
		{
			name:  "an incident over 3 hours of week 1, before the unusual rule",
			notes: []*annotationsv1.Annotation{note("down", incident, "API down", weekOf(1).Add(9*time.Hour), weekOf(1).Add(12*time.Hour))},
			want:  []findingsv1.Exclusion{findingsv1.Exclusion_EXCLUSION_NOTE, 0, 0, 0},
			ids:   []string{"down", "", "", ""},
		},
		{
			name:  "an incident over 1 hour of week 1",
			notes: []*annotationsv1.Annotation{note("blip", incident, "blip", weekOf(1).Add(9*time.Hour), weekOf(1).Add(10*time.Hour))},
			want:  []findingsv1.Exclusion{0, findingsv1.Exclusion_EXCLUSION_UNUSUAL, 0, 0},
			ids:   []string{"", "", "", ""},
		},
		{
			name:  "a burst over week 3",
			notes: []*annotationsv1.Annotation{burstNote("burst", weekOf(3).Add(12*time.Hour), weekOf(3).Add(15*time.Hour))},
			want:  []findingsv1.Exclusion{0, 0, findingsv1.Exclusion_EXCLUSION_NOTE, 0},
			ids:   []string{"", "", "burst", ""},
		},
		{
			name: "a release over all of week 1, and a point incident",
			notes: []*annotationsv1.Annotation{
				note("release", commonannotationsv1.Category_CATEGORY_RELEASE, "v2", weekOf(1), weekOf(1).AddDate(0, 0, 1)),
				note("point", incident, "spike", weekOf(1).Add(time.Hour), time.Time{}),
			},
			want: []findingsv1.Exclusion{0, findingsv1.Exclusion_EXCLUSION_UNUSUAL, 0, 0},
			ids:  []string{"", "", "", ""},
		},
		{
			name: "an ongoing incident from before week 4, and the larger of two over week 1",
			notes: []*annotationsv1.Annotation{
				ongoing("open", incident, weekOf(4).Add(-time.Hour)),
				note("small", incident, "small", weekOf(1).Add(2*time.Hour), weekOf(1).Add(5*time.Hour)),
				note("large", incident, "large", weekOf(1).Add(6*time.Hour), weekOf(1).Add(11*time.Hour)),
			},
			want: []findingsv1.Exclusion{findingsv1.Exclusion_EXCLUSION_NOTE, findingsv1.Exclusion_EXCLUSION_NOTE, findingsv1.Exclusion_EXCLUSION_NOTE, findingsv1.Exclusion_EXCLUSION_NOTE},
			ids:  []string{"open", "open", "open", "open"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := baselineWeeks(day, 4, time.UTC)
			leaveOut(ws, counts, time.Time{}, tc.notes)
			for i, w := range ws {
				if w.exclusion != tc.want[i] || w.annotationID != tc.ids[i] {
					t.Errorf("week %d: %v %q, want %v %q", i+1, w.exclusion, w.annotationID, tc.want[i], tc.ids[i])
				}
			}
		})
	}
}

func TestExplain_NamesNearbyNotes(t *testing.T) {
	f := &fakeCounter{
		counts: []int64{1000, 2000, 2100, 1900, 2000},
		total:  value("", 1000, 2000),
		newest: longAgo.Add(-time.Minute),
	}
	weekAgo := noon.AddDate(0, 0, -7)
	notes := &fakeNotes{notes: []*annotationsv1.Annotation{
		note("down", commonannotationsv1.Category_CATEGORY_INCIDENT, "API down", weekAgo, weekAgo.Add(time.Hour)),
		note("a", commonannotationsv1.Category_CATEGORY_OTHER, "a", noon.Add(-time.Hour), time.Time{}),
		note("b", commonannotationsv1.Category_CATEGORY_OTHER, "b", noon.Add(-2*time.Hour), time.Time{}),
		note("c", commonannotationsv1.Category_CATEGORY_OTHER, "c", noon.Add(-3*time.Hour), time.Time{}),
	}}
	got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b", "c"}; !slices.Equal(ids(got.GetNearby()), want) {
		t.Errorf("nearby %v, want %v, from every page", ids(got.GetNearby()), want)
	}
	if w := got.GetBaselineWindows()[0]; w.GetExclusion() != findingsv1.Exclusion_EXCLUSION_NOTE || w.GetAnnotationId() != "down" {
		t.Errorf("week 1 = %v, want left out for the incident", w)
	}
	if len(f.baseline) != 3 {
		t.Errorf("dimensions compared with %d weeks, want the 3 the incident left", len(f.baseline))
	}
	if want := noon.AddDate(0, 0, -28); !notes.start.Equal(want) || !notes.end.Equal(noon.Add(time.Hour)) {
		t.Errorf("listed notes over %v to %v, want %v to the window's end", notes.start, notes.end, want)
	}
}

// Pug can write 20 notes a day, all nearer than what a person noted the evening before. A person's
// note goes before any of pug's, and the ones kept are still in order of distance.
func TestExplain_KeepsPeoplesNotesBeforePugs(t *testing.T) {
	person := func(i int, before time.Duration) *annotationsv1.Annotation {
		return note(fmt.Sprintf("person%02d", i), commonannotationsv1.Category_CATEGORY_OTHER, "x", noon.Add(-before), time.Time{})
	}
	pug := func(i int, before time.Duration) *annotationsv1.Annotation {
		return pugNote(fmt.Sprintf("pug%02d", i), annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, noon.Add(-before), noon.Add(12*time.Hour))
	}
	for _, tc := range []struct {
		name        string
		people, pug int // how many are near, pug's all nearer than people's
		want        []string
	}{
		{"two of a person's farther than 20 of pug's", 2, 20, append(numbered("pug", 18), "person00", "person01")},
		{"all fit", 2, 18, append(numbered("pug", 18), "person00", "person01")},
		{"19 of people's leave pug one place", 19, 3, append(numbered("pug", 1), numbered("person", 19)...)},
		{"20 of people's leave pug none", 20, 3, numbered("person", 20)},
		{"more of people's than fit", 23, 3, numbered("person", 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notes := &fakeNotes{}
			for i := range tc.people {
				notes.notes = append(notes.notes, person(i, 5*time.Hour+time.Duration(i)*time.Minute))
			}
			for i := range tc.pug {
				notes.notes = append(notes.notes, pug(i, time.Duration(i+1)*time.Minute))
			}
			f := &fakeCounter{counts: []int64{1000, 1000, 1000, 1000, 1000}, total: value("", 1000, 1000), newest: longAgo.Add(-time.Minute)}
			got, err := (&Service{counts: f, notes: notes}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ids(got.GetNearby()), tc.want) {
				t.Errorf("nearby %v, want %v", ids(got.GetNearby()), tc.want)
			}
		})
	}
}

// numbered returns n ids: prefix00, prefix01 and on.
func numbered(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%02d", prefix, i)
	}
	return out
}

// pugNote is a note pug wrote of origin over [start, end), whose text names what the pass saw.
func pugNote(id string, origin annotationsv1.Origin, start, end time.Time) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{
		Id:        proto.String(id),
		Text:      proto.String("64 visitors from news.example.com"),
		Category:  commonannotationsv1.Category_CATEGORY_TRAFFIC.Enum(),
		Origin:    origin.Enum(),
		StartTime: timestamppb.New(start),
		EndTime:   timestamppb.New(end),
	}.Build()
}

// A finding never repeats what a pass saw, such as a referrer's domain: API keys and assistants read findings.
func TestEveryPugOriginHasAFixedTitle(t *testing.T) {
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	for value, name := range annotationsv1.Origin_name {
		origin := annotationsv1.Origin(value)
		if origin == annotationsv1.Origin_ORIGIN_UNSPECIFIED || origin == annotationsv1.Origin_ORIGIN_PERSON {
			continue
		}
		if got := title(pugNote("n", origin, t0, t0.Add(time.Hour))); got == "" || strings.Contains(got, "news.example.com") {
			t.Errorf("a %s note's title = %q; want a fixed one, without what pug saw", name, got)
		}
	}
}

// A burst, a traffic source and a gap are times when traffic wasn't as usual. A milestone, a page launch and new content
// are not: a project that grows would have one in most weeks, and lose them all. Nor is a cookieless shift, which lasts: the
// weeks either side of its note differ as much as the one the note is in. A new version says nothing about the traffic.
func TestPugNotesMarkUnusualWeeks(t *testing.T) {
	t0 := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	w := insights.TimeWindow{From: t0, To: t0.Add(10 * time.Hour)}
	marks := map[annotationsv1.Origin]bool{
		annotationsv1.Origin_ORIGIN_BURST:            true,
		annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE:   true,
		annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:      true,
		annotationsv1.Origin_ORIGIN_MILESTONE:        false,
		annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:      false,
		annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT: false,
		annotationsv1.Origin_ORIGIN_RELEASE:          false,
		annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:   false,
	}
	for value, name := range annotationsv1.Origin_name {
		origin := annotationsv1.Origin(value)
		if origin == annotationsv1.Origin_ORIGIN_UNSPECIFIED || origin == annotationsv1.Origin_ORIGIN_PERSON {
			continue
		}
		want, ok := marks[origin]
		if !ok {
			t.Errorf("no expectation for a %s note: say whether it leaves a week out", name)
			continue
		}
		// A tenth of the window is enough for a note that marks, and the whole of it isn't for one that doesn't.
		to := t0.Add(time.Hour)
		if !want {
			to = w.To
		}
		if got := markingNote([]*annotationsv1.Annotation{pugNote("n", origin, t0, to)}, w); (got == "n") != want {
			t.Errorf("markingNote of a %s note = %q, want it to mark the week: %v", name, got, want)
		}
	}
	person := note("person", commonannotationsv1.Category_CATEGORY_TRAFFIC, "Newsletter", w.From, w.To)
	if got := markingNote([]*annotationsv1.Annotation{person}, w); got != "" {
		t.Errorf("markingNote of a person's traffic note over the whole window = %q, want none", got)
	}
}

// Only a burst note's end is an arrival it covers; every other note pug writes ends exclusive.
func TestTrafficNoteSpansEndExclusive(t *testing.T) {
	t0 := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	gap := pugNote("gap", annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, t0, t0.Add(48*time.Hour))
	if _, to, open := noteSpan(gap); open || !to.Equal(t0.Add(48*time.Hour)) {
		t.Errorf("noteSpan of a gap note ends at %s (open %v), want %s", to, open, t0.Add(48*time.Hour))
	}
}
