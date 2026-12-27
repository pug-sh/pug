package notes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// olderNow is when the passes that find the older notes run: days after the last of them.
var olderNow = at(20, 12, 5)

// olderNote writes a note of 40 visitors from domain over 08:00 to 20:00 UTC on March d as passes once did, with no word of
// how many next steps are usual in as much time, and returns its id. No event says any of them came.
func (f *fixture) olderNote(t *testing.T, project, domain string, d int) string {
	t.Helper()
	id, _, err := f.notes.WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID:  project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		GroupKey:   sourceKey(domain),
		EndedAfter: at(d, 8, 0),
		Span:       coreannotations.Span{Start: at(d, 8, 0), End: at(d, 20, 0)},
		Text:       "what an older pass wrote",
		Details: annotationsv1.TrafficSourceDetails_builder{
			ReferrerDomain:      proto.String(domain),
			VisitorCount:        proto.Int64(40),
			PeakDayVisitorCount: proto.Int64(40),
			DayCount:            proto.Int32(1),
			UsualDailyVisitors:  proto.Float64(0),
			LandingPage: annotationsv1.TrafficSourcePage_builder{
				Path: proto.String("/blog/launch"), PeakDayVisitorCount: proto.Int64(30),
			}.Build(),
			Outcome: annotationsv1.TrafficSourceOutcome_builder{
				VisitorCount: proto.Int64(40), NextStepVisitorCount: proto.Int64(4), PendingVisitorCount: proto.Int64(0),
				UsualVisitorCount: proto.Int64(500), UsualNextStepVisitorCount: proto.Int64(50),
			}.Build(),
		}.Build(),
		Emoji:    sourceEmoji,
		Category: commonannotationsv1.Category_CATEGORY_TRAFFIC,
	})
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	return id
}

// olderPass runs svc's pass at olderNow, and returns what it did with the older notes.
func olderPass(t *testing.T, svc *Service) Result {
	t.Helper()
	res, err := svc.Pass(t.Context(), olderNow)
	if err != nil {
		t.Fatal(err)
	}
	return res["older_traffic_source"]
}

// sameNote reports whether a note says what it said before, and is still dismissed or not.
func sameNote(before, after storedSource) bool {
	return after.text == before.text && after.deleted == before.deleted && proto.Equal(after.details, before.details)
}

// Each note gets the number of its own hours and the text that goes with it, both of one domain's too, where a pass that
// extends a note finds only the domain's last. All else stays as it was counted, by pug's rules for a next step even when
// the project has a goal by now.
func TestOlderNotesGetTheUsualNumber(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, stepping(p, "third", 28, at(3, 9, 0), time.Hour)...)  // in the 28 days before either note
	f.insert(t, stepping(p, "tenth", 56, at(10, 9, 0), time.Hour)...) // only before the second
	f.goal(t, p, "Contact", pageView("/contact"))
	f.olderNote(t, p, "news.example.com", 4)
	f.olderNote(t, p, "news.example.com", 12)
	before := f.sourceNotes(t, p)

	if res := olderPass(t, f.svc); res != (Result{}) {
		t.Errorf("switched off: result = %+v, want nothing done", res)
	}
	svc := f.on()
	if res, want := olderPass(t, svc), (Result{Candidates: 2, Extended: 2}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	got := f.sourceNotes(t, p)
	for i, want := range []struct {
		usual float64
		text  string
	}{
		{1, "40 visitors from news.example.com on Mar 4, usually none. 4 of them (10%) took a next step within a day, " +
			"on top of the usual 1 in that time. Top landing page: /blog/launch."},
		{3, "40 visitors from news.example.com on Mar 12, usually none. 4 of them (10%) took a next step within a day, " +
			"on top of the usual 3 in that time. Top landing page: /blog/launch."},
	} {
		details := proto.CloneOf(before[i].details)
		details.GetOutcome().SetUsualNextStepVisitorsInSpan(want.usual)
		if !proto.Equal(got[i].details, details) {
			t.Errorf("details = %v, want %v", got[i].details, details)
		}
		if got[i].text != want.text {
			t.Errorf("text = %q, want %q", got[i].text, want.text)
		}
		checkSpan(t, got[i], before[i].start, before[i].end)
	}

	if res := olderPass(t, svc); res != (Result{}) {
		t.Errorf("the next pass: result = %+v, want nothing left to do", res)
	}
}

// A look at a past day goes by that day's clock. It leaves the older notes to the passes, whose clock is right for them.
func TestLookLeavesOlderNotes(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.insert(t, stepping(p, "third", 28, at(3, 9, 0), time.Hour)...)
	f.olderNote(t, p, "news.example.com", 4)
	before, svc := f.oneSource(t, p), f.on()
	if err := svc.Look(t.Context(), Project{ID: p, Loc: time.UTC, Created: at(-39, 0, 0)}, olderNow); err != nil {
		t.Fatal(err)
	}
	if after := f.oneSource(t, p); !sameNote(before, after) {
		t.Errorf("a look made an older note say %q", after.text)
	}
	if res, want := olderPass(t, svc), (Result{Candidates: 1, Extended: 1}); res != want {
		t.Errorf("the pass after it: result = %+v, want %+v", res, want)
	}
}

