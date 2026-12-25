package releases

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

// A read in TestWebsiteVersions that isn't a list of files.
const (
	noAnswer = "-"
	noFiles  = "none"
	saysNo   = "no" // robots.txt turns PugBot away
)

func TestWebsiteVersions(t *testing.T) {
	type read struct {
		after time.Duration
		files string // the names of the scripts on the page, or noAnswer, noFiles or saysNo
	}
	every15 := func(files ...string) []read {
		reads := make([]read, len(files))
		for i, f := range files {
			reads[i] = read{time.Duration(i) * passEvery, f}
		}
		return reads
	}
	cases := []struct {
		name  string
		reads []read
		want  []string // each new version: the read it was first seen at, and the last with the version before it
		id    string
	}{
		{name: "first look", reads: every15("a1 v1", "a1 v1", "a1 v1")},
		{name: "a new version", reads: every15("a1 v1", "a1 v1", "a2 v1", "a2 v1"), want: []string{"3 after 2"}},
		{name: "caught halfway", reads: every15("a1 v1", "a1 v1", "a2 v1", "a2 v2", "a2 v2"), want: []string{"4 after 2"}},
		{name: "rolled back", reads: every15("a1", "a1", "a2", "a2", "a1", "a1"), want: []string{"3 after 2"}},
		{name: "two builds at once", reads: every15("a1", "a1", "a2", "a2", "a1", "a2", "a2", "a1"), want: []string{"3 after 2"}},
		{name: "a name for each request", reads: every15("a1 r1", "a1 r2", "a1 r3", "a1 r4")},
		{name: "one file fewer", reads: every15("a1 v1", "a1 v1", "a1", "a1")},
		{name: "unreachable in between", reads: every15("a1", "a1", noAnswer, noAnswer, "a2", "a2"), want: []string{"5 after 2"}},
		{name: "no files of its own", reads: every15("a1", "a1", noFiles, noFiles, "a1", "a1")},
		{name: "turned away for a day", reads: append(every15("a1", "a1", saysNo, "a2"),
			read{day + 2*passEvery, "a2"}, read{day + 3*passEvery, "a2"}), want: []string{"5 after 2"}},
		{name: "gone for 31 days", reads: append(every15("a1", "a1", "a2", "a2"),
			read{7 * day, "a2"}, read{14 * day, "a2"}, read{21 * day, "a2"}, read{28 * day, "a2"}, read{31 * day, "a2"},
			read{31*day + passEvery, "a1"}, read{31*day + 2*passEvery, "a1"}), want: []string{"3 after 2", "10 after 9"}},
	}

	// Each case is a project with a site of its own, and all of them share the passes.
	f := newFixture(t)
	passes := map[time.Duration]bool{}
	hosts := make([]string, len(cases))
	keys := make([]string, len(cases))
	for i := range cases {
		hosts[i] = fmt.Sprintf("site%d.example.com", i)
		cases[i].id, keys[i] = f.project(t)
		last := cases[i].reads[len(cases[i].reads)-1].after
		for at := -time.Hour; at < last; at += 6 * day {
			f.visitors(t, cases[i].id, hosts[i], siteVisitors, passNow.Add(at))
		}
		for _, r := range cases[i].reads {
			passes[r.after] = true
		}
	}
	for _, at := range slices.Sorted(maps.Keys(passes)) {
		for i, tt := range cases {
			for _, r := range tt.reads {
				if r.after != at {
					continue
				}
				page := reply{offline: r.files == noAnswer, body: "<script>init('" + keys[i] + "')</script>"}
				if r.files != noFiles {
					for name := range strings.FieldsSeq(r.files) {
						page.body += `<script src="/` + name + `.js"></script>`
					}
				}
				f.web.sites["https://"+hosts[i]+"/"] = page
				robots := reply{status: http.StatusNotFound}
				if r.files == saysNo {
					robots = reply{body: turnedAway}
				}
				f.web.sites["https://"+hosts[i]+"/robots.txt"] = robots
			}
		}
		f.pass(t, passNow.Add(at))
	}

	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			found, err := f.svc.List(t.Context(), []string{tt.id}, passNow, passNow.Add(40*day))
			if err != nil {
				t.Fatal(err)
			}
			number := func(at time.Time) int {
				return 1 + slices.IndexFunc(tt.reads, func(r read) bool { return passNow.Add(r.after).Equal(at) })
			}
			var got []string
			for _, r := range found[tt.id] {
				got = append(got, fmt.Sprintf("%d after %d", number(r.Seen), number(r.After)))
				if r.Kind != Website || r.Target != hosts[i] || r.Version != "" {
					t.Errorf("%s version %q of %q, want a website version of %q with no name", r.Kind, r.Version, r.Target, hosts[i])
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("new versions seen at reads %q, want %q", got, tt.want)
			}
		})
	}
}

