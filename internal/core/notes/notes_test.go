package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"github.com/sethvargo/go-envconfig"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/attribution"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// runs is a source that counts the projects it was handed and returns err.
func runs(name string, err error, got *[]Project) source {
	return source{name: name, on: true, run: func(_ context.Context, projects []Project, _ time.Time) (Result, error) {
		if got != nil {
			*got = projects
		}
		return Result{Candidates: len(projects)}, err
	}}
}

func TestPassWithoutRollupJudgesNothing(t *testing.T) {
	f := newFixture(t)
	f.project(t, "")
	if err := f.ch.Conn.Exec(t.Context(), "DROP VIEW "+rollup30m.View); err != nil {
		t.Fatal(err)
	}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	res, err := f.svc.Pass(t.Context(), passNow)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if got != nil || len(res) != 0 {
		t.Errorf("Pass handed a source %v and returned %v, want neither without the rollup", got, res)
	}
}

// A rebuild drops the rollup's view and empties its table while a pass runs. The
// project's visitors are back, but the pass counts none. It writes nothing then,
// even when the rebuild has made another view before the pass would write.
func TestRebuildDuringAPassWritesNothing(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("finished=%t", finished), func(t *testing.T) {
			f := newFixture(t)
			p := f.project(t, "")
			f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
			f.insert(t, visits(p, "back", 100, gapEnd.Add(time.Hour), 6*time.Hour, "")...)
			svc := f.gapsOn()
			gapPass(t, svc, gapNow)

			f.rebuildFirst(t, svc, "traffic_gap", "TRUNCATE TABLE "+rollup30m.Table+" SYNC", finished)
			if res := gapPass(t, svc, gapNow.Add(7*time.Hour)); res.Extended != 0 || res.Skipped != 1 {
				t.Errorf("result = %+v, want the note skipped", res)
			}
			checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(14, 12, 0))
		})
	}
}

// A rebuild fills the rollup a month at a time, so a pass that it began in can
// find every project's last days missing. pug lost nothing then.
func TestRebuildDuringAPassHoldsNothingBack(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("finished=%t", finished), func(t *testing.T) {
			f := newFixture(t)
			for range gapTogether {
				f.insert(t, blocks(f.project(t, ""), "human", gapEnd, stopped(100))...)
			}
			svc := f.gapsOn()
			f.rebuildFirst(t, svc, "traffic_gap", fmt.Sprintf("ALTER TABLE %s DELETE WHERE bucket >= toDateTime(%d) SETTINGS mutations_sync = 1",
				rollup30m.Table, blockStart(gapEnd, 1).Unix()), finished)
			if res := gapPass(t, svc, gapNow); res != (Result{Candidates: 3, Skipped: 3}) {
				t.Errorf("result = %+v, want 3 candidates, 3 skipped", res)
			}
		})
	}
}

// rebuildFirst makes a rebuild of the 30-minute rollup begin in svc's passes, just
// before the source of that name runs: it drops the view that marks the build
// finished and runs empty, which takes rows out of the table. finished puts a view
// back.
func (f *fixture) rebuildFirst(t *testing.T, svc *Service, name, empty string, finished bool) {
	t.Helper()
	var view string
	if err := f.ch.Conn.QueryRow(t.Context(),
		"SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?", rollup30m.View).Scan(&view); err != nil {
		t.Fatal(err)
	}
	steps := []string{"DROP VIEW " + rollup30m.View + " SYNC", empty}
	if finished {
		steps = append(steps, view)
	}
	i := slices.IndexFunc(svc.sources, func(src source) bool { return src.name == name })
	run := svc.sources[i].run
	svc.sources[i].run = func(ctx context.Context, projects []Project, now time.Time) (Result, error) {
		for _, q := range steps {
			if err := f.ch.Conn.Exec(ctx, q); err != nil {
				return Result{}, err
			}
		}
		return run(ctx, projects, now)
	}
}

func TestFailingSourceDoesNotStopTheNext(t *testing.T) {
	f := newFixture(t)
	f.project(t, "")
	boom := errors.New("boom")
	var got []Project
	f.svc.sources = []source{runs("failing", boom, nil), runs("ok", nil, &got)}

	res, err := f.svc.Pass(t.Context(), passNow)
	if !errors.Is(err, boom) {
		t.Errorf("Pass error = %v, want the failing source's", err)
	}
	if len(got) != 1 {
		t.Errorf("the second source was handed %v, want the project", got)
	}
	if want := map[string]Result{"failing": {Candidates: 1}, "ok": {Candidates: 1}}; !maps.Equal(res, want) {
		t.Errorf("Pass = %v, want %v", res, want)
	}
}

