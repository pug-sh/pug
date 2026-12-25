package notes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/releases"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// release stores a new version of one of project's websites or apps, as the reader does, and returns its id.
func (f *fixture) release(t *testing.T, project string, v releases.Release) string {
	t.Helper()
	id := xid.New().String()
	version, visitors, platformVisitors := v.Version, &v.Visitors, &v.PlatformVisitors
	if v.Kind == releases.Website {
		version, visitors, platformVisitors = id[:16], nil, nil
	}
	var adopted *time.Time
	if !v.Adopted.IsZero() {
		adopted = &v.Adopted
	}
	if _, err := f.pg.Exec(t.Context(), `insert into releases
		(id, project_id, kind, target, version, after_time, seen_time, last_seen_time, adopted_time, visitor_count, platform_visitor_count)
		values ($1, $2, $3, $4, $5, $6, $7, $7, $8, $9, $10)`,
		id, project, v.Kind, v.Target, version, v.After, v.Seen, adopted, visitors, platformVisitors); err != nil {
		t.Fatal(err)
	}
	return id
}

// releasesOn is f's Service with the switch for new versions on.
func (f *fixture) releasesOn() *Service { return f.service(Config{Releases: true}) }

// releasePass runs svc's pass at now, and returns what the source of new versions did.
func releasePass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	res, err := svc.Pass(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return res["release"]
}

// storedRelease is a note about a new version as stored.
type storedRelease struct {
	id, groupKey, text, emoji, category string
	start, end                          time.Time
	deleted                             bool
	details                             *annotationsv1.ReleaseDetails
}

// releaseNotes returns the project's notes about new versions, dismissed ones too, oldest first, and fails unless there
// are n.
func (f *fixture) releaseNotes(t *testing.T, project string, n int) []storedRelease {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select id, group_key, text, emoji, category, start_time, end_time, delete_time is not null, details
		from annotations where project_id = $1 and origin = 'ORIGIN_RELEASE' order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (n storedRelease, err error) {
		var details []byte
		if err := row.Scan(&n.id, &n.groupKey, &n.text, &n.emoji, &n.category, &n.start, &n.end, &n.deleted, &details); err != nil {
			return n, err
		}
		n.details = &annotationsv1.ReleaseDetails{}
		return n, protojson.Unmarshal(details, n.details)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("%d notes about new versions, want %d: %+v", len(got), n, got)
	}
	return got
}

func checkRelease(t *testing.T, n storedRelease, start, end time.Time, text string) {
	t.Helper()
	if !n.start.Equal(start) || !n.end.Equal(end) {
		t.Errorf("the note spans [%s, %s), want [%s, %s)", n.start.In(ist), n.end.In(ist), start, end)
	}
	if n.text != text {
		t.Errorf("text = %q, want %q", n.text, text)
	}
}

func TestWebsiteNoteGrowsThroughItsDay(t *testing.T) {
	f := newFixture(t)
	p, other := f.project(t, "Asia/Kolkata"), f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()

	f.release(t, p, site("app.example.com", july(9, 8, 57)))
	if res, want := releasePass(t, svc, july(9, 9, 0)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("the first version: result = %+v, want %+v", res, want)
	}
	first := f.releaseNotes(t, p, 1)[0]
	checkRelease(t, first, july(9, 8, 42), july(9, 8, 57), "New version of app.example.com, seen at 08:57.")
	if first.groupKey != "website:app.example.com:2026-07-09" || first.emoji != string(rune(0x1F4E6)) || first.category != commonannotationsv1.Category_CATEGORY_RELEASE.String() {
		t.Errorf("group key %q, emoji %q, category %s; want the site's and its day's, a package and a release", first.groupKey, first.emoji, first.category)
	}
	if res, want := releasePass(t, svc, july(9, 9, 5)), (Result{Candidates: 1}); res != want {
		t.Errorf("with nothing new: result = %+v, want %+v", res, want)
	}

	f.release(t, p, site("app.example.com", july(9, 18, 40)))
	if res, want := releasePass(t, svc, july(9, 18, 45)), (Result{Candidates: 1, Extended: 1}); res != want {
		t.Errorf("the second version: result = %+v, want %+v", res, want)
	}
	second := f.releaseNotes(t, p, 1)[0]
	checkRelease(t, second, july(9, 8, 42), july(9, 18, 40), "2 new versions of app.example.com, 08:57 to 18:40.")
	want := annotationsv1.ReleaseDetails_builder{Website: annotationsv1.WebsiteRelease_builder{
		Hostname: proto.String("app.example.com"), VersionCount: proto.Int64(2),
	}.Build()}.Build()
	if second.id != first.id || !proto.Equal(second.details, want) {
		t.Errorf("note %s with %v, want %s with %v", second.id, second.details, first.id, want)
	}

	f.release(t, p, site("app.example.com", july(10, 0, 20)))
	if res, want := releasePass(t, svc, july(10, 0, 25)), (Result{Candidates: 2, Written: 1}); res != want {
		t.Errorf("a version after midnight: result = %+v, want %+v", res, want)
	}
	notes := f.releaseNotes(t, p, 2)
	checkRelease(t, notes[0], july(9, 8, 42), july(9, 18, 40), "2 new versions of app.example.com, 08:57 to 18:40.")
	checkRelease(t, notes[1], july(10, 0, 5), july(10, 0, 20), "New version of app.example.com, seen at 00:20.")
	f.releaseNotes(t, other, 0)
}

