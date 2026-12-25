package bursts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"github.com/sethvargo/go-envconfig"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// passNow is the moment most passes in these tests run at.
var passNow = time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)

type passFixture struct {
	pg      *pgxpool.Pool
	ch      *testutil.TestClickHouse
	notes   *coreannotations.Service
	svc     *Service
	project string
}

// newPassFixture seeds an org and a project, and a switched-on Service.
func newPassFixture(t *testing.T) *passFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres and ClickHouse")
	}
	pg := testutil.SetupPostgres(t).PgW
	ch := testutil.SetupClickHouse(t)
	org, project := xid.New().String(), xid.New().String()
	if _, err := pg.Exec(t.Context(), "insert into orgs (id, display_name) values ($1, 'org')", org); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(t.Context(), "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", project, org); err != nil {
		t.Fatal(err)
	}
	notes := coreannotations.NewService(pg)
	return &passFixture{pg: pg, ch: ch, notes: notes, svc: NewService(ch.Conn, notes, Config{Enabled: true}), project: project}
}

func (f *passFixture) insert(t *testing.T, events ...testutil.Event) {
	t.Helper()
	testutil.InsertEvents(t.Context(), t, f.ch.Conn, events...)
}

func (f *passFixture) pass(t *testing.T, at time.Time) PassResult {
	t.Helper()
	res, err := f.svc.Pass(t.Context(), at)
	if err != nil {
		t.Fatalf("Pass(%v): %v", at, err)
	}
	return res
}

type noteRow struct {
	id, text, setupKey string
	start, end         time.Time
	deleted            bool
	details            *annotationsv1.BurstDetails
}