// A demo's history is written at once, and its project is created only then. A look at each past day still writes the note
// a pass would have written that night. A pass counts every step there is, also one that a wrong clock dates ahead.
func TestLookIntoThePast(t *testing.T) {
	const referrer = "news.example.com"
	f := newFixture(t)
	svc := NewService(f.ch.Conn, f.pg, f.notes, Config{TrafficSources: true})
	history := func() string { // of a project with 60 visitors on March 4, six of whom sign up, and 60 more on March 6
		id := f.sourceProject(t, "")
		f.goal(t, id, "Sign up", commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build())
		f.insert(t, onDay(id, 60, 4, referrer)...)
		f.insert(t, onDay(id, 60, 6, referrer)...)
		for i := 9; i < 60; i += 10 {
			visitor, came := surgeVisitor(i, 60, 4, referrer)
			signedUp := came.Add(time.Minute)
			if i == 59 { // came at 19:48
				signedUp = at(5, 9, 0)
			}
			f.insert(t, act(id, visitor, "signup", signedUp, "", nil))
		}
		return id
	}
	lastMoment := func(d int) time.Time { return at(d+1, 0, 0).Add(-time.Millisecond) }
	check := func(after, project, want string) {
		t.Helper()
		if got := f.oneSource(t, project).text; got != want {
			t.Errorf("after %s the note says %q, want %q", after, got, want)
		}
	}

	p, other := history(), history()
	f.createdAt(t, p, at(20, 0, 0))
	look := func(d int, want string) {
		t.Helper()
		if err := svc.Look(t.Context(), Project{ID: p, Loc: time.UTC, Created: at(-39, 0, 0)}, lastMoment(d)); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("the look at Mar %d", d), p, want)
	}
	look(4, "60 visitors from news.example.com on Mar 4, usually none. Sign up: 5 of them (8%) so far; usually none do in that time.")
	const final = "60 visitors from news.example.com on Mar 4, usually none. Sign up: 6 of them (10%) within a day; usually none do in that time."
	look(5, final)
	look(5, final) // again, as after a restart
	if n := f.countNotes(t, other); n != 0 {
		t.Errorf("a project that wasn't looked at has %d notes, want none", n)
	}

	if _, err := svc.Pass(t.Context(), lastMoment(4)); err != nil {
		t.Fatal(err)
	}
	check("a pass on Mar 4", other, "60 visitors from news.example.com on Mar 4, usually none. Sign up: 6 of them (10%) so far; usually none do in that time.")
}

func TestLookRunsEverySourceOverItsProject(t *testing.T) {
	f := newFixture(t)
	f.project(t, "") // a live one that isn't looked at
	boom := errors.New("boom")
	var got []Project
	f.svc.sources = []source{runs("failing", boom, nil), runs("ok", nil, &got)}

	p := Project{ID: f.project(t, ""), Loc: ist, Created: passNow.Add(-time.Hour)}
	if err := f.svc.Look(t.Context(), p, passNow); !errors.Is(err, boom) {
		t.Errorf("Look = %v, want the failing source's error", err)
	}
	if !slices.Equal(got, []Project{p}) {
		t.Errorf("the second source was handed %v, want only %v", got, p)
	}
}

// Without the rollup a look would find that nobody came, and nothing looks at a past day again.
func TestLookNeedsTheRollup(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	if err := f.ch.Conn.Exec(t.Context(), "DROP VIEW "+rollup30m.View); err != nil {
		t.Fatal(err)
	}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	if err := f.svc.Look(t.Context(), Project{ID: p, Loc: time.UTC}, passNow); err == nil {
		t.Error("Look didn't fail without the rollup")
	}
	if got != nil {
		t.Errorf("Look handed a source %v, want no source run without the rollup", got)
	}
}

// A source can find nothing in a rollup that is filled only in part, so the look tells its caller, who would go on to the next day.
func TestLookFailsWhenARebuildBegan(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("finished=%t", finished), func(t *testing.T) {
			f := newFixture(t)
			p := f.project(t, "")
			f.rebuildFirst(t, f.svc, "traffic_source", "TRUNCATE TABLE "+rollup30m.Table+" SYNC", finished)
			if err := f.svc.Look(t.Context(), Project{ID: p, Loc: time.UTC}, passNow); err == nil {
				t.Error("Look didn't fail, though a rebuild began in it")
			}
		})
	}
}

