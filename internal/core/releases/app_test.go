package releases

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/autoprop"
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