// rows returns every annotations row of the project, deleted ones included.
func (f *passFixture) rows(t *testing.T) []noteRow {
	t.Helper()
	rs, err := f.pg.Query(t.Context(),
		"select id, text, coalesce(setup_key, ''), start_time, end_time, delete_time is not null, burst from annotations where project_id = $1 order by start_time, id",
		f.project)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []noteRow
	for rs.Next() {
		var (
			r     noteRow
			end   *time.Time
			burst []byte
		)
		if err := rs.Scan(&r.id, &r.text, &r.setupKey, &r.start, &end, &r.deleted, &burst); err != nil {
			t.Fatal(err)
		}
		if end != nil {
			r.end = *end
		}
		if burst != nil {
			r.details = &annotationsv1.BurstDetails{}
			if err := protojson.Unmarshal(burst, r.details); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// baseStart is the first half hour of the baseline of a pass at passNow.
var baseStart = passNow.Add(-window).Truncate(halfHour).Add(-baselineHalfHours * halfHour)

func TestBurstNotedOnceAcrossPasses(t *testing.T) {
	f := newPassFixture(t)
	f.insert(t, spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Fatalf("first pass = %+v, want Noted 1", res)
	}
	noted := f.rows(t)
	want := "Likely automated: 180 new visitors in 3 minutes from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 1 page each, on example.com"
	if len(noted) != 1 || noted[0].text != want {
		t.Fatalf("rows after the first pass = %+v, want one with text %q", noted, want)
	}
	for _, at := range []time.Time{passNow.Add(5 * time.Minute), passNow.Add(10 * time.Minute)} {
		if res := f.pass(t, at); res.Extended != 1 || res.Noted != 0 {
			t.Errorf("pass at %v = %+v, want Extended 1", at, res)
		}
		got := f.rows(t)
		if len(got) != 1 || got[0].id != noted[0].id || !got[0].start.Equal(noted[0].start) || !got[0].end.Equal(noted[0].end) || got[0].text != want {
			t.Errorf("rows after the pass at %v = %+v, want the first note unchanged: %+v", at, got, noted[0])
		}
	}
}

func TestSpreadSpikeIsNotNoted(t *testing.T) {
	f := newPassFixture(t)
	from := passNow.Add(-window)
	events := spread(f.project, crowd("a", 100), setupA, from, 20*time.Minute)
	for i := range 11 {
		s := setupA
		s.ScreenSize = fmt.Sprintf("1280x%d", 700+i)
		events = append(events, spread(f.project, crowd(fmt.Sprintf("s%d", i), 50), s, from, 20*time.Minute)...)
	}
	f.insert(t, events...)

	if res := f.pass(t, passNow); res.Noted != 0 {
		t.Errorf("pass = %+v, want Noted 0", res)
	}
	if got := f.rows(t); len(got) != 0 {
		t.Errorf("rows = %+v, want none", got)
	}
}

func TestBusySetupIsNotNoted(t *testing.T) {
	f := newPassFixture(t)
	busy := passNow.Add(-72 * time.Hour).Truncate(halfHour)
	f.insert(t, append(
		spread(f.project, crowd("busy", 120), setupA, busy, 20*time.Minute),
		spread(f.project, crowd("fresh", 100), setupA, passNow.Add(-window), 20*time.Minute)...)...)

	f.pass(t, passNow)
	if got := f.rows(t); len(got) != 0 {
		t.Errorf("rows = %+v, want none", got)
	}
}

func TestBurstInSteadyTrafficIsNoted(t *testing.T) {
	f := newPassFixture(t)
	from := passNow.Add(-window)
	var events []testutil.Event
	for i, id := range crowd("steady", 100) {
		s := setupB
		s.BrowserVersion = fmt.Sprintf("126.0.%d", i/5)
		offset := time.Duration(i) * 10 * time.Second
		for h := range baselineHalfHours {
			events = append(events, view(f.project, id, s, baseStart.Add(time.Duration(h)*halfHour+offset), ""))
		}
		events = append(events, view(f.project, id, s, from.Add(offset), ""))
	}
	events = append(events, spread(f.project, crowd("fresh", 200), setupA, from, 20*time.Minute)...)
	f.insert(t, events...)

	f.pass(t, passNow)
	if got := f.rows(t); len(got) != 1 || got[0].setupKey != setupA.Key() {
		t.Errorf("rows = %+v, want one note for setup A", got)
	}
}

// TestEveryCandidateIsJudged runs a burst beside 21 busy setups that also bring
// new visitors, more than one scan once judged, and wants the burst noted in the
// first pass whether it brings the most new visitors or the fewest.
func TestEveryCandidateIsJudged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		burst int
	}{
		{"the burst brings the most new visitors", 70},
		{"the burst brings the fewest new visitors", 55},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPassFixture(t)
			from := passNow.Add(-window)
			busy := passNow.Add(-72 * time.Hour).Truncate(halfHour)
			// The same people browse every host, so the project's jump is the
			// 70 fresh ids, not 21 times 60, and the burst's excess makes up
			// at least half of it.
			fresh := crowd("fresh", 70)
			var events []testutil.Event
			for i := range 21 {
				s := setupB
				s.Hostname = fmt.Sprintf("s%d.example.com", i)
				// A busy half hour of 70 earlier in the week keeps each host's
				// 60 new visitors from making a burst.
				events = append(events, spread(f.project, crowd("regular", 70), s, busy, 20*time.Minute)...)
				events = append(events, spread(f.project, fresh[:60], s, from, 20*time.Minute)...)
			}
			events = append(events, spread(f.project, fresh[:tc.burst], setupA, from, 20*time.Minute)...)
			f.insert(t, events...)

			if res := f.pass(t, passNow); res.Noted != 1 {
				t.Errorf("pass = %+v, want Noted 1", res)
			}
			if got := f.rows(t); len(got) != 1 || got[0].setupKey != setupA.Key() {
				t.Errorf("rows = %+v, want one note for setup A", got)
			}
		})
	}
}

func TestFirstOfEachHash(t *testing.T) {
	scan := []found{
		{hash: 1, key: "a"},
		{hash: 2, key: "b"},
		{hash: 1, key: "c"},
		{hash: 3, key: "d"},
		{hash: 2, key: "e"},
	}
	kept, repeated := firstOfEachHash(scan)
	var keys []string
	for _, f := range kept {
		keys = append(keys, f.key)
	}
	if want := []string{"a", "b", "d"}; !slices.Equal(keys, want) || repeated != 2 {
		t.Errorf("firstOfEachHash kept %v and counted %d, want %v and 2", keys, repeated, want)
	}
}

