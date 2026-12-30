package notes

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

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/cookieless"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// shiftNow is when most cookieless shift tests' pass runs: 10:00 UTC on March
// 20, whose last two whole days are March 18 and 19.
var shiftNow = at(20, 10, 0)

// mixedDays gives n visitors on each March day from first to last, over 08:00
// to 20:00 UTC, each new to the project, the first withoutCookies of each day's
// with a cookieless id.
func mixedDays(project string, n, withoutCookies, first, last int) []testutil.Event {
	var events []testutil.Event
	for d := first; d <= last; d++ {
		events = append(events, mixed(project, n, withoutCookies, at(d, 8, 0), 12*time.Hour)...)
	}
	return events
}

// mixed gives n visitors over [from, from+over), each new to the project, the
// first withoutCookies of them with a cookieless id.
func mixed(project string, n, withoutCookies int, from time.Time, over time.Duration) []testutil.Event {
	events := visits(project, fmt.Sprintf("day%d", from.Unix()), n, from, over, "")
	for i := range withoutCookies {
		events[i].DistinctID = cookieless.IDPrefix + events[i].DistinctID
	}
	return events
}

// shiftsOn is f's Service with the cookieless shift switch on.
func (f *fixture) shiftsOn() *Service {
	return f.service(Config{CookielessShifts: true})
}

// shiftPass runs svc's pass at now, and returns what the cookieless shift
// source did.
func shiftPass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	return passOf(t, svc, "cookieless_shift", now)
}

// storedShift is a cookieless shift note as stored.
type storedShift struct {
	id, groupKey, text, emoji, category string
	start, end                          time.Time
	deleted                             bool
	details                             *annotationsv1.CookielessShiftDetails
}