func TestOlderNotesThatStay(t *testing.T) {
	f := newFixture(t)
	update := func(query string) func(project, id string) error {
		return func(project, id string) error {
			_, err := f.pg.Exec(t.Context(), query, project)
			return err
		}
	}
	cases := []struct {
		name    string
		tracked time.Time // the site's first page view
		change  func(project, id string) error
		written bool
	}{
		{"dismissed", at(1, 9, 0), func(project, id string) error { return f.notes.Delete(t.Context(), project, id, "") }, false},
		{"counts goals", at(1, 9, 0), update(`update annotations set details = jsonb_set(details #- '{outcome,nextStepVisitorCount}',
			'{outcome,goals}', '[{"goalId": "g", "visitorCount": "4"}]') where project_id = $1`), false},
		{"counts nothing", at(1, 9, 0), update("update annotations set details = details - 'outcome' where project_id = $1"), false},
		{"of a deleted project", at(1, 9, 0), update("update projects set deletion_time = now() where id = $1"), false},
		{"of a site with no such hours before it", at(3, 9, 0), nil, false},
		{"none of these", at(1, 9, 0), nil, true},
	}
	projects, before := make([]string, len(cases)), make([]storedSource, len(cases))
	for i, c := range cases {
		projects[i] = f.project(t, "")
		f.insert(t, visits(projects[i], "first", 1, c.tracked, time.Minute, "")...)
		id := f.olderNote(t, projects[i], "news.example.com", 4)
		if c.change != nil {
			if err := c.change(projects[i], id); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		before[i] = f.oneSource(t, projects[i])
	}
	if res, want := olderPass(t, f.on()), (Result{Candidates: 2, Extended: 1, Skipped: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	for i, c := range cases {
		if after := f.oneSource(t, projects[i]); sameNote(before[i], after) == c.written {
			t.Errorf("%s: the note = %+v, before %+v, want it written: %t", c.name, after, before[i], c.written)
		}
	}
}

// Somebody can dismiss a note while a pass counts for it.
func TestOlderNoteChangedSinceItWasReadStays(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	id := f.olderNote(t, p, "news.example.com", 4)
	older, err := f.notes.SourceNotesWithoutUsual(t.Context())
	if err != nil || len(older[p]) != 1 {
		t.Fatalf("SourceNotesWithoutUsual = %v, %v; want the note", older, err)
	}
	if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
		t.Fatal(err)
	}
	before := f.oneSource(t, p)
	var res Result
	if err := f.on().addUsual(t.Context(), reader{ch: f.ch.Conn, now: olderNow}, Project{ID: p, Loc: time.UTC}, older[p][0], &res); err != nil {
		t.Errorf("error = %v, want none", err)
	}
	if want := (Result{Skipped: 1}); res != want || !sameNote(before, f.oneSource(t, p)) {
		t.Errorf("result = %+v, want %+v, and the note as it was", res, want)
	}
}

// A rebuild fills the rollup a month at a time, so a pass that it began in can take a site for newer than it is.
func TestRebuildDuringAPassLeavesOlderNotes(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	f.olderNote(t, p, "news.example.com", 4)
	before := f.oneSource(t, p)
	svc := f.on()
	f.rebuildFirst(t, svc, fmt.Sprintf("ALTER TABLE %s DELETE WHERE bucket < toDateTime(%d) SETTINGS mutations_sync = 1",
		rollup30m.Table, at(2, 0, 0).Unix()), true)
	if res, want := olderPass(t, svc), (Result{Candidates: 1, Skipped: 1}); res != want || !sameNote(before, f.oneSource(t, p)) {
		t.Errorf("result = %+v, want %+v, and the note as it was", res, want)
	}
}

// Counting for a note takes two reads, so a pass stops after ten notes, whether the reads work or not.
func TestOlderNotesAPassGetsTo(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	for i := range 12 {
		f.olderNote(t, p, fmt.Sprintf("news%d.example.com", i), 4)
	}
	svc := f.on()
	logs := logsUntil(t, "", nil)
	f.passWithoutSteps(t, svc, olderNow)
	if n := strings.Count(logs.String(), "level=ERROR"); n != 10 {
		t.Errorf("the reads fail: %d error lines, want 10:\n%s", n, logs.String())
	}
	for _, want := range []Result{{Candidates: 12, Extended: 10}, {Candidates: 2, Extended: 2}, {}} {
		if res := olderPass(t, svc); res != want {
			t.Errorf("result = %+v, want %+v", res, want)
		}
	}
}

func TestOlderNotesStopAtTheDeadline(t *testing.T) {
	f := newFixture(t)
	p := f.sourceProject(t, "")
	for d := range 3 {
		f.olderNote(t, p, "news.example.com", 4+2*d)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logs := logsUntil(t, "an older note got its usual number", cancel)
	res, err := f.on().olderSources(ctx, []Project{{ID: p, Loc: time.UTC}}, olderNow)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the deadline's", err)
	}
	if want := (Result{Candidates: 3, Extended: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
		t.Errorf("%d error lines, want 1:\n%s", n, logs.String())
	}
}
