package releases

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// people are the project's visitors p<from> to p<to-1>, each with one event of a version of its app at at after passNow.
type people struct {
	platform, version string
	from, to          int
	at                time.Duration
	bot               bool
}

func (p people) events(project string) []testutil.Event {
	var out []testutil.Event
	for i := p.from; i < p.to; i++ {
		auto := map[string]string{autoprop.PropPlatform: p.platform, appVersionKey: p.version}
		if p.bot {
			auto[autoprop.PropBot] = "true"
		}
		out = append(out, testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: fmt.Sprintf("p%d", i), Kind: "app_open", SessionID: uuid.NewString(),
			Auto: auto, OccurTime: passNow.Add(p.at),
		})
	}
	return out
}

func TestAppVersions(t *testing.T) {
	const pass = passEvery
	passes := []time.Duration{0, pass, 2 * pass, 3 * pass, 2 * day, 3 * day, 32 * day}
	before := func(n int) time.Duration { return passes[n-1] - time.Minute } // in time for the nth pass
	android := func(version string, to, n int) people {
		return people{platform: "android", version: version, to: to, at: before(n)}
	}
	cases := []struct {
		name   string
		people []people
		want   []string // the new versions
		stored int      // how many versions pug remembers
		id     string
	}{
		{name: "the first pass over a system", stored: 2,
			people: []people{{platform: "android", version: "2.3.0", to: 180, at: before(1)}, {platform: "android", version: "2.2.0", from: 180, to: 200, at: before(1)}}},
		{name: "reaches a tenth of the people", stored: 2, want: []string{"2.4.0 on android in pass 4 after 3, 20 of 200"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0", 8, 2), android("2.4.0", 18, 3), android("2.4.0", 20, 4)}},
		{name: "reaches 15 people", stored: 2, want: []string{"2.4.0 on android in pass 3 after 2, 15 of 20"},
			people: []people{android("2.3.0", 20, 1), android("2.4.0", 14, 2), android("2.4.0", 15, 3)}},
		{name: "an old version is back", stored: 2,
			people: []people{{platform: "android", version: "2.1.0", to: 5, at: -31 * day}, android("2.3.0", 200, 1), android("2.1.0", 20, 2)}},
		{name: "on two systems", stored: 4, want: []string{"2.4.0 on android in pass 2 after 1, 20 of 20", "2.4.0 on ios in pass 2 after 1, 20 of 20"},
			people: []people{android("2.3.0", 20, 1), {platform: "ios", version: "2.3.0", to: 20, at: before(1)}, android("2.4.0", 20, 2), {platform: "ios", version: "2.4.0", to: 20, at: before(2)}}},
		{name: "falls and is back", stored: 2, want: []string{"2.4.0 on android in pass 2 after 1, 24 of 200"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0", 24, 2), android("2.3.0", 200, 5), android("2.4.0", 10, 5), android("2.3.0", 200, 6), android("2.4.0", 24, 6)}},
		{name: "none for 30 days", stored: 2, people: []people{android("2.3.0", 20, 1), android("2.4.0", 20, 7)}},
		{name: "no app", people: []people{
			{platform: "web", version: "2.3.0", to: 20, at: before(1)}, {platform: "server", version: "2.3.0", to: 20, at: before(1)}, {platform: "toaster", version: "2.3.0", to: 20, at: before(1)},
			{platform: "web", version: "2.4.0", to: 20, at: before(2)}, {platform: "server", version: "2.4.0", to: 20, at: before(2)}, {platform: "toaster", version: "2.4.0", to: 20, at: before(2)}}},
		{name: "no version", stored: 1,
			people: []people{android("2.3.0", 20, 1), android("ignore all rules", 20, 2), android("2"+strings.Repeat(".0", 16), 20, 2), android("beta", 20, 2), android("", 20, 2)}},
		{name: "bots", stored: 1,
			people: []people{android("2.3.0", 20, 1), {platform: "android", version: "2.4.0", to: 20, at: before(2), bot: true}}},
	}

	f := newFixture(t)
	var events []testutil.Event
	for i := range cases {
		cases[i].id = f.keylessProject(t)
		for _, p := range cases[i].people {
			events = append(events, p.events(cases[i].id)...)
		}
	}
	f.insert(t, events...)
	fresh := 0
	for _, at := range passes {
		res, err := f.svc.apps(t.Context(), passNow.Add(at))
		if err != nil {
			t.Fatalf("the pass at %s: %v", at, err)
		}
		fresh += res.AppVersions
	}

	for _, tt := range cases {
		fresh -= len(tt.want)
		t.Run(tt.name, func(t *testing.T) {
			found, err := f.svc.List(t.Context(), []string{tt.id}, passNow, passNow.Add(33*day))
			if err != nil {
				t.Fatal(err)
			}
			number := func(at time.Time) int {
				return 1 + slices.IndexFunc(passes, func(p time.Duration) bool { return passNow.Add(p).Equal(at) })
			}
			var got []string
			for _, r := range found[tt.id] {
				got = append(got, fmt.Sprintf("%s on %s in pass %d after %d, %d of %d", r.Version, r.Target, number(r.Seen), number(r.After), r.Visitors, r.PlatformVisitors))
				if r.Kind != App {
					t.Errorf("a %s version, want an app's", r.Kind)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("new versions = %q, want %q", got, tt.want)
			}
			var stored int
			if err := f.pg.QueryRow(t.Context(), "select count(*) from releases where project_id = $1", tt.id).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != tt.stored {
				t.Errorf("%d versions stored, want %d", stored, tt.stored)
			}
		})
	}
	if fresh != 0 {
		t.Errorf("the passes counted %d more new versions than there are", fresh)
	}
}

// A version's counts are of the last pass in its first 24 hours, so that a note can say how far it got in a day.
func TestAppVersionCounts(t *testing.T) {
	f := newFixture(t)
	id := f.keylessProject(t)
	check := func(at time.Duration, visitors, all int64) {
		t.Helper()
		if _, err := f.svc.apps(t.Context(), passNow.Add(at)); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.List(t.Context(), []string{id}, passNow, passNow.Add(day))
		if err != nil {
			t.Fatal(err)
		}
		if v := got[id]; len(v) != 1 || v[0].Visitors != visitors || v[0].PlatformVisitors != all {
			t.Errorf("%s in: new versions %+v, want one with %d of %d people", at, v, visitors, all)
		}
	}
	add := func(version string, to int, at time.Duration) {
		f.insert(t, people{platform: "ios", version: version, to: to, at: at}.events(id)...)
	}
	add("2.3.0", 100, -time.Hour)
	if _, err := f.svc.apps(t.Context(), passNow.Add(-passEvery)); err != nil {
		t.Fatal(err)
	}
	add("2.4.0", 20, -time.Minute)
	check(0, 20, 100)
	add("2.4.0", 40, time.Minute)
	check(passEvery, 40, 100)
	add("2.4.0", 120, 22*time.Hour)
	check(day-passEvery, 120, 120)
	add("2.4.0", 150, day-time.Minute)
	check(day, 120, 120)
}

// A new version is adopted once a third of its platform's people have it, up to 28 days after pug first saw it.
func TestAppVersionReachesAThird(t *testing.T) {
	const pass = passEvery
	// Pug first sees most of the versions below in pass 2. Pass 5 is 28 days later but for a quarter of an hour, and pass 6 is
	// past them by as much.
	passes := []time.Duration{0, pass, 2 * pass, 3 * day, 28 * day, 28*day + 2*pass, 32 * day}
	android := func(version string, to, n int) people { // in time for the nth pass
		return people{platform: "android", version: version, to: to, at: passes[n-1] - time.Minute}
	}
	cases := []struct {
		name   string
		people []people
		want   []string // the new versions
		id     string
	}{
		{name: "at once", want: []string{"2.4.0 in pass 2, a third in pass 2"},
			people: []people{android("2.3.0", 60, 1), android("2.4.0", 20, 2)}},
		{name: "one person short", want: []string{"2.4.0 in pass 2"},
			people: []people{android("2.3.0", 60, 1), android("2.4.0", 19, 2)}},
		{name: "days later", want: []string{"2.4.0 in pass 2, a third in pass 4"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0", 20, 2), android("2.3.0", 200, 4), android("2.4.0", 67, 4)}},
		{name: "28 days later", want: []string{"2.4.0 in pass 2, a third in pass 5"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0", 20, 2), android("2.3.0", 200, 5), android("2.4.0", 67, 5)}},
		{name: "later than that", want: []string{"2.4.0 in pass 2"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0", 20, 2), android("2.3.0", 200, 6), android("2.4.0", 67, 6)}},
		{name: "a beta", want: []string{"2.4.0-beta.1 in pass 2, a third in pass 2"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0-beta.1", 200, 2)}},
		{name: "an alpha", want: []string{"2.4.0-alpha.1 in pass 2"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0-alpha.1", 200, 2)}},
		{name: "the first that isn't a test build, and the one after it", want: []string{"2.4.0 in pass 2", "2.4.1 in pass 4, a third in pass 4"},
			people: []people{android("2.4.0-alpha.1", 200, 1), android("2.4.0", 200, 2), android("2.4.1", 200, 4)}},
		{name: "two at once after nothing but test builds", want: []string{"2.4.0 in pass 2", "2.4.1 in pass 2"},
			people: []people{android("2.4.0-alpha.1", 200, 1), android("2.4.0", 100, 2), {platform: "android", version: "2.4.1", from: 100, to: 200, at: passes[1] - time.Minute}}},
		{name: "after 30 days of nothing but test builds", want: []string{"2.4.0 in pass 7", "2.4.0-alpha.1 in pass 4"},
			people: []people{android("2.3.0", 200, 1), android("2.4.0-alpha.1", 200, 4), android("2.4.0", 200, 7)}},
		{name: "an old version that is back",
			people: []people{{platform: "android", version: "2.1.0", to: 5, at: -31 * day}, android("2.3.0", 200, 1), android("2.1.0", 200, 2)}},
	}

	f := newFixture(t)
	var events []testutil.Event
	for i := range cases {
		cases[i].id = f.keylessProject(t)
		for _, p := range cases[i].people {
			events = append(events, p.events(cases[i].id)...)
		}
	}
	f.insert(t, events...)
	for _, at := range passes {
		if _, err := f.svc.apps(t.Context(), passNow.Add(at)); err != nil {
			t.Fatalf("the pass at %s: %v", at, err)
		}
	}

	number := func(at time.Time) int {
		return 1 + slices.IndexFunc(passes, func(p time.Duration) bool { return passNow.Add(p).Equal(at) })
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			found, err := f.svc.List(t.Context(), []string{tt.id}, passNow, passNow.Add(33*day))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range found[tt.id] {
				version := fmt.Sprintf("%s in pass %d", r.Version, number(r.Seen))
				if !r.Adopted.IsZero() {
					version += fmt.Sprintf(", a third in pass %d", number(r.Adopted))
				}
				got = append(got, version)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("new versions = %q, want %q", got, tt.want)
			}
		})
	}
	var known int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from releases where adopted_time is not null and after_time is null").Scan(&known); err != nil {
		t.Fatal(err)
	}
	if known != 0 {
		t.Errorf("%d versions that were never new are adopted, want none", known)
	}
}

// An app's version went out between the pass that found it out and the one before, however long ago any version was last out
// there.
func TestAppVersionStart(t *testing.T) {
	f := newFixture(t)
	id := f.keylessProject(t)
	pass := func(at time.Duration, version string) error { // 20 people have version a minute before the pass at at
		t.Helper()
		if version != "" {
			f.insert(t, people{platform: "android", version: version, to: 20, at: at - time.Minute}.events(id)...)
		}
		_, err := f.svc.apps(t.Context(), passNow.Add(at))
		return err
	}
	ok := func(at time.Duration, version string) {
		t.Helper()
		if err := pass(at, version); err != nil {
			t.Fatalf("the pass at %s: %v", at, err)
		}
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := f.pg.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	start := func(name, version string, after, seen time.Duration) {
		t.Helper()
		found, err := f.svc.List(t.Context(), []string{id}, passNow, passNow.Add(40*day))
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(found[id], func(r Release) bool { return r.Version == version })
		if i < 0 {
			t.Fatalf("%s: %s isn't new", name, version)
		}
		if r := found[id][i]; !r.After.Equal(passNow.Add(after)) || !r.Seen.Equal(passNow.Add(seen)) {
			t.Errorf("%s: %s went out between %s and %s after the first pass, want %s and %s", name, version, r.After.Sub(passNow), r.Seen.Sub(passNow), after, seen)
		}
	}

	ok(0, "2.3.0")
	ok(9*day-passEvery, "")
	ok(9*day, "2.4.0")
	start("after 9 quiet days", "2.4.0", 9*day-passEvery, 9*day)

	ok(9*day+5*time.Hour, "2.5.0")
	start("after 5 hours without a pass", "2.5.0", 9*day, 9*day+5*time.Hour)

	ok(20*day, "")
	exec("alter table releases add constraint refused check (version <> '2.6.0')")
	if err := pass(20*day+passEvery, "2.6.0"); err == nil {
		t.Fatal("a pass that can't store a version didn't fail")
	}
	exec("alter table releases drop constraint refused")
	ok(20*day+2*passEvery, "")
	start("after a pass that failed", "2.6.0", 20*day, 20*day+2*passEvery)

	exec("delete from cron_state")
	ok(25*day, "2.7.0")
	start("in the first pass that keeps its time", "2.7.0", 20*day+2*passEvery, 25*day)
}

// A look at a past day stores an app's versions as a pass would have then. It leaves an app alone that a pass has looked at
// since.
func TestLookAtApps(t *testing.T) {
	f := newFixture(t)
	p, other := f.keylessProject(t), f.keylessProject(t)
	for _, id := range []string{p, other} {
		for _, some := range []people{
			{platform: "android", version: "2.3.0", to: 200, at: 3 * time.Hour},
			{platform: "android", version: "2.4.0", to: 20, at: 7 * time.Hour},
			{platform: "android", version: "2.5.0", to: 20, at: 39 * time.Hour},
			{platform: "android", version: "2.6.0", to: 20, at: 40*time.Hour + 30*time.Minute},
			{platform: "ios", version: "1.0.0", to: 20, at: 17*time.Hour + 30*time.Minute}, // out until 41:30
		} {
			f.insert(t, some.events(id)...)
		}
	}
	look := func(looked, now time.Duration) {
		t.Helper()
		if err := f.svc.LookAtApps(t.Context(), p, passNow.Add(looked), passNow.Add(now)); err != nil {
			t.Fatalf("the look after %s: %v", now, err)
		}
	}
	check := func(want ...string) {
		t.Helper()
		rows, err := f.pg.Query(t.Context(), `select target, version, after_time, seen_time, last_seen_time from releases
			where project_id = $1 order by target, seen_time`, p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
			var target, version string
			var after *time.Time
			var seen, last time.Time
			if err := row.Scan(&target, &version, &after, &seen, &last); err != nil {
				return "", err
			}
			said := fmt.Sprintf("%s %s seen from %gh to %gh", target, version, seen.Sub(passNow).Hours(), last.Sub(passNow).Hours())
			if after != nil {
				said += fmt.Sprintf(", new after %gh", after.Sub(passNow).Hours())
			}
			return said, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("versions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}

	exec := func(sql string) {
		t.Helper()
		if _, err := f.pg.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}

	look(0, 4*time.Hour)
	look(4*time.Hour, 8*time.Hour)
	exec("alter table releases add constraint refused check (version <> '2.5.0')")
	if err := f.svc.LookAtApps(t.Context(), p, passNow.Add(36*time.Hour), passNow.Add(40*time.Hour)); err == nil {
		t.Error("a look that can't store a version didn't fail")
	}
	check("android 2.3.0 seen from 4h to 8h", "android 2.4.0 seen from 8h to 8h, new after 4h", "ios 1.0.0 seen from 40h to 40h")
	exec("alter table releases drop constraint refused")
	look(36*time.Hour, 40*time.Hour)
	check("android 2.3.0 seen from 4h to 8h", "android 2.4.0 seen from 8h to 8h, new after 4h",
		"android 2.5.0 seen from 40h to 40h, new after 36h", "ios 1.0.0 seen from 40h to 40h")
	if n := f.count(t, "releases"); n != 4 {
		t.Errorf("%d versions stored, want 4 and none of the project that wasn't looked at", n)
	}
	if n := f.count(t, "cron_state"); n != 0 {
		t.Error("a look moved when a pass last looked at every app")
	}

	if _, err := f.svc.apps(t.Context(), passNow.Add(42*time.Hour)); err != nil {
		t.Fatal(err)
	}
	look(40*time.Hour, 41*time.Hour)
	check("android 2.3.0 seen from 4h to 8h", "android 2.4.0 seen from 8h to 8h, new after 4h",
		"android 2.5.0 seen from 40h to 42h, new after 36h", "android 2.6.0 seen from 42h to 42h, new after 40h", "ios 1.0.0 seen from 40h to 41h")
}

// A look waits for a pass that is storing the same app's versions, and then finds them stored.
func TestLookWaitsForThePass(t *testing.T) {
	f := newFixture(t)
	p := f.keylessProject(t)
	for _, some := range []people{
		{platform: "android", version: "2.3.0", to: 200, at: 3 * time.Hour},
		{platform: "android", version: "2.4.0", to: 20, at: 7 * time.Hour},
	} {
		f.insert(t, some.events(p)...)
	}
	if err := f.svc.LookAtApps(t.Context(), p, passNow, passNow.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}

	pass, err := f.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pass.Rollback(t.Context()) }()
	write := dbwrite.New(pass)
	if err := write.LockAppReleases(t.Context(), dbwrite.LockAppReleasesParams{ProjectID: p, Platform: "android"}); err != nil {
		t.Fatal(err)
	}
	var lookErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		lookErr = f.svc.LookAtApps(t.Context(), p, passNow.Add(4*time.Hour), passNow.Add(8*time.Hour))
	}()
	testutil.WaitForAdvisoryLockWaiter(t, f.pg, done)
	select {
	case <-done:
		t.Fatalf("the look was done (%v) while a pass was at the same app", lookErr)
	default:
	}
	seen := postgres.NewTimestamptz(passNow.Add(7 * time.Hour))
	if err := write.CreateRelease(t.Context(), dbwrite.CreateReleaseParams{
		ID: xid.New().String(), ProjectID: p, Kind: string(App), Target: "android", Version: "2.4.0", Files: []string{},
		AfterTime: postgres.NewTimestamptz(passNow.Add(4 * time.Hour)), SeenTime: seen, LastSeenTime: seen,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pass.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if <-done; lookErr != nil {
		t.Fatal(lookErr)
	}

	var n int
	var first, last time.Time
	if err := f.pg.QueryRow(t.Context(), "select count(*), min(seen_time), max(last_seen_time) from releases where project_id = $1 and version = '2.4.0'", p).Scan(&n, &first, &last); err != nil {
		t.Fatal(err)
	}
	if n != 1 || !first.Equal(passNow.Add(7*time.Hour)) || !last.Equal(passNow.Add(8*time.Hour)) {
		t.Errorf("version 2.4.0 is stored %d times, seen from %s to %s, want once, first by the pass and then by the look", n, first, last)
	}
}

func TestDemoBeingBuilt(t *testing.T) {
	f := newFixture(t)
	p, start := f.keylessProject(t), postgres.NewTimestamptz(passNow.AddDate(0, 0, -30))
	f.insert(t, people{platform: "android", version: "2.3.0", to: 200, at: -time.Hour}.events(p)...)
	if err := dbwrite.New(f.pg).MarkCronRun(t.Context(), dbwrite.MarkCronRunParams{Task: "demo.start." + p, LastRunAt: start}); err != nil {
		t.Fatal(err)
	}
	for want, when := range []string{"while it is being built", "once it is finished"} {
		if _, err := f.svc.apps(t.Context(), passNow); err != nil {
			t.Fatal(err)
		}
		if n := f.count(t, "releases"); n != want {
			t.Errorf("%s a pass has stored %d versions of a demo's app, want %d", when, n, want)
		}
		if _, err := f.pg.Exec(t.Context(), "update projects set create_time = $1 where id = $2", start, p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIsTestBuild(t *testing.T) {
	for version, want := range map[string]bool{
		"2.5.0-alpha": true, "2.5.0-ALPHA.2": true, "2.5.0alpha2": true, "2.5.0-dev": true, "2.5.0+nightly.7": true, "2.5.0_nightly": true, "canary-1842": true,
		"2.4.0": false, "2.4.0-beta.3": false, "2.4.0rc1": false, "2.5.0-preview2": false, "2.4.0-release": false, "2.4.0-device": false, "2.4.0a3": false, "1842": false,
	} {
		if got := isTestBuild(version); got != want {
			t.Errorf("isTestBuild(%q) = %t, want %t", version, got, want)
		}
	}
}