// shiftNotes returns the project's cookieless shift notes, dismissed ones too,
// oldest first.
func (f *fixture) shiftNotes(t *testing.T, project string) []storedShift {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select id, group_key, text, emoji, category, start_time, end_time, delete_time is not null, details
		from annotations where project_id = $1 and origin = 'ORIGIN_COOKIELESS_SHIFT' order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedShift
	for rows.Next() {
		var (
			n       storedShift
			details []byte
		)
		if err := rows.Scan(&n.id, &n.groupKey, &n.text, &n.emoji, &n.category, &n.start, &n.end, &n.deleted, &details); err != nil {
			t.Fatal(err)
		}
		n.details = &annotationsv1.CookielessShiftDetails{}
		if err := protojson.Unmarshal(details, n.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkShiftDays fails unless the project has a cookieless shift note for each
// of the UTC March days given, and no other.
func (f *fixture) checkShiftDays(t *testing.T, project string, days ...int) []storedShift {
	t.Helper()
	got := f.shiftNotes(t, project)
	if len(got) != len(days) {
		t.Fatalf("%d cookieless shift notes, want %d: %+v", len(got), len(days), got)
	}
	for i, d := range days {
		if !got[i].start.Equal(at(d, 0, 0)) || !got[i].end.Equal(at(d+1, 0, 0)) {
			t.Errorf("note %d spans [%s, %s), want March %d", i, got[i].start.UTC(), got[i].end.UTC(), d)
		}
	}
	return got
}

func TestCookielessShiftIsNoted(t *testing.T) {
	f := newFixture(t)
	p, steady, idle := f.project(t, ""), f.project(t, ""), f.project(t, "")
	f.insert(t, append(mixedDays(p, 20, 1, 4, 17), mixedDays(p, 25, 15, 18, 19)...)...)
	f.insert(t, mixedDays(steady, 20, 12, 4, 19)...)

	svc := f.shiftsOn()
	if res := shiftPass(t, svc, at(19, 23, 55)); res != (Result{}) {
		t.Errorf("before its second day is over: result = %+v, want nothing", res)
	}
	if res, want := shiftPass(t, svc, at(20, 0, 0)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("once it is over: result = %+v, want %+v", res, want)
	}
	f.insert(t, append(mixed(p, 5, 0, at(17, 22, 0), time.Hour), mixed(p, 5, 5, at(18, 22, 0), time.Hour)...)...)
	if res := shiftPass(t, svc, shiftNow); res != (Result{}) {
		t.Errorf("once more visitors of its days came in: result = %+v, want nothing", res)
	}

	n := f.checkShiftDays(t, p, 18)[0]
	if want := "From Mar 18, 60% of visitors are cookieless, up from 5%. Without them, visitors went from about 19 to 10 a day; " +
		"with them, from 20 to 25. The consent banner or SDK setup may have changed."; n.text != want {
		t.Errorf("text = %q, want %q", n.text, want)
	}
	details := annotationsv1.CookielessShiftDetails_builder{
		VisitorCount:                   proto.Int64(50),
		CookielessVisitorCount:         proto.Int64(30),
		PreviousVisitorCount:           proto.Int64(280),
		PreviousCookielessVisitorCount: proto.Int64(14),
		PreviousDayCount:               proto.Int32(14),
	}.Build()
	if !proto.Equal(n.details, details) {
		t.Errorf("details = %v, want %v", n.details, details)
	}
	if n.groupKey != cookielessShiftKey || n.emoji != string(rune(0x1F36A)) || n.category != commonannotationsv1.Category_CATEGORY_DATA.String() {
		t.Errorf("group key %q, emoji %q, category %s; want %q, a cookie and data", n.groupKey, n.emoji, n.category, cookielessShiftKey)
	}
	f.checkShiftDays(t, steady)
	f.checkShiftDays(t, idle)
}

func TestCookielessShiftBackIsItsOwnNote(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, append(mixedDays(p, 25, 0, 4, 17), mixedDays(p, 25, 15, 18, 21)...)...)
	svc := f.shiftsOn()
	shiftPass(t, svc, shiftNow)
	first := f.checkShiftDays(t, p, 18)[0]

	f.insert(t, mixedDays(p, 25, 0, 22, 23)...)
	if res, want := shiftPass(t, svc, at(24, 10, 0)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	got := f.checkShiftDays(t, p, 18, 22)
	if got[0].id != first.id || got[0].text != first.text {
		t.Errorf("the first note became %+v, want it as it was: %+v", got[0], first)
	}
	// Only the three days since the first note's are the days before.
	if n := got[1].details.GetPreviousDayCount(); n != 3 {
		t.Errorf("%d days before, want 3", n)
	}
	if want := "From Mar 22, 0% of visitors are cookieless, down from 60%. Without them, visitors went from about 10 to 25 a day; " +
		"with them, from 25 to 25. The consent banner or SDK setup may have changed."; got[1].text != want {
		t.Errorf("text = %q, want %q", got[1].text, want)
	}
}

func TestTwoShiftsInAWeekNoPassSaw(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, append(mixedDays(p, 25, 0, 4, 17), append(mixedDays(p, 25, 15, 18, 20), mixedDays(p, 25, 0, 21, 22)...)...)...)
	if res, want := shiftPass(t, f.shiftsOn(), at(23, 10, 0)), (Result{Candidates: 2, Written: 2}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	f.checkShiftDays(t, p, 18, 21)
}

// A pass looks for shifts after a project's last note only. So when a note fails, the project's later shifts wait for the
// next pass too, and other projects' shifts don't.
func TestShiftWhoseNoteFailsIsNotedNextTime(t *testing.T) {
	f := newFixture(t)
	p, other := f.project(t, ""), f.project(t, "")
	f.insert(t, append(mixedDays(p, 25, 0, 4, 17), append(mixedDays(p, 25, 15, 18, 20), mixedDays(p, 25, 0, 21, 22)...)...)...)
	f.insert(t, append(mixedDays(other, 25, 0, 4, 17), mixedDays(other, 25, 15, 18, 22)...)...)
	svc := f.shiftsOn()

	refuse := fmt.Sprintf(`alter table annotations add constraint refused
		check (project_id <> '%s' or start_time <> '2026-03-18T00:00:00Z')`, p)
	if _, err := f.pg.Exec(t.Context(), refuse); err != nil {
		t.Fatal(err)
	}
	projects := []Project{{ID: p, Loc: time.UTC}, {ID: other, Loc: time.UTC}}
	if res, err := svc.cookielessShifts(t.Context(), projects, at(23, 10, 0)); err == nil || res.Written != 1 {
		t.Errorf("a note refused: result = %+v, error = %v; want the other project's note alone, and an error", res, err)
	}
	f.checkShiftDays(t, p)
	f.checkShiftDays(t, other, 18)

	if _, err := f.pg.Exec(t.Context(), "alter table annotations drop constraint refused"); err != nil {
		t.Fatal(err)
	}
	if res, want := shiftPass(t, svc, at(23, 10, 5)), (Result{Candidates: 2, Written: 2}); res != want {
		t.Errorf("the next pass: result = %+v, want %+v", res, want)
	}
	f.checkShiftDays(t, p, 18, 21)
}

func TestShiftIsNotedUpToAWeekLate(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name string
		now  time.Time
		days []int
	}{
		{"seven days after its second day", at(26, 10, 0), []int{18}},
		{"eight days after", at(27, 10, 0), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, append(mixedDays(p, 25, 0, 4, 17), mixedDays(p, 25, 15, 18, 25)...)...)
			if res := shiftPass(t, f.shiftsOn(), c.now); res.Written != len(c.days) {
				t.Errorf("result = %+v, want %d written", res, len(c.days))
			}
			f.checkShiftDays(t, p, c.days...)
		})
	}
}

