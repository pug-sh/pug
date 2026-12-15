package bursts

import (
	"slices"
	"testing"
	"time"

	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/cookieless"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/testutil"
)

// readNow is the end of every read window in these tests.
var readNow = time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)

// setupB differs from setupA in browser and screen size.
var setupB = Setup{
	Hostname:       "example.com",
	Browser:        "Chrome",
	BrowserVersion: "126.0.1",
	OS:             "Windows",
	ScreenSize:     "1920x1080",
	TimeZone:       "Europe/Berlin",
}

// scanned gives each setup the hash candidates would read with it, from
// ClickHouse's cityHash64 of its seven fields in Setup's order.
func scanned(t *testing.T, ch *testutil.TestClickHouse, setups ...Setup) []candidate {
	t.Helper()
	out := make([]candidate, len(setups))
	for i, s := range setups {
		out[i].setup = s
		if err := ch.Conn.QueryRow(t.Context(), "SELECT cityHash64(?, ?, ?, ?, ?, ?, ?)", setupArgs(s)...).Scan(&out[i].hash); err != nil {
			t.Fatalf("hash setup %+v: %v", s, err)
		}
	}
	return out
}

func TestCandidates(t *testing.T) {
	r, ch := newReader(t)
	ctx := t.Context()
	from := readNow.Add(-30 * time.Minute)
	project := xid.New().String()

	var events []testutil.Event
	events = append(events, spread(project, crowd("a", 60), setupA, from, 25*time.Minute)...)
	events = append(events, spread(project, crowd("b", 10), setupB, from, 25*time.Minute)...)
	events = append(events, spread(project, crowd("early", 60), setupA, readNow.Add(-40*time.Minute), 5*time.Minute)...)
	for _, e := range spread(project, crowd("bot", 60), setupA, from, 25*time.Minute) {
		e.Auto[autoprop.PropBot] = "true"
		events = append(events, e)
	}
	for _, e := range spread(project, crowd("ios", 60), setupA, from, 25*time.Minute) {
		e.Auto[autoprop.PropPlatform] = "ios"
		events = append(events, e)
	}
	for _, e := range spread(project, crowd("click", 60), setupA, from, 25*time.Minute) {
		e.Kind = "click"
		events = append(events, e)
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	got, err := r.candidates(ctx, from, readNow)
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	want := scanned(t, ch, setupA)
	want[0].projectID, want[0].visitors = project, 60
	if !slices.Equal(got, want) {
		t.Errorf("candidates = %+v, want %+v", got, want)
	}
}

func TestCandidateWithoutTimeZone(t *testing.T) {
	r, ch := newReader(t)
	ctx := t.Context()
	from := readNow.Add(-30 * time.Minute)
	project := xid.New().String()
	noZone := setupA
	noZone.TimeZone = ""
	testutil.InsertEvents(ctx, t, ch.Conn, spread(project, crowd("n", 50), noZone, from, 20*time.Minute)...)

	got, err := r.candidates(ctx, from, readNow)
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	want := scanned(t, ch, noZone)
	want[0].projectID, want[0].visitors = project, 50
	if !slices.Equal(got, want) {
		t.Errorf("candidates = %+v, want %+v", got, want)
	}
	nv, err := r.newVisitors(ctx, project, noZone, from, readNow)
	if err != nil {
		t.Fatalf("newVisitors: %v", err)
	}
	if nv.count != 50 {
		t.Errorf("newVisitors count = %d, want 50", nv.count)
	}
	// The scan finds the setup's rows by the hash candidates read.
	start := from.Truncate(halfHour)
	b, err := r.baselines(ctx, project, got, nil, start, start.Add(halfHour))
	if err != nil {
		t.Fatalf("baselines: %v", err)
	}
	if peak := b.setupPeak[noZone.Key()]; peak != 50 {
		t.Errorf("setup peak = %d, want 50", peak)
	}
}

func TestNewVisitors(t *testing.T) {
	r, ch := newReader(t)
	ctx := t.Context()
	from := readNow.Add(-30 * time.Minute)
	project := xid.New().String()

	var events []testutil.Event
	// 60 fresh ids, two views each, the first ten with a referrer.
	for i, id := range crowd("fresh", 60) {
		first := from.Add(time.Duration(i) * 10 * time.Second)
		referrer := ""
		if i < 10 {
			referrer = "news.example"
		}
		events = append(events, view(project, id, setupA, first, referrer), view(project, id, setupA, first.Add(5*time.Minute), ""))
	}
	// 20 ids seen 3 days ago are not new.
	back := crowd("back", 20)
	events = append(events, spread(project, back, setupA, readNow.Add(-72*time.Hour), 10*time.Minute)...)
	events = append(events, spread(project, back, setupA, from.Add(time.Minute), 10*time.Minute)...)
	// Cookieless ids are new even when seen yesterday, since the activity
	// states leave them out.
	cookieless := crowd("cookieless", 10)
	events = append(events, spread(project, cookieless, setupA, readNow.Add(-24*time.Hour), 10*time.Minute)...)
	inWindow := spread(project, cookieless, setupA, from.Add(20*time.Minute), 5*time.Minute)
	events = append(events, inWindow...)
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	got, err := r.newVisitors(ctx, project, setupA, from, readNow)
	if err != nil {
		t.Fatalf("newVisitors: %v", err)
	}
	if got.count != 70 || got.pageViews != 130 || got.referred != 10 {
		t.Errorf("newVisitors = count %d, pageViews %d, referred %d; want 70, 130, 10", got.count, got.pageViews, got.referred)
	}
	last := inWindow[len(inWindow)-1].OccurTime
	if !got.first.Equal(from) || !got.last.Equal(last) {
		t.Errorf("newVisitors first, last = %v, %v; want %v, %v", got.first, got.last, from, last)
	}

	none, err := r.newVisitors(ctx, project, setupB, from, readNow)
	if err != nil {
		t.Fatalf("newVisitors for a setup with no views: %v", err)
	}
	if none != (newVisitors{}) {
		t.Errorf("newVisitors for a setup with no views = %+v, want the zero value", none)
	}
}

// TestNewVisitorsSubSecondFrom reads a window whose start falls inside a
// second: a visitor first seen earlier in that second came before the window,
// so isn't new.
func TestNewVisitorsSubSecondFrom(t *testing.T) {
	r, ch := newReader(t)
	ctx := t.Context()
	from := readNow.Add(-30*time.Minute + 700*time.Millisecond)
	project := xid.New().String()
	testutil.InsertEvents(ctx, t, ch.Conn,
		view(project, "early", setupA, from.Add(-400*time.Millisecond), ""),
		view(project, "early", setupA, from.Add(time.Minute), ""),
		view(project, "fresh", setupA, from.Add(time.Minute), ""),
	)

	got, err := r.newVisitors(ctx, project, setupA, from, readNow)
	if err != nil {
		t.Fatalf("newVisitors: %v", err)
	}
	if got.count != 1 {
		t.Errorf("newVisitors count = %d, want 1 (fresh, not early)", got.count)
	}
}

func TestBaselines(t *testing.T) {
	r, ch := newReader(t)
	ctx := t.Context()
	to := readNow.Add(-30 * time.Minute).Truncate(30 * time.Minute)
	from := to.Add(-336 * 30 * time.Minute)
	project := xid.New().String()
	twoDaysBack := to.Add(-96 * 30 * time.Minute)
	oneDayBack := to.Add(-48 * 30 * time.Minute)

	var events []testutil.Event
	events = append(events, spread(project, crowd("quiet", 30), setupA, twoDaysBack.Add(time.Minute), 20*time.Minute)...)
	events = append(events, spread(project, crowd("noted", 80), setupA, oneDayBack.Add(time.Minute), 20*time.Minute)...)
	steady := crowd("steady", 5)
	for i := range 200 {
		events = append(events, spread(project, steady, setupB, to.Add(-time.Duration(i+1)*30*time.Minute+time.Minute), 10*time.Minute)...)
	}
	testutil.InsertEvents(ctx, t, ch.Conn, events...)

	skip := map[string][]coreannotations.Span{
		setupA.Key(): {{Start: oneDayBack.Add(5 * time.Minute), End: oneDayBack.Add(10 * time.Minute)}},
	}
	b, err := r.baselines(ctx, project, scanned(t, ch, setupA), skip, from, to)
	if err != nil {
		t.Fatalf("baselines: %v", err)
	}
	if peak := b.setupPeak[setupA.Key()]; peak != 30 {
		t.Errorf("setup peak = %d, want 30, leaving out the noted half hour", peak)
	}
	if b.projectMedian != 5 {
		t.Errorf("project median = %d, want 5", b.projectMedian)
	}

	unskipped, err := r.baselines(ctx, project, scanned(t, ch, setupA), nil, from, to)
	if err != nil {
		t.Fatalf("baselines with nothing to skip: %v", err)
	}
	if peak := unskipped.setupPeak[setupA.Key()]; peak != 80 {
		t.Errorf("setup peak with nothing to skip = %d, want 80", peak)
	}
}

// A visitor seen from two setups in one half hour is one of the project's
// visitors in it, not two, whether or not either setup is scanned.
func TestBaselinesCountAVisitorOnce(t *testing.T) {
	r, ch := newReader(t)
	ctx := t.Context()
	from := readNow.Add(-time.Hour).Truncate(30 * time.Minute)
	to := from.Add(30 * time.Minute)
	project := xid.New().String()
	ids := crowd("both", 10)
	testutil.InsertEvents(ctx, t, ch.Conn, append(
		spread(project, ids, setupA, from.Add(time.Minute), 10*time.Minute),
		spread(project, ids, setupB, from.Add(time.Minute), 10*time.Minute)...)...)

	for _, setups := range [][]Setup{{setupA}, {setupA, setupB}} {
		b, err := r.baselines(ctx, project, scanned(t, ch, setups...), nil, from, to)
		if err != nil {
			t.Fatalf("baselines over %d setups: %v", len(setups), err)
		}
		if b.projectMedian != 10 {
			t.Errorf("project median over %d setups = %d, want 10", len(setups), b.projectMedian)
		}
		if peak := b.setupPeak[setupA.Key()]; peak != 10 {
			t.Errorf("setup peak over %d setups = %d, want 10", len(setups), peak)
		}
	}
}

func TestCookielessPrefixMatches(t *testing.T) {
	if cookielessIDPrefix != cookieless.IDPrefix {
		t.Errorf("cookielessIDPrefix = %q, want cookieless.IDPrefix %q", cookielessIDPrefix, cookieless.IDPrefix)
	}
}