// List takes a time range and more than one project.
func TestList(t *testing.T) {
	f := newFixture(t)
	a, b := f.keylessProject(t), f.keylessProject(t)
	for _, r := range []struct {
		project string
		after   any
		seen    time.Time
	}{
		{a, passNow.Add(-time.Hour), passNow},
		{a, nil, passNow}, // not new
		{a, passNow, passNow.Add(day)},
		{b, passNow.Add(-day), passNow.Add(time.Hour)},
	} {
		if _, err := f.pg.Exec(t.Context(), `insert into releases (id, project_id, kind, target, version, after_time, seen_time, last_seen_time)
			values (left(md5(random()::text), 20), $1, 'website', 'example.com', 'v', $2, $3, $3)`, r.project, r.after, r.seen); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.svc.List(t.Context(), []string{a, b}, passNow, passNow.Add(day))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got[a]) != 1 || len(got[b]) != 1 || !got[a][0].Seen.Equal(passNow) || !got[b][0].After.Equal(passNow.Add(-day)) {
		t.Errorf("List = %+v, want each project's one new version of the day", got)
	}
}

func TestNoteKey(t *testing.T) {
	ist := time.FixedZone("IST", 5*60*60+30*60)
	late := time.Date(2026, 7, 9, 23, 50, 0, 0, ist) // 18:20 UTC
	for _, c := range []struct {
		release Release
		want    string
	}{
		{Release{Kind: Website, Target: "app.example.com", Seen: late}, "website:app.example.com:2026-07-09"},
		{Release{Kind: Website, Target: "app.example.com", Seen: late.Add(20 * time.Minute).UTC()}, "website:app.example.com:2026-07-10"},
		{Release{Kind: App, Target: "ios", Version: "2.4.0", Seen: late}, "app:2.4.0"},
	} {
		if got := c.release.NoteKey(ist); got != c.want {
			t.Errorf("NoteKey = %q, want %q", got, c.want)
		}
	}
}

// A note keeps the key it was written under, so whatever zone the project had then, its key is among these.
func TestNoteKeys(t *testing.T) {
	for _, clock := range []time.Duration{0, 9*time.Hour + 59*time.Minute, 10 * time.Hour, 12 * time.Hour, 23*time.Hour + 59*time.Minute} {
		r := Release{Kind: Website, Target: "app.example.com", Seen: time.Date(2026, 7, 9, 0, 0, 0, 0, time.UTC).Add(clock)}
		keys := r.NoteKeys()
		if want := []string{"website:app.example.com:2026-07-08", "website:app.example.com:2026-07-09", "website:app.example.com:2026-07-10"}; !slices.Equal(keys, want) {
			t.Errorf("seen at %s UTC: %q, want %q", clock, keys, want)
		}
		for _, hours := range []float64{-12, -8, 0, 5.5, 14} { // the furthest zones either way, and three between
			loc := time.FixedZone("", int(hours*60*60))
			if key := r.NoteKey(loc); !slices.Contains(keys, key) {
				t.Errorf("seen at %s UTC, its note %.1f hours ahead has %q, not one of %q", clock, hours, key, keys)
			}
		}
	}
	if got := (Release{Kind: App, Target: "ios", Version: "2.4.0", Seen: passNow}).NoteKeys(); !slices.Equal(got, []string{"app:2.4.0"}) {
		t.Errorf("an app's: %q, want its one key", got)
	}
}