// The reader goes on counting an app's version for a day, and each platform that gets it joins its note, which stays
// where it was. A platform that gets it over 28 days later has a note of its own, under the same key.
func TestAppNoteFollowsItsVersion(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	android := app("android", "2.4.0", july(1, 11, 0))
	android.Visitors, android.PlatformVisitors = 20, 180
	id := f.release(t, p, android)
	if res, want := releasePass(t, svc, july(1, 11, 5)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("on Android: result = %+v, want %+v", res, want)
	}
	first := f.releaseNotes(t, p, 1)[0]
	checkRelease(t, first, july(1, 10, 45), july(1, 11, 0), "Version 2.4.0 on Android. 20 of 180 people had it in its first day.")

	if _, err := f.pg.Exec(t.Context(), "update releases set visitor_count = 214, platform_visitor_count = 1840 where id = $1", id); err != nil {
		t.Fatal(err)
	}
	if res, want := releasePass(t, svc, july(2, 10, 0)), (Result{Candidates: 1, Extended: 1}); res != want {
		t.Errorf("counted again: result = %+v, want %+v", res, want)
	}
	checkRelease(t, f.releaseNotes(t, p, 1)[0], july(1, 10, 45), july(1, 11, 0), "Version 2.4.0 on Android. 214 of 1,840 people had it in its first day.")

	f.release(t, p, few("ios", "2.4.0", july(3, 16, 0)))
	if res, want := releasePass(t, svc, july(3, 16, 5)), (Result{Candidates: 1, Extended: 1}); res != want {
		t.Errorf("on iOS two days later: result = %+v, want %+v", res, want)
	}
	n := f.releaseNotes(t, p, 1)[0]
	checkRelease(t, n, july(1, 10, 45), july(1, 11, 0), "Version 2.4.0 on Android from Jul 1 and iOS from Jul 3.")
	platforms := n.details.GetApp().GetPlatforms()
	if n.id != first.id || n.groupKey != "app:2.4.0" || len(platforms) != 2 || !proto.Equal(platforms[1].GetReleaseTime(), timestamppb.New(july(3, 16, 0))) {
		t.Errorf("note %s under %q with %v, want %s under app:2.4.0 with both platforms", n.id, n.groupKey, n.details, first.id)
	}

	f.release(t, p, app("macos", "2.4.0", july(30, 9, 0)))
	if res, want := releasePass(t, svc, july(30, 9, 5)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("on macOS 29 days later: result = %+v, want %+v", res, want)
	}
	notes := f.releaseNotes(t, p, 2)
	checkRelease(t, notes[0], july(1, 10, 45), july(1, 11, 0), "Version 2.4.0 on Android from Jul 1 and iOS from Jul 3.")
	checkRelease(t, notes[1], july(30, 8, 45), july(30, 9, 0), "Version 2.4.0 on macOS. 214 of 1,840 people had it in its first day.")
}

