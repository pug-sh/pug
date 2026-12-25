package releases

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &logs
}

// One site that doesn't answer is its own trouble. When none does, the job most likely can't reach the web.
func TestNothingAnswers(t *testing.T) {
	for _, tt := range []struct {
		name  string
		sites int
		first reply
		fails bool
	}{
		{"four sites", 4, reply{offline: true}, false},
		{"five sites", 5, reply{offline: true}, true},
		{"five sites, one of which turns pug away", 5, reply{status: 403}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			id, _ := f.project(t)
			for i := range tt.sites {
				host := fmt.Sprintf("s%d.example.com", i)
				f.visitors(t, id, host, siteVisitors, passNow.Add(-time.Hour))
				f.web.sites["https://"+host+"/"] = reply{offline: true}
			}
			f.web.sites["https://s0.example.com/"] = tt.first
			if _, err := f.svc.Pass(t.Context(), passNow); (err != nil) != tt.fails {
				t.Errorf("Pass: %v, want a failure %t", err, tt.fails)
			}
		})
	}
}

func TestPassLogs(t *testing.T) {
	f := newFixture(t)
	id, key := f.project(t)
	for _, host := range []string{"example.com", "away.example.com", "offline.example.com", "bare.example.com"} {
		f.visitors(t, id, host, siteVisitors, passNow.Add(-time.Hour))
	}
	f.web.sites["https://away.example.com/robots.txt"] = reply{body: turnedAway}
	f.web.sites["https://offline.example.com/"] = reply{offline: true}
	f.web.sites["https://bare.example.com/"] = reply{body: "<p>Hello</p>"}
	page := func(name string) reply { return reply{body: `<script src="/` + name + `.js"></script>` + key} }
	f.web.sites[home] = page("a1")
	logs := captureLogs(t)
	pass := func(n int) (Result, string) {
		t.Helper()
		logs.Reset()
		res, err := f.svc.Pass(t.Context(), passNow.Add(time.Duration(n)*passEvery))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(logs.String()) {
			if strings.Contains(line, "example.com") {
				t.Errorf("a log line names a site: %s", line)
			}
		}
		return res, logs.String()
	}

	got, log := pass(0)
	if want := (Result{Sites: 4, Read: 1, TurnedAway: 1, Unreachable: 1, NoFiles: 1, Looked: 1, KeysFound: 1}); got != want {
		t.Errorf("the first pass counted %+v, want %+v", got, want)
	}
	if want := `msg="releases pass" sites=4 read=1 turned_away=1 unreachable=1 no_files=1 looked=1 keys_found=1 website_versions=0 app_versions=0 failed=false`; strings.Count(log, want) != 1 {
		t.Errorf("the log is %q, want one line with %q", log, want)
	}
	if got, _ := pass(1); got.WebsiteVersions > 0 {
		t.Errorf("a site's first version counts as %d new ones, want none", got.WebsiteVersions)
	}
	f.web.sites[home] = page("a2")
	pass(2)
	if got, log := pass(3); got.WebsiteVersions != 1 || !strings.Contains(log, "a project's site has a new version") || !strings.Contains(log, id) {
		t.Errorf("the pass that settles a new version counted %+v and logged %q", got, log)
	}
	// A count that Result gains has to reach the log too.
	if n := reflect.TypeFor[Result]().NumField(); n != 9 {
		t.Errorf("Result has %d counts, and this test knows 9: add the new one to the log line and here", n)
	}
}

// Neither half of a pass stops the other when it fails, and slow sites can't use up the apps' time.
func TestPassGoesOn(t *testing.T) {
	for _, tt := range []struct {
		name            string
		drop            string // a table that one half reads
		timeUp          bool   // the pass's time is up while it asks the first site
		sites, versions int    // what is stored
	}{
		{"the websites fail", "dashboard_event_rollup_30m", false, 0, 1},
		{"the apps fail", "events", false, 1, 0},
		{"the sites are slow", "", true, 0, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			id, key := f.project(t)
			f.visitors(t, id, "example.com", siteVisitors, passNow.Add(-time.Hour))
			f.insert(t, people{platform: "ios", version: "2.3.0", to: 20, at: -time.Minute}.events(id)...)
			f.web.sites[home] = reply{body: ownFiles + key}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.timeUp {
				f.web.onAsk = cancel
			}
			if tt.drop != "" {
				if err := f.ch.Conn.Exec(t.Context(), "DROP TABLE "+tt.drop+" SYNC"); err != nil {
					t.Fatal(err)
				}
			}
			res, err := f.svc.Pass(ctx, passNow)
			if err == nil {
				t.Error("the pass succeeded, want a failure")
			}
			if res.Unreachable > 0 {
				t.Errorf("%d sites count as unreachable, want none", res.Unreachable)
			}
			if sites, versions := f.count(t, "release_sites"), f.count(t, "releases"); sites != tt.sites || versions != tt.versions {
				t.Errorf("%d sites and %d versions stored, want %d and %d", sites, versions, tt.sites, tt.versions)
			}
		})
	}
}
