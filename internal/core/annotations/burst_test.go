package annotations

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func sameSpan(a, b Span) bool { return a.Start.Equal(b.Start) && a.End.Equal(b.End) }

func TestBurstNotes(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	span := Span{Start: t0, End: t0.Add(2 * time.Minute)}
	d1 := annotationsv1.BurstDetails_builder{
		NewVisitorCount:       proto.Int64(180),
		PageViewCount:         proto.Int64(360),
		SetupPeakVisitorCount: proto.Int64(2),
		Browser:               proto.String("Firefox"),
	}.Build()
	newSince := t0.Add(-10 * time.Minute)
	id, _, err := f.svc.CreateBurstNote(ctx, f.project, "k1", "Likely automated", span, newSince, Live{}, d1)
	if err != nil {
		t.Fatalf("CreateBurstNote: %v", err)
	}

	live, err := f.svc.LiveBurstNote(ctx, f.project, "k1", t0.Add(time.Minute), t0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("LiveBurstNote: %v", err)
	}
	if live == nil || live.ID != id || !sameSpan(live.Span, span) || !live.NewSince.Equal(newSince) || !proto.Equal(live.Details, d1) {
		t.Fatalf("LiveBurstNote = %+v, want note %s over %v, new since %v, with the details given", live, id, span, newSince)
	}

	for _, c := range []struct {
		name                      string
		project, key              string
		endedAfter, newSinceAfter time.Time
	}{
		{"ended before endedAfter", f.project, "k1", t0.Add(3 * time.Minute), t0.Add(-time.Hour)},
		// The note started after newSinceAfter, but its window began before it.
		{"new since before newSinceAfter", f.project, "k1", t0.Add(time.Minute), newSince.Add(time.Second)},
		{"another key", f.project, "k2", t0.Add(time.Minute), t0.Add(-time.Hour)},
		{"another project", f.other, "k1", t0.Add(time.Minute), t0.Add(-time.Hour)},
	} {
		got, err := f.svc.LiveBurstNote(ctx, c.project, c.key, c.endedAfter, c.newSinceAfter)
		if err != nil || got != nil {
			t.Errorf("%s: LiveBurstNote = %+v, %v; want none", c.name, got, err)
		}
	}

	if err := f.svc.Delete(ctx, f.project, id, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	live, err = f.svc.LiveBurstNote(ctx, f.project, "k1", t0.Add(time.Minute), t0.Add(-time.Hour))
	if err != nil || live == nil || live.ID != id {
		t.Errorf("after Delete, LiveBurstNote = %+v, %v; want the dismissed note", live, err)
	}

	d2 := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(360)}.Build()
	grown := Span{Start: t0.Add(-time.Minute), End: t0.Add(5 * time.Minute)}
	if err := f.svc.ExtendBurstNote(ctx, f.project, id, "Likely automated, longer", grown, d2); err != nil {
		t.Fatalf("ExtendBurstNote: %v", err)
	}
	live, err = f.svc.LiveBurstNote(ctx, f.project, "k1", t0.Add(time.Minute), t0.Add(-time.Hour))
	if err != nil || live == nil || !sameSpan(live.Span, grown) || !proto.Equal(live.Details, d2) {
		t.Errorf("after ExtendBurstNote, LiveBurstNote = %+v, %v; want it over %v with the new details", live, err, grown)
	}
	notes, _, err := f.svc.List(ctx, f.project, t0.Add(-time.Hour), t0.Add(time.Hour), 0, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(notes) != 0 {
		t.Errorf("List after extending a dismissed note = %v, want none", ids(notes))
	}
	if err := f.svc.ExtendBurstNote(ctx, f.project, xid.New().String(), "x", grown, d2); !errors.Is(err, ErrNotFound) {
		t.Errorf("ExtendBurstNote of an unknown id = %v, want ErrNotFound", err)
	}

	spans, err := f.svc.BurstNoteSpans(ctx, f.project, []string{"k1", "k2"}, t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil {
		t.Fatalf("BurstNoteSpans: %v", err)
	}
	if len(spans) != 0 {
		t.Errorf("BurstNoteSpans while k1 is dismissed = %v, want none", spans)
	}
	span2 := Span{Start: t0.Add(10 * time.Minute), End: t0.Add(12 * time.Minute)}
	if _, _, err := f.svc.CreateBurstNote(ctx, f.project, "k2", "Likely automated", span2, span2.Start, Live{}, d1); err != nil {
		t.Fatalf("CreateBurstNote k2: %v", err)
	}
	outside := Span{Start: t0.Add(3 * time.Hour), End: t0.Add(4 * time.Hour)}
	if _, _, err := f.svc.CreateBurstNote(ctx, f.project, "k2", "Likely automated", outside, outside.Start, Live{EndedAfter: outside.Start}, d1); err != nil {
		t.Fatalf("CreateBurstNote k2 outside the window: %v", err)
	}
	spans, err = f.svc.BurstNoteSpans(ctx, f.project, []string{"k1", "k2"}, t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil {
		t.Fatalf("BurstNoteSpans: %v", err)
	}
	if len(spans) != 1 || len(spans["k2"]) != 1 || !sameSpan(spans["k2"][0], span2) {
		t.Errorf("BurstNoteSpans = %v, want only k2's span %v", spans, span2)
	}

	if _, _, err := f.svc.CreateBurstNote(ctx, xid.New().String(), "k1", "x", span, span.Start, Live{}, d1); !errors.Is(err, ErrUnknownProject) {
		t.Errorf("CreateBurstNote in a project with no row = %v, want ErrUnknownProject", err)
	}
}

func TestBurstVisitors(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	// write notes a burst of n new visitors from the minute from after t0 to the
	// minute to, and returns its id and what BurstVisitors gives for it.
	write := func(project, key string, n int64, from, to int) (string, BurstVisitors) {
		t.Helper()
		span := Span{Start: t0.Add(time.Duration(from) * time.Minute), End: t0.Add(time.Duration(to) * time.Minute)}
		d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(n), PageViewCount: proto.Int64(2 * n), ReferredVisitorCount: proto.Int64(n / 2)}.Build()
		id, _, err := f.svc.CreateBurstNote(ctx, project, key, "Likely automated", span, span.Start, Live{EndedAfter: span.Start}, d)
		if err != nil {
			t.Fatalf("CreateBurstNote: %v", err)
		}
		return id, BurstVisitors{Span: span, Count: n, Referred: n / 2}
	}
	write(f.project, "k1", 70, -30, -1) // ended before t0
	_, first := write(f.project, "k2", 80, -30, 0)
	_, second := write(f.project, "k1", 90, 10, 20)
	dismissed, _ := write(f.project, "k3", 100, 10, 20)
	_, third := write(f.other, "k1", 110, 5, 6)
	if err := f.svc.Delete(ctx, f.project, dismissed, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	got, err := f.svc.BurstVisitors(ctx, t0)
	if err != nil {
		t.Fatalf("BurstVisitors: %v", err)
	}
	want := map[string][]BurstVisitors{f.project: {first, second}, f.other: {third}}
	same := func(a, b BurstVisitors) bool {
		return a.Count == b.Count && a.Referred == b.Referred && sameSpan(a.Span, b.Span)
	}
	if len(got) != len(want) || !slices.EqualFunc(got[f.project], want[f.project], same) || !slices.EqualFunc(got[f.other], want[f.other], same) {
		t.Errorf("BurstVisitors = %v, want %v", got, want)
	}

	if _, err := f.pg.Exec(ctx, `update annotations set burst = '{"newVisitorCount": "many"}' where project_id = $1`, f.other); err != nil {
		t.Fatal(err)
	}
	if got, err := f.svc.BurstVisitors(ctx, t0); err == nil {
		t.Errorf("BurstVisitors = %v, want an error about the note it can't read", got)
	}
	if one, err := f.svc.ProjectBurstVisitors(ctx, f.project, t0); err != nil || !slices.EqualFunc(one, want[f.project], same) {
		t.Errorf("ProjectBurstVisitors = %v, %v, want %v", one, err, want[f.project])
	}
}

// TestBurstNoteSpansAtMostADay pins the check List's lower bound relies on: a
// note can span 24 hours and not a microsecond more, as written or extended.
func TestBurstNoteSpansAtMostADay(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build()
	day := Span{Start: t0, End: t0.Add(24 * time.Hour)}
	id, _, err := f.svc.CreateBurstNote(ctx, f.project, "k1", "Likely automated", day, t0, Live{}, d)
	if err != nil {
		t.Fatalf("CreateBurstNote over exactly 24 hours: %v", err)
	}
	longer := Span{Start: t0, End: day.End.Add(time.Microsecond)}
	if _, _, err := f.svc.CreateBurstNote(ctx, f.project, "k2", "Likely automated", longer, t0, Live{}, d); err == nil {
		t.Error("CreateBurstNote over 24 hours and a microsecond succeeded, want an error")
	}
	if err := f.svc.ExtendBurstNote(ctx, f.project, id, "Likely automated", longer, d); err == nil {
		t.Error("ExtendBurstNote past 24 hours succeeded, want an error")
	}
}

// TestBurstNoteCategory pins what every burst note is filed as: Traffic, with
// a robot face, as written and as extended.
func TestBurstNoteCategory(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.burst(t, f.project, "k1", Span{Start: t0, End: t0.Add(time.Minute)})
	check := func(when string) {
		t.Helper()
		a := f.listOne(t, t0)
		if a.GetCategory() != commonannotationsv1.Category_CATEGORY_TRAFFIC || a.GetEmoji() != string(rune(0x1F916)) {
			t.Errorf("%s: category %v, emoji %q; want CATEGORY_TRAFFIC, U+1F916", when, a.GetCategory(), a.GetEmoji())
		}
	}
	check("as written")
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(120)}.Build()
	if err := f.svc.ExtendBurstNote(ctx, f.project, id, "Likely automated, longer", Span{Start: t0, End: t0.Add(2 * time.Minute)}, d); err != nil {
		t.Fatalf("ExtendBurstNote: %v", err)
	}
	check("extended")
}

func TestBurstExtensionChangesEtag(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	id := f.burst(t, f.project, "k1", Span{Start: t0, End: t0.Add(2 * time.Minute)})
	before := f.find(t, id, t0.Add(-time.Hour), t0.Add(time.Hour)).GetEtag()
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(90)}.Build()
	if err := f.svc.ExtendBurstNote(ctx, f.project, id, "k1", Span{Start: t0, End: t0.Add(5 * time.Minute)}, d); err != nil {
		t.Fatalf("ExtendBurstNote: %v", err)
	}
	if err := f.svc.Delete(ctx, f.project, id, before); !errors.Is(err, ErrChanged) {
		t.Errorf("Delete with the etag from before the extension = %v, want ErrChanged", err)
	}
	after := f.find(t, id, t0.Add(-time.Hour), t0.Add(time.Hour)).GetEtag()
	if err := f.svc.Delete(ctx, f.project, id, after); err != nil {
		t.Errorf("Delete with the etag after the extension = %v, want the note deleted", err)
	}
}

// A pass that found no live note writes none when one appeared since: it gets
// that note back, to extend it.
func TestCreateBurstNoteReturnsALiveNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build()
	span := Span{Start: t0, End: t0.Add(2 * time.Minute)}
	live := Live{EndedAfter: t0.Add(-30 * time.Minute), NewSinceAfter: t0.Add(-24 * time.Hour)}
	id, found, err := f.svc.CreateBurstNote(ctx, f.project, "k1", "Likely automated", span, t0, live, d)
	if err != nil || id == "" || found != nil {
		t.Fatalf("first CreateBurstNote = %q, %v, %v, want a new note", id, found, err)
	}
	later := Span{Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)}
	id2, found, err := f.svc.CreateBurstNote(ctx, f.project, "k1", "Likely automated", later, later.Start, live, d)
	if err != nil || id2 != "" || found == nil || found.ID != id {
		t.Fatalf("second CreateBurstNote = %q, %+v, %v, want no new note and the live note %s", id2, found, err, id)
	}
	if n := countBurstNotes(t, f, "k1"); n != 1 {
		t.Errorf("k1 has %d notes, want 1", n)
	}
}

// Passes that race to note one setup write one note between them.
func TestConcurrentCreatesWriteOneNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 5, 12, 9, 0, 0, 0, time.UTC)
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build()
	span := Span{Start: t0, End: t0.Add(2 * time.Minute)}
	live := Live{EndedAfter: t0.Add(-30 * time.Minute), NewSinceAfter: t0.Add(-24 * time.Hour)}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 32)
	for range 32 {
		wg.Go(func() {
			<-start
			if _, _, err := f.svc.CreateBurstNote(ctx, f.project, "k1", "Likely automated", span, t0, live, d); err != nil {
				errs <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("CreateBurstNote: %v", err)
	}
	if n := countBurstNotes(t, f, "k1"); n != 1 {
		t.Errorf("k1 has %d notes, want 1", n)
	}
}

func countBurstNotes(t *testing.T, f *fixture, key string) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from annotations where project_id = $1 and setup_key = $2", f.project, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