func TestDismissedShiftIsNotWrittenAgain(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, append(mixedDays(p, 25, 0, 4, 17), mixedDays(p, 25, 15, 18, 19)...)...)
	svc := f.shiftsOn()
	shiftPass(t, svc, shiftNow)
	n := f.checkShiftDays(t, p, 18)[0]
	if err := f.notes.Delete(t.Context(), p, n.id, ""); err != nil {
		t.Fatal(err)
	}
	if res := shiftPass(t, svc, shiftNow.Add(5*time.Minute)); res != (Result{}) {
		t.Errorf("result = %+v, want nothing", res)
	}
	if got := f.checkShiftDays(t, p, 18)[0]; got.id != n.id || !got.deleted {
		t.Errorf("note = %+v, want the dismissed one", got)
	}
}

func TestShiftIsJudgedOnTheProjectsDays(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	// 19:00 UTC is 00:30 the next day in Kolkata, so these are its March 4 to 17, then 18 and 19.
	events := append(mixed(p, 25, 15, at(17, 19, 0), time.Hour), mixed(p, 25, 15, at(18, 19, 0), time.Hour)...)
	for d := 3; d <= 16; d++ {
		events = append(events, mixed(p, 25, 0, at(d, 19, 0), time.Hour)...)
	}
	f.insert(t, events...)

	svc := f.shiftsOn()
	if res := shiftPass(t, svc, at(19, 18, 25)); res != (Result{}) {
		t.Errorf("at 23:55 on March 19: result = %+v, want nothing", res)
	}
	if res := shiftPass(t, svc, at(19, 18, 30)); res.Written != 1 {
		t.Errorf("at midnight: result = %+v, want 1 written", res)
	}
	got := f.shiftNotes(t, p)
	if len(got) != 1 {
		t.Fatalf("%d cookieless shift notes, want 1", len(got))
	}
	if !got[0].start.Equal(at(17, 18, 30)) || !got[0].end.Equal(at(18, 18, 30)) {
		t.Errorf("note spans [%s, %s), want March 18 in Kolkata", got[0].start.UTC(), got[0].end.UTC())
	}
	if want := "From Mar 18, "; got[0].text[:len(want)] != want {
		t.Errorf("text = %q, want it to start with %q", got[0].text, want)
	}
}

// A project whose zone changes has other days from then on, on both sides of its note.
func TestZoneChangeMakesNoSecondShift(t *testing.T) {
	f := newFixture(t)
	for _, zone := range []string{"Asia/Kolkata", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, append(mixedDays(p, 60, 0, 4, 17), mixedDays(p, 60, 60, 18, 24)...)...)
			svc := f.shiftsOn()
			shiftPass(t, svc, shiftNow)
			if _, err := f.pg.Exec(t.Context(), "update projects set reporting_timezone = $1 where id = $2", zone, p); err != nil {
				t.Fatal(err)
			}
			for d := 20; d <= 25; d++ {
				if res := shiftPass(t, svc, at(d, 23, 0)); res != (Result{}) {
					t.Errorf("on March %d: result = %+v, want nothing", d, res)
				}
			}
			f.checkShiftDays(t, p, 18)
		})
	}
}

func TestTaggedBotsMakeNoShift(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, mixedDays(p, 25, 0, 4, 19)...)
	f.insert(t, tagged(mixed(p, 100, 100, at(18, 9, 0), time.Hour), autoprop.PropBot, "true")...)
	f.insert(t, tagged(mixed(p, 100, 100, at(19, 9, 0), time.Hour), autoprop.PropBot, "true")...)
	if res := shiftPass(t, f.shiftsOn(), shiftNow); res != (Result{}) {
		t.Errorf("result = %+v, want nothing", res)
	}
	f.checkShiftDays(t, p)
}