// A third of a platform's people can take 28 days to get a version. Its note then says where it went out, and names every
// platform it is on.
func TestAppNoteWaitsForAThird(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	android := f.release(t, p, few("android", "2.4.0", july(1, 9, 0)))
	f.release(t, p, few("ios", "2.4.0", july(3, 9, 0)))
	if res := releasePass(t, svc, july(3, 9, 5)); res != (Result{}) {
		t.Errorf("before a third: result = %+v, want nothing", res)
	}
	f.releaseNotes(t, p, 0)

	if _, err := f.pg.Exec(t.Context(), "update releases set adopted_time = $2, last_seen_time = $2 where id = $1", android, july(29, 9, 0)); err != nil {
		t.Fatal(err)
	}
	// The last pass that judges it. Pug first saw the version almost 30 days earlier.
	if res, want := releasePass(t, svc, july(30, 23, 55)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("after a third: result = %+v, want %+v", res, want)
	}
	checkRelease(t, f.releaseNotes(t, p, 1)[0], july(1, 8, 45), july(1, 9, 0), "Version 2.4.0 on Android from Jul 1 and iOS from Jul 3.")
}

// noteByHand puts a release note about version 2.4.0 of project's app into the database, as an operator can, and returns its id.
func (f *fixture) noteByHand(t *testing.T, project string, start, end time.Time) string {
	t.Helper()
	id, _, err := f.notes.WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID: project, Origin: annotationsv1.Origin_ORIGIN_RELEASE, GroupKey: "app:2.4.0", EndedAfter: start,
		Span: coreannotations.Span{Start: start, End: end}, Text: "Version 2.4.0",
		Details:  annotationsv1.ReleaseDetails_builder{App: annotationsv1.AppRelease_builder{Version: proto.String("2.4.0")}.Build()}.Build(),
		Category: commonannotationsv1.Category_CATEGORY_RELEASE,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A version that has a release note gets no second one, even if pug didn't write the first: an operator can put one into the
// database, for a version from before pug looked, and it may say another time.
func TestVersionWithANoteGetsNoSecond(t *testing.T) {
	f := newFixture(t)
	svc := f.releasesOn()
	for _, c := range []struct {
		name       string
		start, end time.Time
		deleted    bool
		first      time.Time // when another platform got the version, or zero
		want       string    // its text after the pass
	}{
		{name: "by hand, at the same time", start: july(9, 10, 45), end: july(9, 11, 0), want: "Version 2.4.0 on Android. 214 of 1,840 people had it in its first day."},
		{name: "by hand, within its time", start: july(9, 10, 50), end: july(9, 10, 55), want: "Version 2.4.0 on Android. 214 of 1,840 people had it in its first day."},
		{name: "by hand, minutes before", start: july(9, 10, 40), end: july(9, 10, 50), want: "Version 2.4.0"},
		{name: "by hand, minutes after", start: july(9, 11, 0), end: july(9, 11, 10), want: "Version 2.4.0"},
		{name: "by hand, two weeks before", start: july(9, 11, 0).AddDate(0, 0, -14), end: july(9, 12, 0).AddDate(0, 0, -14), want: "Version 2.4.0"},
		{name: "by hand, and deleted", start: july(9, 10, 40), end: july(9, 10, 50), deleted: true, want: "Version 2.4.0"},
		{name: "by a pug that had it start days before", start: july(1, 9, 0), end: july(9, 11, 0), want: "Version 2.4.0"},
		{name: "by hand, nine days before, and 24 after another platform", start: july(9, 11, 0).AddDate(0, 0, -9), end: july(9, 12, 0).AddDate(0, 0, -9),
			first: july(9, 11, 0).AddDate(0, 0, -33), want: "Version 2.4.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "Asia/Kolkata")
			id := f.noteByHand(t, p, c.start, c.end)
			if !c.first.IsZero() {
				f.release(t, p, few("ios", "2.4.0", c.first))
			}
			if c.deleted {
				if err := f.notes.Delete(t.Context(), p, id, ""); err != nil {
					t.Fatal(err)
				}
			}
			f.release(t, p, app("android", "2.4.0", july(9, 11, 0)))
			if _, err := svc.newVersions(t.Context(), []Project{{ID: p, Loc: ist}}, july(9, 11, 5)); err != nil {
				t.Fatal(err)
			}
			if n := f.releaseNotes(t, p, 1)[0]; n.id != id || n.text != c.want || n.deleted != c.deleted {
				t.Errorf("note %s %q, deleted %t; want %s %q, deleted %t", n.id, n.text, n.deleted, id, c.want, c.deleted)
			}
		})
	}
}