// Events can name any host, so pug asks a site without one of the project's keys once a week and keeps none of its versions.
func TestStrangersSite(t *testing.T) {
	f := newFixture(t)
	id, _ := f.project(t)
	f.visitors(t, id, "example.com", siteVisitors, passNow.Add(-time.Hour))
	f.visitors(t, id, "example.com", siteVisitors, passNow.Add(6*day))
	f.web.sites[home] = reply{body: `<script src="/a1.js"></script>init("pub_other")`}
	look := []string{homeRobots, home, "https://example.com/a1.js"}

	if got := f.pass(t, passNow); !slices.Equal(got, look) {
		t.Errorf("the first look asked for %q, want %q", got, look)
	}
	for _, at := range []time.Duration{passEvery, day, 7*day - passEvery} {
		if got := f.pass(t, passNow.Add(at)); len(got) > 0 {
			t.Errorf("%s after the look: asked for %q, want nothing", at, got)
		}
	}
	if got := f.pass(t, passNow.Add(7*day)); !slices.Equal(got, look) {
		t.Errorf("the look a week later asked for %q, want %q", got, look)
	}
	// Both looks found the same files, which is enough for a version of the project's own site.
	if n := f.count(t, "releases"); n > 0 {
		t.Errorf("%d versions of a stranger's site stored, want none", n)
	}
}

func TestKeyGoneWithTheNewVersion(t *testing.T) {
	f := newFixture(t)
	id, key := f.project(t)
	f.visitors(t, id, "example.com", siteVisitors, passNow.Add(-time.Hour))
	for _, at := range []time.Duration{6 * day, 12 * day, 18 * day} {
		f.visitors(t, id, "example.com", siteVisitors, passNow.Add(at))
	}
	f.web.sites[home] = reply{body: `<script src="/a1.js"></script>` + key}
	f.pass(t, passNow)
	f.pass(t, passNow.Add(passEvery))
	f.pass(t, passNow.Add(7*day-passEvery))

	// The key goes with the version that is new in the pass whose look is due.
	f.web.sites[home] = reply{body: `<script src="/a2.js"></script>`}
	f.pass(t, passNow.Add(7*day))
	f.pass(t, passNow.Add(7*day+passEvery))
	got, err := f.svc.List(t.Context(), []string{id}, passNow, passNow.Add(30*day))
	if err != nil {
		t.Fatal(err)
	}
	if v := got[id]; len(v) != 1 || !v[0].Seen.Equal(passNow.Add(7*day)) || !v[0].After.Equal(passNow.Add(7*day-passEvery)) {
		t.Errorf("new versions = %+v, want the one without the key, first seen on day 7", v)
	}

	for _, tt := range []struct {
		at    time.Duration
		asked bool
		why   string
	}{
		{14*day - passEvery, true, "it had the key less than 14 days ago"},
		{14 * day, true, "a look is due"},
		{14*day + passEvery, false, "it has been without the key for 14 days"},
		{21 * day, true, "a look is due"},
	} {
		if got := f.pass(t, passNow.Add(tt.at)); (len(got) > 0) != tt.asked {
			t.Errorf("%s after the key was found: asked for %q, want a request %t, since %s", tt.at, got, tt.asked, tt.why)
		}
	}
}

// A look needs a page. A site that had the key gets it with its next read, and a stranger's a week later.
func TestLookWithoutAPage(t *testing.T) {
	f := newFixture(t)
	ours, key := f.project(t)
	strangers, _ := f.project(t)
	for _, at := range []time.Duration{-time.Hour, 6 * day, 13 * day} {
		f.visitors(t, ours, "example.com", siteVisitors, passNow.Add(at))
		f.visitors(t, strangers, "example.org", siteVisitors, passNow.Add(at))
	}
	page := reply{body: `<script src="/a1.js"></script>` + key}
	f.web.sites[home], f.web.sites["https://example.org/"] = page, reply{offline: true}
	f.pass(t, passNow)

	f.web.sites[home] = reply{offline: true}
	if got := f.pass(t, passNow.Add(7*day)); !slices.Contains(got, home) || !slices.Contains(got, "https://example.org/") {
		t.Errorf("a week later, asked for %q, want both sites", got)
	}
	f.web.sites[home] = page
	if got := f.pass(t, passNow.Add(7*day+passEvery)); !slices.Equal(got, []string{homeRobots, home}) {
		t.Errorf("a pass later, asked for %q, want the site that had the key and not the stranger's", got)
	}
	if got := f.pass(t, passNow.Add(14*day)); !slices.Contains(got, home) {
		t.Errorf("14 days after the first look, asked for %q, want the site, whose key the second look found", got)
	}
	if got := f.pass(t, passNow.Add(14*day+passEvery)); !slices.Contains(got, home) {
		t.Errorf("a pass after that, asked for %q, want the site", got)
	}
}