func TestPassSeesLiveProjectsWithZones(t *testing.T) {
	f := newFixture(t)
	kolkata, utc, mars := f.project(t, "Asia/Kolkata"), f.project(t, ""), f.project(t, "Mars/Olympus")
	deleted := f.project(t, "Europe/Berlin")
	if _, err := f.pg.Exec(t.Context(), "update projects set deletion_time = now() where id = $1", deleted); err != nil {
		t.Fatal(err)
	}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	if _, err := f.svc.Pass(t.Context(), passNow); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	zones := make(map[string]string, len(got))
	for _, p := range got {
		zones[p.ID] = p.Loc.String()
	}
	// A zone this server can't load is judged in UTC.
	if want := map[string]string{kolkata: "Asia/Kolkata", utc: "UTC", mars: "UTC"}; !maps.Equal(zones, want) {
		t.Errorf("the source was handed %v, want %v", zones, want)
	}
}

// TestOneSurgeGetsANoteFromEachSource: an AI assistant sends a crowd to a new
// page, and makes the day the project's best. Each source notes what it saw,
// whatever the others noted.
func TestOneSurgeGetsANoteFromEachSource(t *testing.T) {
	f := newFixture(t)
	p := f.launchProject(t, "UTC")
	f.insert(t, tagged(landings(p, "surge", 40, 14, launchPath), attribution.PropReferrerDomain, "chatgpt.com")...)
	svc := f.service(Config{TrafficSources: true, TrafficGaps: true, Milestones: true, PageLaunches: true, CookielessShifts: true})
	if _, err := svc.Pass(t.Context(), at(14, 20, 5)); err != nil {
		t.Fatal(err)
	}

	rows, err := f.pg.Query(t.Context(), "select origin || ' ' || group_key from annotations where project_id = $1", p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{
		"ORIGIN_MILESTONE " + bestDayKey,
		"ORIGIN_MILESTONE " + firstAIKey,
		"ORIGIN_PAGE_LAUNCH " + pageKey(launchPath),
		"ORIGIN_TRAFFIC_SOURCE " + sourceKey("chatgpt.com"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("notes = %q, want %q", got, want)
	}
}

// Every read after the deadline fails too, so a source stops there and says so once. The one note it got to is of the
// first project it was handed, here the one with the higher id: passes that start at different projects then leave out
// different ones.
func TestSourcesStopAtTheDeadline(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name, source string
		visitors     int    // from an AI assistant to each project's new page; under 20 make no best day
		until        string // the log line the deadline passes at, or "" for before the pass
		grown        bool   // whether an earlier pass wrote the notes
		want         Result // its notes alone
	}{
		{"before the milestones", "milestone", 40, "", false, Result{}},
		{"after a best day", "milestone", 40, "pug note", false, Result{Written: 1}},
		{"after a best day that grew", "milestone", 40, "pug note", true, Result{Extended: 1}},
		{"after a first AI visit", "milestone", 15, "pug note", false, Result{Written: 1}},
		{"after a first AI visit that grew", "milestone", 15, "pug note", true, Result{Extended: 1}},
		{"before the page launches", "page_launch", 40, "", false, Result{}},
		{"before the pages' notes are read", "page_launch", 40, "not judged as a page launch", false, Result{}},
		{"after a page launch", "page_launch", 40, "pug note", false, Result{Written: 1}},
		{"after a page launch that grew", "page_launch", 40, "pug note", true, Result{Extended: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var projects []Project
			var events []testutil.Event
			// Two are left in a note's own zone, so that a source that went on would log an error for each.
			for _, zone := range []string{"UTC", "UTC", "UTC", "Asia/Kolkata"} {
				p := f.launchProject(t, zone)
				events = slices.Concat(events, tagged(landings(p, "surge", c.visitors, 14, launchPath), attribution.PropReferrerDomain, "chatgpt.com"),
					pageViews(p, "surge", 15, at(14, 10, 0), 5*time.Hour, "/https://example.com/"))
				projects = append(projects, Project{ID: p, Loc: mustLoad(t, zone)})
			}
			f.insert(t, events...)
			slices.Reverse(projects[:3])
			run := sourceNamed(f.service(Config{Milestones: true, PageLaunches: true}), c.source)
			if c.grown {
				if _, err := run(t.Context(), projects, at(14, 16, 0)); err != nil {
					t.Fatal(err)
				}
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.until == "" {
				cancel()
			}
			logs := logsUntil(t, c.until, cancel)
			got, err := run(ctx, projects, at(14, 20, 5))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the deadline's", err)
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("%d error lines, want 1:\n%s", n, logs.String())
			}
			if got.Written != c.want.Written || got.Extended != c.want.Extended {
				t.Errorf("result = %+v, want %d written and %d extended", got, c.want.Written, c.want.Extended)
			}
			if c.want != (Result{}) && !strings.Contains(logs.String(), `msg="pug note" project_id=`+projects[0].ID) {
				t.Errorf("the note isn't of %s, the first project handed over:\n%s", projects[0].ID, logs.String())
			}
		})
	}
}

// sourceNamed returns what runs svc's source of that name.
func sourceNamed(svc *Service, name string) func(context.Context, []Project, time.Time) (Result, error) {
	return svc.sources[slices.IndexFunc(svc.sources, func(src source) bool { return src.name == name })].run
}

// logsUntil collects what the test logs from here on, and calls do once a line has the message msg.
func logsUntil(t *testing.T, msg string, do func()) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(onLine{Handler: slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}), msg: msg, do: do}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// growingAndNew seeds two projects whose new page an AI assistant sends visitors to on March 14, and returns them. The
// first got its notes from a pass at 16:00, which grow by 20:05, and the second has none yet.
func (f *fixture) growingAndNew(t *testing.T, source string, visitors int) []Project {
	t.Helper()
	projects := []Project{{ID: f.launchProject(t, ""), Loc: time.UTC}, {ID: f.launchProject(t, ""), Loc: time.UTC}}
	run := sourceNamed(f.service(Config{Milestones: true, PageLaunches: true}), source)
	for i, p := range projects {
		f.insert(t, tagged(landings(p.ID, "surge", visitors, 14, launchPath), attribution.PropReferrerDomain, "chatgpt.com")...)
		if i == 0 {
			if _, err := run(t.Context(), projects, at(14, 16, 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return projects
}

// A note grows on nearly every pass while its day lasts. In a zone with many of them, passes that are cut short would
// never get to a new note that waited for them all.
func TestMilestonesAndLaunchesWriteNewNotesFirst(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name, source string
		visitors     int // under 20 make no best day
	}{
		{"best days", "milestone", 40},
		{"first AI visits", "milestone", 15},
		{"page launches", "page_launch", 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			projects := f.growingAndNew(t, c.source, c.visitors)
			run := sourceNamed(f.service(Config{Milestones: true, PageLaunches: true}), c.source)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			logs := logsUntil(t, "pug note", cancel)
			got, err := run(ctx, projects, at(14, 20, 5))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the deadline's", err)
			}
			if got.Written != 1 || got.Extended != 0 {
				t.Errorf("result = %+v, want the new note alone:\n%s", got, logs)
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("%d error lines, want 1:\n%s", n, logs)
			}
		})
	}
}

// cutConn calls cut as its read numbered at, from 0, begins, so that the read fails as one does that the deadline cuts
// off.
type cutConn struct {
	chdriver.Conn
	at, reads int
	cut       func()
}

func (c *cutConn) begin() {
	if c.reads == c.at {
		c.cut()
	}
	c.reads++
}

func (c *cutConn) Query(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
	c.begin()
	return c.Conn.Query(ctx, query, args...)
}

func (c *cutConn) QueryRow(ctx context.Context, query string, args ...any) chdriver.Row {
	c.begin()
	return c.Conn.QueryRow(ctx, query, args...)
}

// Whichever read the deadline cuts off, the source logs one error for both. The switches are off, so that every run finds
// the same notes stored.
func TestAReadCutOffIsLoggedOnce(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name, source string
		visitors     int // under 20 make no best day
	}{
		{"milestones", "milestone", 40},
		{"page launches", "page_launch", 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			projects := f.growingAndNew(t, c.source, c.visitors)
			conn := &cutConn{Conn: f.ch.Conn}
			svc := f.service(Config{})
			svc.ch = &chdb.Conn{Conn: conn}
			run := sourceNamed(svc, c.source)

			for {
				ctx, cancel := context.WithCancel(t.Context())
				conn.reads, conn.cut = 0, cancel
				logs := logsUntil(t, "", nil)
				_, err := run(ctx, projects, at(14, 20, 5))
				cancel()
				if conn.reads <= conn.at {
					break // the source has no more reads
				}
				if !errors.Is(err, context.Canceled) {
					t.Errorf("read %d: error = %v, want the deadline's", conn.at, err)
				}
				if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
					t.Errorf("read %d: %d error lines, want 1:\n%s", conn.at, n, logs)
				}
				conn.at++
			}
			if conn.at < 8 {
				t.Errorf("the source made %d reads, want 8 at least, for a new note and one that grows", conn.at)
			}
		})
	}
}