// Cookieless visitors who come in between the source's two reads are among all visitors, but not yet among the
// cookieless ones, so those never outnumber them.
func TestVisitorsBetweenTheReadsOfAShift(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, append(mixedDays(p, 25, 0, 4, 17), mixedDays(p, 25, 25, 18, 19)...)...)
	svc := f.shiftsOn()
	svc.ch = &chdb.Conn{Conn: &cutConn{Conn: f.ch.Conn, at: 1, cut: func() {
		f.insert(t, mixed(p, 5, 5, at(19, 22, 0), time.Hour)...)
	}}}
	if _, err := svc.cookielessShifts(t.Context(), []Project{{ID: p, Loc: time.UTC}}, shiftNow); err != nil {
		t.Fatal(err)
	}
	d := f.checkShiftDays(t, p, 18)[0].details
	if d.GetCookielessVisitorCount() != 50 || d.GetVisitorCount() != 55 {
		t.Errorf("%d cookieless of %d visitors, want 50 of 55", d.GetCookielessVisitorCount(), d.GetVisitorCount())
	}
}

func TestShiftSwitchOffWritesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, append(mixedDays(p, 25, 0, 4, 17), mixedDays(p, 25, 15, 18, 19)...)...)
	if res, want := shiftPass(t, f.svc, shiftNow), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("result = %+v, want the note it would write counted: %+v", res, want)
	}
	f.checkShiftDays(t, p)
}

// Every read after the deadline fails too, so the source stops there and says so once. When a step fails of the deadline,
// that is the error. The one note it got to is of the first project it was handed, here the one with the higher id.
func TestShiftsStopAtTheDeadline(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name    string
		read    int    // the read the deadline passes at, from 1, or 0 for none
		until   string // the log line it passes at, or "" for none. With neither, it passes before the source runs.
		during  bool   // whether the first note's write is still waiting for a lock at the deadline
		written int
	}{
		{"before the first zone", 0, "", false, 0},
		{"during the read of the cookieless visitors", 1, "", false, 0},
		{"during the read of all visitors", 2, "", false, 0},
		{"after the first note", 0, "pug note", false, 1},
		{"during the first note's write", 0, "pug note", true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var projects []Project
			var events []testutil.Event
			for _, zone := range []string{"UTC", "UTC", "Europe/London"} {
				p := f.project(t, zone)
				events = slices.Concat(events, mixedDays(p, 25, 0, 4, 17), mixedDays(p, 25, 15, 18, 19))
				projects = append(projects, Project{ID: p, Loc: mustLoad(t, zone)})
			}
			f.insert(t, events...)
			slices.Reverse(projects[:2])

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.read == 0 && c.until == "" {
				cancel()
			}
			if c.during {
				tx, err := f.pg.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
				if _, err := tx.Exec(t.Context(), "lock table annotations in exclusive mode"); err != nil {
					t.Fatal(err)
				}
				defer time.AfterFunc(time.Second, cancel).Stop()
			}
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(onLine{Handler: slog.NewTextHandler(&logs, nil), msg: c.until, do: cancel}))
			t.Cleanup(func() { slog.SetDefault(prev) })
			svc := f.shiftsOn()
			svc.ch = &chdb.Conn{Conn: &cutConn{Conn: f.ch.Conn, at: c.read - 1, cut: cancel}}
			res, err := svc.cookielessShifts(ctx, projects, shiftNow)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the deadline's", err)
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("%d error lines, want 1:\n%s", n, logs.String())
			}
			if res.Written != c.written {
				t.Errorf("%d notes written, want %d", res.Written, c.written)
			}
			if c.written > 0 && !strings.Contains(logs.String(), `msg="pug note" project_id=`+projects[0].ID) {
				t.Errorf("the note isn't of %s, the first project handed over:\n%s", projects[0].ID, logs.String())
			}
		})
	}
}

// A device whose clock is wrong can date an event before the project existed. The days in between have no visitors
// because there was no project, so they aren't days before a shift.
func TestDaysBeforeTheProjectAreNotDaysBeforeAShift(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.createdAt(t, p, at(11, 6, 0))
	f.insert(t, mixedDays(p, 1, 0, 5, 5)...)
	f.insert(t, append(mixedDays(p, 20, 1, 11, 17), mixedDays(p, 25, 15, 18, 19)...)...)

	shiftPass(t, f.shiftsOn(), shiftNow)
	d := f.checkShiftDays(t, p, 18)[0].details
	if d.GetPreviousDayCount() != 7 || d.GetPreviousVisitorCount() != 140 {
		t.Errorf("judged against %d visitors in %d days, want the 140 in the project's own 7", d.GetPreviousVisitorCount(), d.GetPreviousDayCount())
	}
}