// A site that turns PugBot away is asked again a day later, whichever project it is read for, and once a week when its last
// look with a key is 14 days old.
func TestTurnedAway(t *testing.T) {
	f := newFixture(t)
	ours, key := f.project(t)
	other, _ := f.project(t)
	for at := -time.Hour; at < 22*day; at += 6 * day {
		f.visitors(t, ours, "example.com", siteVisitors, passNow.Add(at))
	}
	f.web.sites[home] = reply{body: ownFiles + key}
	f.pass(t, passNow)

	f.web.sites[homeRobots] = reply{body: turnedAway}
	no := passNow.Add(passEvery)
	f.visitors(t, other, "example.com", siteVisitors, no.Add(time.Hour)) // its first look is due hours after the first no
	for _, tt := range []struct {
		after time.Duration
		asked bool
	}{
		{0, true},
		{passEvery, false},
		{day - passEvery, false},
		{day, true},
		{day + passEvery, false},
		{2 * day, true},
		{2*day + passEvery, false}, // the other project's row still has the no of the day before
		{13 * day, true},
		{14 * day, true},
		{15 * day, false},
		{21*day - passEvery, false},
		{21 * day, true},
	} {
		var want []string
		if tt.asked {
			want = []string{homeRobots}
		}
		if got := f.pass(t, no.Add(tt.after)); !slices.Equal(got, want) {
			t.Errorf("%s after the first no: asked for %q, want %q", tt.after, got, want)
		}
	}
}

// The pause is the site's, so it holds for a project that comes to the site after the no, and outlasts the one PugBot asked for.
func TestTurnedAwayForLaterProjects(t *testing.T) {
	f := newFixture(t)
	first, key := f.project(t)
	second, _ := f.project(t)
	f.visitors(t, first, "example.com", siteVisitors, passNow.Add(-time.Hour))
	f.web.sites[homeRobots] = reply{body: turnedAway}
	f.pass(t, passNow)

	f.deleteKeys(t, key)
	f.visitors(t, second, "example.com", siteVisitors, passNow.Add(time.Hour))
	if got := f.pass(t, passNow.Add(day-passEvery)); len(got) > 0 {
		t.Errorf("within a day of the no, asked for %q, want nothing", got)
	}
	if got := f.pass(t, passNow.Add(day)); !slices.Equal(got, []string{homeRobots}) {
		t.Errorf("a day after the no, asked for %q, want robots.txt", got)
	}
	if got := f.pass(t, passNow.Add(2*day-passEvery)); len(got) > 0 {
		t.Errorf("within a day of the second no, asked for %q, want nothing", got)
	}
}

// A key can be on a site that isn't the project's, and deleting it is how someone takes that site out. A site with another of
// the project's keys stays its own, without a gap.
func TestDeletedKey(t *testing.T) {
	const org = "https://example.org/"
	f := newFixture(t)
	swapped, before := f.project(t)
	after := f.key(t, swapped)
	leaked, leak := f.project(t)
	f.key(t, leaked)
	f.visitors(t, swapped, "example.com", siteVisitors, passNow.Add(-time.Hour))
	f.visitors(t, leaked, "example.org", siteVisitors, passNow.Add(-time.Hour))
	page := func(file, key string) reply { return reply{body: `<script src="/` + file + `"></script>` + key} }
	f.web.sites[home], f.web.sites[org] = page("a1.js", before), page("a1.js", leak)
	f.pass(t, passNow)
	f.pass(t, passNow.Add(passEvery))

	f.deleteKeys(t, before, leak)
	f.web.sites[home], f.web.sites[org] = page("a2.js", after), page("a2.js", leak)
	if got := f.pass(t, passNow.Add(2*passEvery)); !slices.Contains(got, home) || !slices.Contains(got, "https://example.org/a2.js") {
		t.Errorf("the pass after the keys were deleted asked for %q, want both sites, and a look at the scripts of the one without a key", got)
	}
	if got := f.pass(t, passNow.Add(3*passEvery)); !slices.Equal(got, []string{homeRobots, home}) {
		t.Errorf("the pass after that asked for %q, want only the site with the project's other key", got)
	}
	got, err := f.svc.List(t.Context(), []string{swapped, leaked}, passNow, passNow.Add(day))
	if err != nil {
		t.Fatal(err)
	}
	if v := got[swapped]; len(v) != 1 || !v[0].After.Equal(passNow.Add(passEvery)) || !v[0].Seen.Equal(passNow.Add(2*passEvery)) {
		t.Errorf("new versions of the site with the other key = %+v, want the one that came with it", v)
	}
	if v := got[leaked]; len(v) > 0 {
		t.Errorf("new versions of the site with the deleted key = %+v, want none", v)
	}
}