func TestRecurringBurstIsNotedAgain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dismiss bool
		want    int
	}{
		{"noted again", false, 2},
		{"a dismissed burst counts in the baseline", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPassFixture(t)
			yesterday := passNow.Add(-24 * time.Hour)
			f.insert(t, spread(f.project, crowd("monday", 180), setupA, yesterday.Add(-10*time.Minute), 3*time.Minute)...)
			if res := f.pass(t, yesterday); res.Noted != 1 {
				t.Fatalf("pass a day earlier = %+v, want Noted 1", res)
			}
			if tc.dismiss {
				if err := f.notes.Delete(t.Context(), f.project, f.rows(t)[0].id, ""); err != nil {
					t.Fatal(err)
				}
			}
			f.insert(t, spread(f.project, crowd("tuesday", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
			f.pass(t, passNow)
			if got := f.rows(t); len(got) != tc.want {
				t.Errorf("rows = %+v, want %d", got, tc.want)
			}
		})
	}
}

func TestReturningVisitorsAreNotNew(t *testing.T) {
	f := newPassFixture(t)
	ids := crowd("back", 100)
	f.insert(t, append(
		spread(f.project, ids, setupA, passNow.Add(-72*time.Hour), 20*time.Minute),
		spread(f.project, ids, setupA, passNow.Add(-window), 20*time.Minute)...)...)

	f.pass(t, passNow)
	if got := f.rows(t); len(got) != 0 {
		t.Errorf("rows = %+v, want none", got)
	}
}

func TestDismissedNoteStaysDismissed(t *testing.T) {
	f := newPassFixture(t)
	ctx := t.Context()
	f.insert(t, spread(f.project, crowd("first", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	f.pass(t, passNow)
	noted := f.rows(t)
	if len(noted) != 1 {
		t.Fatalf("rows after the first pass = %+v, want one", noted)
	}
	if err := f.notes.Delete(ctx, f.project, noted[0].id, ""); err != nil {
		t.Fatal(err)
	}
	more := spread(f.project, crowd("more", 180), setupA, passNow.Add(time.Minute), 3*time.Minute)
	f.insert(t, more...)

	if res := f.pass(t, passNow.Add(5*time.Minute)); res.Extended != 1 || res.Noted != 0 {
		t.Errorf("pass after the dismissal = %+v, want Extended 1", res)
	}
	got := f.rows(t)
	if len(got) != 1 {
		t.Fatalf("rows = %+v, want the one dismissed note", got)
	}
	r := got[0]
	if !r.deleted || r.details.GetNewVisitorCount() != 360 || !r.end.Equal(more[len(more)-1].OccurTime) {
		t.Errorf("note = deleted %v, new visitors %d, end %v; want deleted, 360, %v",
			r.deleted, r.details.GetNewVisitorCount(), r.end, more[len(more)-1].OccurTime)
	}
	day := passNow.Truncate(24 * time.Hour)
	listed, _, err := f.notes.List(ctx, f.project, day, day.Add(24*time.Hour), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Errorf("List over the day = %d notes, want none", len(listed))
	}
}

// An extension counts the visitors new since the window that noted the burst.
// Each of these signed up before their first page view from the setup, so
// their first event comes before the note's start.
func TestExtensionKeepsVisitorsWhoseFirstEventCameEarlier(t *testing.T) {
	f := newPassFixture(t)
	ids := crowd("signup", 60)
	events := spread(f.project, ids, setupA, passNow.Add(-10*time.Minute), 3*time.Minute)
	for _, id := range ids {
		events = append(events, testutil.Event{
			EventID:    uuid.NewString(),
			ProjectID:  f.project,
			DistinctID: id,
			Kind:       "sign_up",
			SessionID:  uuid.NewString(),
			OccurTime:  passNow.Add(-15 * time.Minute),
		})
	}
	f.insert(t, events...)

	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Fatalf("first pass = %+v, want Noted 1", res)
	}
	if res := f.pass(t, passNow.Add(5*time.Minute)); res.Extended != 1 {
		t.Errorf("pass 5 minutes later = %+v, want Extended 1", res)
	}
	if got := f.rows(t); len(got) != 1 || got[0].details.GetNewVisitorCount() != 60 {
		t.Errorf("rows = %+v, want one note counting 60 new visitors", got)
	}
}

// An extension whose recount finds nobody, as when the burst's visitors were
// erased after the pass read them, leaves the note as it was.
func TestEmptyRecountLeavesTheNote(t *testing.T) {
	f := newPassFixture(t)
	f.insert(t, spread(f.project, crowd("fresh", 60), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	f.pass(t, passNow)
	noted := f.rows(t)
	live, err := f.notes.LiveBurstNote(t.Context(), f.project, setupA.Key(), passNow.Add(-time.Hour), passNow.Add(-maxSpan))
	if err != nil || live == nil || len(noted) != 1 {
		t.Fatalf("after the first pass: rows %+v, live note %+v (%v), want one note", noted, live, err)
	}

	// A cutoff after every view stands in for the erased cohort.
	live.NewSince = passNow
	var res PassResult
	fnd := found{projectID: f.project, setup: setupA, key: setupA.Key(), live: live}
	if err := f.svc.extend(t.Context(), &res, fnd, 0, 0, passNow.Add(5*time.Minute)); err != nil {
		t.Fatalf("extend: %v", err)
	}
	if res.Skipped != 1 || res.Extended != 0 {
		t.Errorf("result = %+v, want Skipped 1", res)
	}
	if got := f.rows(t); len(got) != 1 || !got[0].end.Equal(noted[0].end) || got[0].text != noted[0].text {
		t.Errorf("rows = %+v, want the note as it was: %+v", got, noted[0])
	}
}

// A view that arrives late, stamped before the note's start, moves its
// visitor's first event before the span the pass wrote. An extension grows the
// span to take it in, and never drops what the span covered.
func TestLateEarlierViewsGrowTheSpan(t *testing.T) {
	f := newPassFixture(t)
	ids := crowd("late", 60)
	f.insert(t, spread(f.project, ids, setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	f.pass(t, passNow)
	noted := f.rows(t)
	live, err := f.notes.LiveBurstNote(t.Context(), f.project, setupA.Key(), passNow.Add(-time.Hour), passNow.Add(-maxSpan))
	if err != nil || live == nil || len(noted) != 1 {
		t.Fatalf("after the first pass: rows %+v, live note %+v (%v), want one note", noted, live, err)
	}

	// Every visitor's late view lands before the note's start and after the
	// window that found the burst began.
	early := passNow.Add(-12 * time.Minute)
	f.insert(t, spread(f.project, ids, setupA, early, time.Minute)...)

	var res PassResult
	fnd := found{projectID: f.project, setup: setupA, key: setupA.Key(), live: live}
	if err := f.svc.extend(t.Context(), &res, fnd, 0, 0, passNow.Add(5*time.Minute)); err != nil {
		t.Fatalf("extend: %v", err)
	}
	if res.Extended != 1 {
		t.Errorf("result = %+v, want Extended 1", res)
	}
	got := f.rows(t)
	if len(got) != 1 || !got[0].start.Equal(early) || !got[0].end.Equal(noted[0].end) {
		t.Fatalf("rows = %+v, want one note from %v to %v", got, early, noted[0].end)
	}
	if want := noteText(got[0].details, got[0].end.Sub(got[0].start)); got[0].text != want {
		t.Errorf("text = %q, want %q, its span's", got[0].text, want)
	}
}

// A setup's fields come from its visitors' events, where a client can send its
// own $browser or $os, NUL included. Postgres stores no NUL in text or jsonb,
// so the note leaves it out.
func TestNULInASetupFieldIsLeftOut(t *testing.T) {
	f := newPassFixture(t)
	s := setupA
	s.Browser, s.OS = "Fire\x00fox", "Win\x00dows"
	f.insert(t, spread(f.project, crowd("nul", 60), s, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Fatalf("pass = %+v, want Noted 1", res)
	}
	got := f.rows(t)
	if len(got) != 1 || got[0].details.GetBrowser() != "Firefox" || got[0].details.GetOs() != "Windows" || strings.ContainsRune(got[0].text, 0) {
		t.Fatalf("rows = %+v, want one note naming Firefox on Windows, with no NUL in its text", got)
	}
}

// A setup field without the shape of device metadata is left out of the note,
// though its visitors still make one burst.
func TestMisshapenSetupFieldIsLeftOut(t *testing.T) {
	f := newPassFixture(t)
	s := setupA
	s.Browser, s.TimeZone = "ada@example.com", "Ada's zone"
	f.insert(t, spread(f.project, crowd("odd", 60), s, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Fatalf("pass = %+v, want Noted 1", res)
	}
	got := f.rows(t)
	if len(got) != 1 {
		t.Fatalf("rows = %+v, want one note", got)
	}
	d := got[0].details
	if d.HasBrowser() || d.HasTimeZone() || strings.Contains(got[0].text, "ada@") || d.GetOs() != "Windows" {
		t.Errorf("note = %+v, want its browser and time zone left out and its OS kept", got[0])
	}
}

func TestEndedBurstIsNotExtended(t *testing.T) {
	f := newPassFixture(t)
	var events []testutil.Event
	for h := baseStart; !h.After(passNow.Add(30 * time.Minute)); h = h.Add(halfHour) {
		events = append(events, spread(f.project, crowd(fmt.Sprintf("h%d", h.Unix()), 60), setupA, h, halfHour)...)
	}
	events = append(events, spread(f.project, crowd("burst", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	f.insert(t, events...)

	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Fatalf("first pass = %+v, want Noted 1", res)
	}
	noted := f.rows(t)
	if res := f.pass(t, passNow.Add(40*time.Minute)); res.Candidates != 1 || res.Extended != 0 {
		t.Errorf("pass 40 minutes on = %+v, want Candidates 1 and Extended 0", res)
	}
	got := f.rows(t)
	if len(got) != 1 || !got[0].end.Equal(noted[0].end) || got[0].text != noted[0].text {
		t.Errorf("rows = %+v, want the note unchanged: %+v", got, noted)
	}
}

func TestSteadyCookielessTrafficIsNotNoted(t *testing.T) {
	f := newPassFixture(t)
	var events []testutil.Event
	for h := baseStart; h.Before(passNow); h = h.Add(halfHour) {
		events = append(events, spread(f.project, crowd(fmt.Sprintf("cookieless-%d", h.Unix()), 60), setupA, h, 20*time.Minute)...)
	}
	f.insert(t, events...)

	f.pass(t, passNow)
	if got := f.rows(t); len(got) != 0 {
		t.Errorf("rows = %+v, want none", got)
	}
}

func TestLongBurstStartsASecondNote(t *testing.T) {
	f := newPassFixture(t)
	long := coreannotations.Span{Start: passNow.Add(-24*time.Hour - 10*time.Minute), End: passNow.Add(-20 * time.Minute)}
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(900)}.Build()
	if _, _, err := f.notes.CreateBurstNote(t.Context(), f.project, setupA.Key(), "Likely automated: a day of it", long, long.Start, coreannotations.Live{}, d); err != nil {
		t.Fatal(err)
	}
	f.insert(t, spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Errorf("pass = %+v, want Noted 1", res)
	}
	if got := f.rows(t); len(got) != 2 {
		t.Errorf("rows = %+v, want 2", got)
	}
}

// A note whose window began over maxSpan ago is no longer live, though it
// started since: a late view could move its start back to that window's
// start, and its span past maxSpan.
func TestLateViewsDoNotStretchANotePastMaxSpan(t *testing.T) {
	f := newPassFixture(t)
	newSince := passNow.Add(-maxSpan - 15*time.Minute)
	first := coreannotations.Span{Start: newSince.Add(20 * time.Minute), End: passNow.Add(-35 * time.Minute)}
	d := annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(900)}.Build()
	if _, _, err := f.notes.CreateBurstNote(t.Context(), f.project, setupA.Key(), "Likely automated: a day of it", first, newSince, coreannotations.Live{}, d); err != nil {
		t.Fatal(err)
	}
	// Views that arrived late, stamped between the note's window start and its
	// start, and a fresh crowd in this pass's window.
	f.insert(t, spread(f.project, crowd("late", 60), setupA, newSince.Add(5*time.Minute), time.Minute)...)
	f.insert(t, spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	res := f.pass(t, passNow)
	got := f.rows(t)
	for _, r := range got {
		if span := r.end.Sub(r.start); span > maxSpan {
			t.Errorf("note from %v to %v spans %v, over %v", r.start, r.end, span, maxSpan)
		}
	}
	if res.Extended != 0 || len(got) == 0 || !got[0].start.Equal(first.Start) || !got[0].end.Equal(first.End) {
		t.Errorf("pass = %+v, rows = %+v; want Extended 0 and the first note still from %v to %v", res, got, first.Start, first.End)
	}
}

func TestSwitchOffWritesNothing(t *testing.T) {
	f := newPassFixture(t)
	f.insert(t, spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	res, err := NewService(f.ch.Conn, f.notes, Config{}).Pass(t.Context(), passNow)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if want := (PassResult{Candidates: 1, Noted: 1}); res != want {
		t.Errorf("pass = %+v, want %+v", res, want)
	}
	if got := f.rows(t); len(got) != 0 {
		t.Errorf("rows = %+v, want none", got)
	}
}

// The pass's log lines name a setup by its key, never by the strings its
// visitors reported, which no erasure reaches once they are in a log.
func TestLogsNameTheSetupByItsKey(t *testing.T) {
	f := newPassFixture(t)
	f.insert(t, spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if _, err := NewService(f.ch.Conn, f.notes, Config{}).Pass(t.Context(), passNow); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	logs := buf.String()
	if !strings.Contains(logs, "burst would be noted") || !strings.Contains(logs, "setup_key="+setupA.Key()) {
		t.Errorf("logs = %q, want a line for the burst with its setup_key", logs)
	}
	for _, v := range []string{setupA.Hostname, setupA.Browser, setupA.BrowserVersion, setupA.OS, setupA.OSVersion, setupA.ScreenSize, setupA.TimeZone} {
		if v != "" && strings.Contains(logs, v) {
			t.Errorf("logs hold the setup's %q: %q", v, logs)
		}
	}
}

// A pass judges each project before it reads the next, so a pass cut short
// partway through keeps the notes of the projects it had finished.
func TestCutShortPassKeepsFinishedProjects(t *testing.T) {
	f := newPassFixture(t)
	other := xid.New().String()
	if _, err := f.pg.Exec(t.Context(),
		"insert into projects (id, org_id, display_name) select $1, org_id, 'other' from projects where id = $2",
		other, f.project); err != nil {
		t.Fatal(err)
	}
	// A pass takes projects in id order.
	first, second := min(f.project, other), max(f.project, other)
	f.insert(t, spread(first, crowd("first", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	f.insert(t, spread(second, crowd("second", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc := NewService(f.ch.Conn, f.notes, Config{Enabled: true})
	svc.hook = func(step, projectID string) {
		if step == "qualify" && projectID == second {
			cancel()
		}
	}
	res, err := svc.Pass(ctx, passNow)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Pass error = %v, want it cut short", err)
	}
	if res.Noted != 1 {
		t.Errorf("pass = %+v, want Noted 1: the first project was finished before the cut", res)
	}
	var n int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from annotations where project_id = $1", first).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("first project has %d notes, want 1", n)
	}
}

// Two passes that find the same burst with no note write one note: the one
// that writes second finds the other's note and extends it.
func TestRacingPassesWriteOneNote(t *testing.T) {
	f := newPassFixture(t)
	f.insert(t, spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)

	var first PassResult
	second := NewService(f.ch.Conn, f.notes, Config{Enabled: true})
	second.hook = func(step, _ string) {
		// The second pass has found no live note; the first now writes one.
		if step == "note" {
			first = f.pass(t, passNow)
		}
	}
	res, err := second.Pass(t.Context(), passNow)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if first.Noted != 1 || res.Noted != 0 || res.Extended != 1 {
		t.Errorf("passes = %+v and %+v, want the first to note the burst and the second to extend its note", first, res)
	}
	if got := f.rows(t); len(got) != 1 {
		t.Errorf("rows = %+v, want one note", got)
	}
}

func TestUnknownProjectIsSkipped(t *testing.T) {
	f := newPassFixture(t)
	ghost := xid.New().String()
	f.insert(t, append(
		spread(ghost, crowd("ghost", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute),
		spread(f.project, crowd("fresh", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)...)

	res := f.pass(t, passNow)
	if res.Skipped != 1 || res.Noted != 1 {
		t.Errorf("pass = %+v, want Skipped 1 and Noted 1", res)
	}
	var total int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from annotations").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(t); total != 1 || len(got) != 1 {
		t.Errorf("%d annotations rows in all and %d in the project, want 1 and 1", total, len(got))
	}
}

// memoryLimitExceeded is ClickHouse's MEMORY_LIMIT_EXCEEDED.
const memoryLimitExceeded = 241

// A set but empty PUG_BURST_SCAN_MAX_MEMORY_USAGE decodes to 0, and 0 keeps the
// default cap: ClickHouse would read a max_memory_usage of 0 as no limit.
func TestScanCapFromTheEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    uint64
		wantErr bool
	}{
		{value: "", want: defaultScanMaxMemory},
		{value: "0", want: defaultScanMaxMemory},
		{value: "1073741824", want: 1 << 30},
		{value: "-1", wantErr: true},
	} {
		var cfg Config
		err := envconfig.ProcessWith(t.Context(), &envconfig.Config{
			Target:   &cfg,
			Lookuper: envconfig.MapLookuper(map[string]string{"PUG_BURST_SCAN_MAX_MEMORY_USAGE": tc.value}),
		})
		if (err != nil) != tc.wantErr {
			t.Errorf("%q: error %v, want an error: %v", tc.value, err, tc.wantErr)
			continue
		}
		if got := NewService(nil, nil, cfg).read.scanMaxMemory; err == nil && got != tc.want {
			t.Errorf("%q: scan cap %d, want %d", tc.value, got, tc.want)
		}
	}
}

// A scan past its cap fails its project alone: the pass reports ClickHouse's
// memory limit and goes on to the next project, whose live note reuses the
// baselines stored on it.
func TestScanPastItsCapFailsItsProjectAlone(t *testing.T) {
	f := newPassFixture(t)
	other := xid.New().String()
	if _, err := f.pg.Exec(t.Context(),
		"insert into projects (id, org_id, display_name) select $1, org_id, 'other' from projects where id = $2",
		other, f.project); err != nil {
		t.Fatal(err)
	}
	// A pass takes projects in id order, so the capped one goes first.
	capped, extended := min(f.project, other), max(f.project, other)
	f.insert(t, spread(extended, crowd("first", 180), setupA, passNow.Add(-10*time.Minute), 3*time.Minute)...)
	if res := f.pass(t, passNow); res.Noted != 1 {
		t.Fatalf("first pass = %+v, want Noted 1", res)
	}
	f.insert(t, spread(capped, crowd("capped", 180), setupA, passNow.Add(time.Minute), 3*time.Minute)...)

	// ClickHouse counts a thread's allocations against a query's cap only once
	// they pass max_untracked_memory, 4 MiB by default, which a scan this small
	// never reaches; at 0 it counts each one.
	ctx := clickhouse.Context(t.Context(), clickhouse.WithSettings(clickhouse.Settings{"max_untracked_memory": 0}))
	svc := NewService(f.ch.Conn, f.notes, Config{Enabled: true, ScanMaxMemoryUsage: 1})
	res, err := svc.Pass(ctx, passNow.Add(5*time.Minute))
	// The maximum ClickHouse names is the cap the scan sent.
	var ex *clickhouse.Exception
	if !errors.As(err, &ex) || ex.Code != memoryLimitExceeded || !strings.Contains(ex.Message, "maximum: 1.00 B") ||
		!strings.Contains(err.Error(), "read the baselines of project "+capped) {
		t.Fatalf("pass error = %v, want MEMORY_LIMIT_EXCEEDED at 1 byte from the baselines of project %s", err, capped)
	}
	if res.Noted != 0 || res.Extended != 1 {
		t.Errorf("pass = %+v, want Extended 1 and Noted 0", res)
	}
	var notes int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from annotations where project_id = $1", capped).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 0 {
		t.Errorf("%d notes on the capped project, want none", notes)
	}
}