// A version gets a note of its own on a platform that it reaches more than 28 days after the first. A note that an operator put in
// for the first, dated days later, keeps no other away.
func TestNoteByHandKeepsNoLaterOneAway(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	f.noteByHand(t, p, july(10, 9, 0), july(10, 10, 0))

	f.release(t, p, thirdAt(few("android", "2.4.0", july(1, 11, 0)), july(12, 9, 0)))
	if res, want := releasePass(t, svc, july(12, 9, 5)), (Result{Candidates: 1}); res != want {
		t.Errorf("on Android: result = %+v, want %+v", res, want)
	}
	august3 := july(34, 9, 0)
	f.release(t, p, app("ios", "2.4.0", august3))
	if res, want := releasePass(t, svc, august3.Add(5*time.Minute)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("on iOS: result = %+v, want %+v", res, want)
	}
	checkRelease(t, f.releaseNotes(t, p, 2)[1], august3.Add(-15*time.Minute), august3, "Version 2.4.0 on iOS. 214 of 1,840 people had it in its first day.")
}

// A person's note can say anything, so it never keeps pug's away.
func TestPersonNoteKeepsNoReleaseNoteAway(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	if _, err := f.pg.Exec(t.Context(), `insert into annotations (id, project_id, start_time, end_time, text, origin, category)
		values ($1, $2, $3, $4, 'Version 2.4.0 on Android', 'ORIGIN_PERSON', 'CATEGORY_RELEASE')`,
		xid.New().String(), p, july(9, 10, 45), july(9, 11, 0)); err != nil {
		t.Fatal(err)
	}
	f.release(t, p, app("android", "2.4.0", july(9, 11, 0)))
	if res, want := releasePass(t, f.releasesOn(), july(9, 11, 5)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	checkRelease(t, f.releaseNotes(t, p, 1)[0], july(9, 10, 45), july(9, 11, 0), "Version 2.4.0 on Android. 214 of 1,840 people had it in its first day.")
}

// On Android on July 1, iOS on July 29 and macOS on July 30, a version has two notes. While the reader still counts who got it
// on iOS, those counts go into the older, though the newer is live too.
func TestOlderAppNoteFollowsItsCounts(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	f.release(t, p, app("android", "2.4.0", july(1, 11, 0)))
	ios := f.release(t, p, app("ios", "2.4.0", july(29, 16, 0)))
	f.release(t, p, app("macos", "2.4.0", july(30, 9, 0)))
	if res, want := releasePass(t, svc, july(30, 9, 5)), (Result{Candidates: 2, Written: 2}); res != want {
		t.Fatalf("the first pass: result = %+v, want %+v", res, want)
	}
	before := f.releaseNotes(t, p, 2)
	if _, err := f.pg.Exec(t.Context(), "update releases set visitor_count = 640, platform_visitor_count = 2100 where id = $1", ios); err != nil {
		t.Fatal(err)
	}
	if res, want := releasePass(t, svc, july(30, 9, 10)), (Result{Candidates: 2, Extended: 1}); res != want {
		t.Errorf("counted again: result = %+v, want %+v", res, want)
	}
	after := f.releaseNotes(t, p, 2)
	checkRelease(t, after[0], july(1, 10, 45), july(1, 11, 0), "Version 2.4.0 on Android from Jul 1 and iOS from Jul 29.")
	if got := after[0].details.GetApp().GetPlatforms(); after[0].id != before[0].id || len(got) != 2 || got[1].GetVisitorCount() != 640 || got[1].GetPlatformVisitorCount() != 2100 {
		t.Errorf("the older note %s has %v, want %s with 640 of 2100 people on iOS", after[0].id, got, before[0].id)
	}
	if after[1].id != before[1].id || !proto.Equal(after[1].details, before[1].details) {
		t.Errorf("the newer note = %+v, want it as it was: %+v", after[1], before[1])
	}
}

// A version reaches five platforms, four of them 28 days apart, so its first two notes have two each. When it reaches the
// fifth, its first day is too long ago for the usual read, and Windows is still in the second note, not in a third with Linux.
func TestAppNotesKeepTheirPlatforms(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	seen := func(days int) time.Time { return july(1, 9, 0).AddDate(0, 0, days) }
	for _, v := range []releases.Release{
		app("android", "2.4.0", seen(0)), app("ios", "2.4.0", seen(28)), app("macos", "2.4.0", seen(56)), app("windows", "2.4.0", seen(84)),
		app("linux", "2.4.0", seen(88)),
	} {
		f.release(t, p, v)
		releasePass(t, svc, v.Seen.Add(5*time.Minute))
	}
	notes := f.releaseNotes(t, p, 3)
	checkRelease(t, notes[0], seen(0).Add(-15*time.Minute), seen(0), "Version 2.4.0 on Android from Jul 1 and iOS from Jul 29.")
	checkRelease(t, notes[1], seen(56).Add(-15*time.Minute), seen(56), "Version 2.4.0 on macOS from Aug 26 and Windows from Sep 23.")
	checkRelease(t, notes[2], seen(88).Add(-15*time.Minute), seen(88), "Version 2.4.0 on Linux. 214 of 1,840 people had it in its first day.")
}

// By a project's new zone, a day can begin before the note that pug wrote about it. The note is still that day's, so it grows
// to the front and there is no second one.
func TestWebsiteNoteGrowsToTheFrontInAnotherZone(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	f.release(t, p, site("app.example.com", july(8, 20, 30))) // 01:00 on the 9th in Sydney
	f.release(t, p, site("app.example.com", july(9, 9, 0)))
	if res, want := releasePass(t, svc, july(9, 9, 5)), (Result{Candidates: 2, Written: 2}); res != want {
		t.Fatalf("in Kolkata: result = %+v, want %+v", res, want)
	}
	if _, err := f.pg.Exec(t.Context(), "update projects set reporting_timezone = 'Australia/Sydney' where id = $1", p); err != nil {
		t.Fatal(err)
	}
	if res, want := releasePass(t, svc, july(9, 9, 10)), (Result{Candidates: 1, Extended: 1}); res != want {
		t.Errorf("in Sydney: result = %+v, want %+v", res, want)
	}
	for _, n := range f.releaseNotes(t, p, 2) {
		if n.groupKey == "website:app.example.com:2026-07-09" {
			checkRelease(t, n, july(8, 20, 15), july(9, 9, 0), "2 new versions of app.example.com, 01:00 to 13:30.")
		} else {
			checkRelease(t, n, july(8, 20, 15), july(8, 20, 30), "New version of app.example.com, seen at 20:30.")
		}
	}
}

// A project whose zone changes has its versions on other days. A note never shrinks, so the day's stays as it was.
func TestWebsiteNoteKeepsItsTimesInAnotherZone(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	f.release(t, p, site("app.example.com", july(9, 9, 0)))
	f.release(t, p, site("app.example.com", july(9, 20, 0)))
	releasePass(t, svc, july(9, 20, 5))
	f.releaseNotes(t, p, 1)
	if _, err := f.pg.Exec(t.Context(), "update projects set reporting_timezone = 'Australia/Sydney' where id = $1", p); err != nil {
		t.Fatal(err)
	}
	if res, want := releasePass(t, svc, july(9, 20, 10)), (Result{Candidates: 2, Written: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	notes := f.releaseNotes(t, p, 2)
	checkRelease(t, notes[0], july(9, 8, 45), july(9, 20, 0), "2 new versions of app.example.com, 09:00 to 20:00.")
	checkRelease(t, notes[1], july(9, 19, 45), july(9, 20, 0), "New version of app.example.com, seen at 00:30.")
}

func TestDismissedReleaseNoteStaysDismissed(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	svc := f.releasesOn()
	f.release(t, p, site("app.example.com", july(9, 11, 0)))
	releasePass(t, svc, july(9, 11, 5))
	n := f.releaseNotes(t, p, 1)[0]
	if err := f.notes.Delete(t.Context(), p, n.id, ""); err != nil {
		t.Fatal(err)
	}
	f.release(t, p, site("app.example.com", july(9, 15, 0)))
	if res, want := releasePass(t, svc, july(9, 15, 5)), (Result{Candidates: 1, Extended: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if got := f.releaseNotes(t, p, 1)[0]; got.id != n.id || !got.deleted {
		t.Errorf("note = %+v, want the dismissed one", got)
	}
}

func TestSiteThatShipsOftenGetsNoNote(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	for _, v := range onDays("app.example.com", 2, 9, 16, 23, 28, 30) {
		f.release(t, p, v)
	}
	if res, want := releasePass(t, f.releasesOn(), july(30, 13, 0)), (Result{Candidates: 1, Skipped: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	f.releaseNotes(t, p, 0)
}

// The note of 2.4.0 begins 28 days before yesterday, and the days that count end 28 days before that. The first of them has a
// version that came out on Android 28 days earlier still, so it doesn't count there. A pass that reads less would count it.
func TestReleasePassReadsFarEnoughBack(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	may, june := func(d int) time.Time { return time.Date(2026, 5, d, 9, 0, 0, 0, ist) }, func(d int) time.Time { return time.Date(2026, 6, d, 9, 0, 0, 0, ist) }
	for _, v := range []releases.Release{
		app("android", "2.0.0", may(6)), app("ios", "2.0.0", june(3)),
		app("ios", "2.1.0", june(5)), app("ios", "2.2.0", june(10)), app("ios", "2.3.0", june(15)), app("ios", "2.3.1", june(20)),
		app("android", "2.4.0", july(1, 9, 0)), app("ios", "2.4.0", july(29, 9, 0)),
	} {
		f.release(t, p, v)
	}
	if res, want := releasePass(t, f.releasesOn(), july(30, 12, 0)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	checkRelease(t, f.releaseNotes(t, p, 1)[0], july(1, 8, 45), july(1, 9, 0), "Version 2.4.0 on Android from Jul 1 and iOS from Jul 29.")
}

// versionReads keeps the projects of each read of new versions. A read of all versions first calls beforeAll, if set, and
// fails with its error.
type versionReads struct {
	releaseReader
	projects  [][]string
	beforeAll func() error
}

func (r *versionReads) List(ctx context.Context, projectIDs []string, from, to time.Time) (map[string][]releases.Release, error) {
	r.projects = append(r.projects, projectIDs)
	if from.IsZero() && r.beforeAll != nil {
		if err := r.beforeAll(); err != nil {
			return nil, err
		}
	}
	return r.releaseReader.List(ctx, projectIDs, from, to)
}

// All versions of a project are read only when its app has one that went out, or that a third first had, today or yesterday by
// the project's own days.
func TestReleasePassReadsAllVersionsOfFewProjects(t *testing.T) {
	f := newFixture(t)
	website, older := f.project(t, "Asia/Kolkata"), f.project(t, "Asia/Kolkata")
	fresh, late := f.project(t, "Asia/Kolkata"), f.project(t, "Asia/Kolkata")
	f.release(t, website, site("app.example.com", july(9, 11, 0)))
	f.release(t, older, app("ios", "2.4.0", july(7, 23, 30)))
	f.release(t, fresh, app("ios", "2.4.0", july(8, 0, 30)))
	f.release(t, late, thirdAt(few("ios", "2.4.0", july(1, 9, 0)), july(8, 0, 30)))
	svc := f.releasesOn()
	reads := &versionReads{releaseReader: svc.releases}
	svc.releases = reads
	projects := []Project{{ID: website, Loc: ist}, {ID: older, Loc: ist}, {ID: fresh, Loc: ist}, {ID: late, Loc: ist}}
	if res, err := svc.newVersions(t.Context(), projects, july(9, 11, 5)); err != nil || res != (Result{Candidates: 3, Written: 3}) {
		t.Fatalf("result = %+v, error = %v, want three notes", res, err)
	}
	if diff := cmp.Diff([][]string{{website, older, fresh, late}, {fresh, late}}, reads.projects); diff != "" {
		t.Errorf("the projects of each read (-want +got):\n%s", diff)
	}
}

// While all versions of an app can't be read, its notes wait, and no other does.
func TestReleasePassWithoutAllVersions(t *testing.T) {
	f := newFixture(t)
	p, other := f.project(t, "Asia/Kolkata"), f.project(t, "")
	f.release(t, p, app("ios", "2.4.0", july(9, 10, 30)))
	f.release(t, p, site("app.example.com", july(9, 11, 0)))
	f.release(t, other, site("example.com", july(9, 11, 30)))
	svc, down := f.releasesOn(), errors.New("connection reset")
	reads := &versionReads{releaseReader: svc.releases, beforeAll: func() error { return down }}
	svc.releases = reads
	projects := []Project{{ID: p, Loc: ist}, {ID: other, Loc: time.UTC}}
	if res, err := svc.newVersions(t.Context(), projects, july(9, 12, 5)); !errors.Is(err, down) || res != (Result{Candidates: 2, Written: 2}) {
		t.Errorf("result = %+v, error = %v; want the websites' two notes written, and the read's error", res, err)
	}
	checkRelease(t, f.releaseNotes(t, p, 1)[0], july(9, 10, 45), july(9, 11, 0), "New version of app.example.com, seen at 11:00.")
	f.releaseNotes(t, other, 1)

	reads.beforeAll = nil
	if res, err := svc.newVersions(t.Context(), projects, july(9, 12, 10)); err != nil || res != (Result{Candidates: 3, Written: 1}) {
		t.Errorf("the next pass: result = %+v, error = %v; want the app's note written", res, err)
	}
	f.releaseNotes(t, p, 2)
}

func TestReleaseSwitchOffWritesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	f.release(t, p, site("app.example.com", july(9, 11, 0)))
	if res, want := releasePass(t, f.svc, july(9, 11, 5)), (Result{Candidates: 1, Written: 1}); res != want {
		t.Errorf("result = %+v, want the note it would write counted: %+v", res, want)
	}
	f.releaseNotes(t, p, 0)
}

func TestReleaseNoteThatFailsStopsNoOther(t *testing.T) {
	f := newFixture(t)
	p, other := f.project(t, "Asia/Kolkata"), f.project(t, "")
	f.release(t, p, site("app.example.com", july(9, 11, 0)))
	f.release(t, p, site("example.com", july(9, 11, 30)))
	f.release(t, other, app("ios", "2.4.0", july(9, 12, 0)))
	if _, err := f.pg.Exec(t.Context(), "alter table annotations add constraint refused check (group_key <> 'website:app.example.com:2026-07-09')"); err != nil {
		t.Fatal(err)
	}
	svc := f.releasesOn()
	projects := []Project{{ID: p, Loc: ist}, {ID: other, Loc: time.UTC}}
	if res, err := svc.newVersions(t.Context(), projects, july(9, 12, 5)); err == nil || res != (Result{Candidates: 3, Written: 2}) {
		t.Errorf("a note refused: result = %+v, error = %v; want the two others written, and an error", res, err)
	}
	f.releaseNotes(t, p, 1)
	f.releaseNotes(t, other, 1)

	if _, err := f.pg.Exec(t.Context(), "alter table annotations drop constraint refused"); err != nil {
		t.Fatal(err)
	}
	if res, want := releasePass(t, svc, july(9, 12, 10)), (Result{Candidates: 3, Written: 1}); res != want {
		t.Errorf("the next pass: result = %+v, want %+v", res, want)
	}
	f.releaseNotes(t, p, 2)
}

// Everything after the deadline fails too, so the source stops there and says so once.
func TestNewVersionsStopAtTheDeadline(t *testing.T) {
	for _, c := range []struct {
		name    string
		until   string // the log line the deadline passes at, or "" for before the source runs
		written int
	}{
		{"before the versions are read", "", 0},
		{"after the first note", "pug note", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			var projects []Project
			for range 3 {
				p := f.project(t, "Asia/Kolkata")
				f.release(t, p, site("app.example.com", july(9, 11, 0)))
				projects = append(projects, Project{ID: p, Loc: ist})
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.until == "" {
				cancel()
			}
			logs := logsUntil(t, c.until, cancel)
			res, err := f.releasesOn().newVersions(ctx, projects, july(9, 11, 5))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want the deadline's", err)
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("%d error lines, want 1:\n%s", n, logs)
			}
			if res.Written != c.written {
				t.Errorf("%d notes written, want %d", res.Written, c.written)
			}
			if c.written > 0 && !strings.Contains(logs.String(), fmt.Sprintf(`msg="pug note" project_id=%s`, projects[0].ID)) {
				t.Errorf("the note isn't of %s, the first project handed over:\n%s", projects[0].ID, logs)
			}
		})
	}
}

// The deadline can also pass between the two reads.
func TestNewVersionsStopBetweenTheReads(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "Asia/Kolkata")
	f.release(t, p, app("ios", "2.4.0", july(9, 10, 30)))
	f.release(t, p, site("app.example.com", july(9, 11, 0)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc := f.releasesOn()
	svc.releases = &versionReads{releaseReader: svc.releases, beforeAll: func() error { cancel(); return nil }}
	logs := logsUntil(t, "", cancel)
	if res, err := svc.newVersions(ctx, []Project{{ID: p, Loc: ist}}, july(9, 11, 5)); !errors.Is(err, context.Canceled) || res.Written != 0 {
		t.Errorf("result = %+v, error = %v, want no note and the deadline's error", res, err)
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
		t.Errorf("%d error lines, want 1:\n%s", n, logs)
	}
}