// Two projects can count on one site, which is asked for each file once.
func TestSharedSite(t *testing.T) {
	f := newFixture(t)
	one, key1 := f.project(t)
	two, key2 := f.project(t)
	f.visitors(t, one, "example.com", siteVisitors, passNow.Add(-time.Hour))
	f.visitors(t, two, "example.com", siteVisitors+1, passNow.Add(-time.Hour))
	f.web.sites[home] = reply{body: `<script src="/a1.js"></script>` + key1}
	f.web.sites["https://example.com/a1.js"] = reply{body: key2}

	read := []string{homeRobots, home}
	if got, want := f.pass(t, passNow), append(slices.Clone(read), "https://example.com/a1.js"); !slices.Equal(got, want) {
		t.Errorf("the look asked for %q, want %q", got, want)
	}
	f.pass(t, passNow.Add(passEvery))
	f.web.sites[home] = reply{body: `<script src="/a2.js"></script>`}
	for i := range 2 {
		if got := f.pass(t, passNow.Add(time.Duration(2+i)*passEvery)); !slices.Equal(got, read) {
			t.Errorf("a read asked for %q, want %q", got, read)
		}
	}
	got, err := f.svc.List(t.Context(), []string{one, two}, passNow, passNow.Add(day))
	if err != nil {
		t.Fatal(err)
	}
	if len(got[one]) != 1 || len(got[two]) != 1 {
		t.Errorf("new versions = %+v, want one for each project", got)
	}
}

// The busier of a site's two names is asked, and a change of it is no new version.
func TestBusierNameChanges(t *testing.T) {
	f := newFixture(t)
	id, key := f.project(t)
	f.visitors(t, id, "www.example.com", siteVisitors, passNow.Add(-time.Hour))
	page := reply{body: `<script src="/a1.js"></script>` + key}
	f.web.sites[home], f.web.sites["https://www.example.com/"] = page, page
	f.pass(t, passNow)
	if got := f.pass(t, passNow.Add(passEvery)); !slices.Contains(got, "https://www.example.com/") {
		t.Errorf("asked for %q, want the www. name", got)
	}
	f.visitors(t, id, "example.com", siteVisitors+1, passNow.Add(passEvery))
	for i := range 2 {
		if got := f.pass(t, passNow.Add(time.Duration(4+i)*passEvery)); !slices.Contains(got, home) {
			t.Errorf("asked for %q, want the other name", got)
		}
	}
	if n := f.count(t, "releases"); n != 1 {
		t.Errorf("%d versions stored, want the one", n)
	}
}

// Without a public key there is nothing to look for, and a project gets one later.
func TestProjectWithoutAKey(t *testing.T) {
	f := newFixture(t)
	f.visitors(t, f.keylessProject(t), "example.com", siteVisitors, passNow.Add(-time.Hour))
	if got := f.pass(t, passNow); len(got) > 0 || f.count(t, "release_sites") > 0 {
		t.Errorf("asked for %q and kept %d sites, want nothing", got, f.count(t, "release_sites"))
	}
}

// What a pass had no time to read says nothing about a site, so nothing of it is kept.
func TestPassCutShort(t *testing.T) {
	f := newFixture(t)
	id, _ := f.project(t)
	f.visitors(t, id, "example.com", siteVisitors, passNow.Add(-time.Hour))
	f.web.sites[home] = reply{body: ownFiles}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.web.onAsk = cancel
	if _, err := f.svc.websites(ctx, passNow); err == nil {
		t.Error("a pass that ran out of time succeeded")
	}
	if n := f.count(t, "release_sites"); n > 0 {
		t.Errorf("%d sites kept, want none", n)
	}
}

func TestRollupNotBuilt(t *testing.T) {
	f := newFixture(t)
	id, _ := f.project(t)
	f.visitors(t, id, "example.com", siteVisitors, passNow.Add(-time.Hour))
	if err := f.ch.Conn.Exec(t.Context(), "DROP VIEW "+rollup30m.View+" SYNC"); err != nil {
		t.Fatal(err)
	}
	if got := f.pass(t, passNow); len(got) > 0 {
		t.Errorf("asked for %q, want nothing before the rollup is built", got)
	}
}