// A read names every project of its group, and ClickHouse takes 256 KiB of query text by default.
func TestSourcesReadAFullGroup(t *testing.T) {
	f := newFixture(t)
	projects := make([]Project, maxZoneProjects)
	for i := range projects {
		projects[i] = Project{ID: xid.New().String(), Loc: time.UTC}
	}
	for _, src := range f.service(Config{}).sources {
		if _, err := src.run(t.Context(), projects, passNow); err != nil {
			t.Errorf("%s over %d projects: %v", src.name, len(projects), err)
		}
	}
}

// A pass that runs out of time leaves out the sources at its end. New content has the heaviest reads, so it comes behind
// the others that write new notes.
func TestNewContentComesBehindTheOtherNewNotes(t *testing.T) {
	var names []string
	for _, src := range NewService(nil, nil, nil, Config{}).sources {
		names = append(names, src.name)
	}
	if got, want := names[len(names)-2:], []string{"content_launch", "older_traffic_source"}; !slices.Equal(got, want) {
		t.Errorf("the last sources are %q, want %q", got, want)
	}
}

// A pass cut short leaves out the projects it didn't get to. The next pass starts further on, so it isn't always the
// same ones.
func TestEachPassStartsAtAnotherProject(t *testing.T) {
	f := newFixture(t)
	want := []string{f.project(t, ""), f.project(t, ""), f.project(t, "")}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	var first []string
	for i := range want {
		if _, err := f.svc.Pass(t.Context(), passNow.Add(time.Duration(i)*5*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("the source was handed %d projects, want %d", len(got), len(want))
		}
		first = append(first, got[0].ID)
	}
	slices.Sort(first)
	slices.Sort(want)
	if !slices.Equal(first, want) {
		t.Errorf("the passes started at %v, want each of %v", first, want)
	}
}

func TestByZoneSplitsABigZone(t *testing.T) {
	kolkata := mustLoad(t, "Asia/Kolkata")
	var projects []Project
	for i := range 5001 {
		projects = append(projects, Project{ID: fmt.Sprintf("utc%d", i), Loc: time.UTC})
	}
	projects = append(projects, Project{ID: "kolkata", Loc: kolkata})

	seen := map[string]string{} // each project's zone
	for _, z := range byZone(projects) {
		if len(z.ids) > 5000 {
			t.Errorf("a group of %d projects, want 5,000 at most", len(z.ids))
		}
		for _, id := range z.ids {
			seen[id] = z.loc.String()
		}
	}
	if len(seen) != len(projects) || seen["utc0"] != "UTC" || seen["utc5000"] != "UTC" || seen["kolkata"] != "Asia/Kolkata" {
		t.Errorf("%d projects in groups, want all %d, each in its zone", len(seen), len(projects))
	}
}

func TestEachSwitchReadsItsVariable(t *testing.T) {
	for on, want := range map[string]Config{
		"":                                   {},
		"PUG_TRAFFIC_SOURCE_NOTES_ENABLED":   {TrafficSources: true},
		"PUG_TRAFFIC_GAP_NOTES_ENABLED":      {TrafficGaps: true},
		"PUG_MILESTONE_NOTES_ENABLED":        {Milestones: true},
		"PUG_PAGE_LAUNCH_NOTES_ENABLED":      {PageLaunches: true},
		"PUG_CONTENT_LAUNCH_NOTES_ENABLED":   {ContentLaunches: true},
		"PUG_COOKIELESS_SHIFT_NOTES_ENABLED": {CookielessShifts: true},
		"PUG_RELEASE_NOTES_ENABLED":          {Releases: true},
	} {
		var got Config
		if err := envconfig.ProcessWith(t.Context(), &envconfig.Config{
			Target: &got, Lookuper: envconfig.MapLookuper(map[string]string{on: "true"}),
		}); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("with %q on, Config = %+v, want %+v", on, got, want)
		}
	}
}

func TestKeyDigest(t *testing.T) {
	const key = "referrer:news.example.com"
	d := keyDigest(key)
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(d) {
		t.Errorf("keyDigest(%q) = %q, want 12 hex digits", key, d)
	}
	if again := keyDigest(key); again != d {
		t.Errorf("keyDigest(%q) = %q, then %q", key, d, again)
	}
	if other := keyDigest("referrer:other.example.com"); other == d {
		t.Errorf("two keys share the digest %q", d)
	}
}

// Off, note writes nothing and counts what it would write: a note, or more of
// the live one the caller found.
func TestNoteCountsWhatItWouldWrite(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var res Result
	w := sourceWrite(project)
	for _, live := range []*coreannotations.PugNote{nil, {ID: xid.New().String(), Span: w.Span}} {
		w.Live = live
		if err := f.svc.note(t.Context(), false, w, &res); err != nil {
			t.Fatal(err)
		}
	}
	if want := (Result{Written: 1, Extended: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 0 {
		t.Errorf("%d notes stored with the switch off, want none", n)
	}
}

// On, note counts what the writer did: it writes a note, then extends it.
func TestNoteWritesThenExtends(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var res Result
	w := sourceWrite(project)
	if err := f.svc.note(t.Context(), true, w, &res); err != nil {
		t.Fatal(err)
	}
	live, err := f.notes.LivePugNote(t.Context(), project, w.Origin, w.GroupKey, w.EndedAfter)
	if err != nil || live == nil {
		t.Fatalf("LivePugNote = %+v, %v; want the note just written", live, err)
	}
	w.Live = live
	if err := f.svc.note(t.Context(), true, w, &res); err != nil {
		t.Fatal(err)
	}
	if want := (Result{Written: 1, Extended: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 1 {
		t.Errorf("%d notes stored, want one", n)
	}
}

// A note another write made or changed since the pass read the key is skipped,
// not a failure: the next pass reads it again.
func TestNoteSkipsANoteChangedSinceRead(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	w := sourceWrite(project)
	if _, _, err := f.notes.WritePugNote(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	// w read no note: the pass read the key before the write above.
	var res Result
	if err := f.svc.note(t.Context(), true, w, &res); err != nil {
		t.Fatalf("note: %v", err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 1 {
		t.Errorf("%d notes stored, want one", n)
	}
}

// A rebuild that began since the pass read the rollup skips the note, whichever
// source it is.
func TestNoteSkipsAnotherBuildsCounts(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	f.svc.build = "an earlier build"
	var res Result
	if err := f.svc.note(t.Context(), true, sourceWrite(project), &res); err != nil {
		t.Fatal(err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 0 {
		t.Errorf("%d notes stored, want none", n)
	}
}

// A project deleted since the pass read it is skipped, not a failure.
func TestNoteSkipsAProjectGone(t *testing.T) {
	f := newFixture(t)
	var res Result
	if err := f.svc.note(t.Context(), true, sourceWrite(xid.New().String()), &res); err != nil {
		t.Fatalf("note: %v", err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
}

// A group key holds a referrer domain, which a client sent, and a log is out
// of reach of any erasure: note logs the key's digest instead.
func TestNoteLogsTheKeysDigest(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var res Result
	for _, on := range []bool{false, true} {
		if err := f.svc.note(t.Context(), on, sourceWrite(project), &res); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(logs.String(), keyDigest("referrer:news.example.com")); got != 2 {
		t.Errorf("the key's digest is in %d log lines, want 2:\n%s", got, logs.String())
	}
	if strings.Contains(logs.String(), "news.example.com") {
		t.Errorf("the key is in the log:\n%s", logs.String())
	}
}

// A step that the deadline stops has said so. A ClickHouse read says it by the timeout of its connection, which has the
// pass's deadline too, or by the context's error, whichever comes first.
func TestCutShortIsSaidOnce(t *testing.T) {
	over, cancel := context.WithCancel(t.Context())
	cancel()
	refused := errors.New("refused")
	for _, c := range []struct {
		name string
		ctx  context.Context
		errs []error
		want int
	}{
		{"in time, with a failure", t.Context(), []error{refused}, 1},
		{"between steps", over, nil, 1},
		{"between steps, after a failure", over, []error{refused}, 2},
		{"during a step", over, []error{refused, fmt.Errorf("write note: %w", context.DeadlineExceeded)}, 2},
		{"during a read, by its connection", over, []error{errors.Join(refused, &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded})}, 1},
	} {
		if got := cutShort(c.ctx, "the test", c.errs); len(got) != c.want {
			t.Errorf("%s: %d errors, want %d: %v", c.name, len(got), c.want, got)
		}
	}
}
