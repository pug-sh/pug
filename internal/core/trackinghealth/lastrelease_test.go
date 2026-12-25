package trackinghealth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/pug-sh/pug/internal/core/releases"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
)

// fakeReleases holds a project's new versions, as *releases.Service returns them.
type fakeReleases struct {
	versions []releases.Release
	err      error
	reads    int
}

func (f *fakeReleases) List(_ context.Context, projectIDs []string, from, to time.Time) (map[string][]releases.Release, error) {
	f.reads++
	out := make(map[string][]releases.Release)
	for _, v := range f.versions {
		if !v.Seen.Before(from) && v.Seen.Before(to) {
			out[projectIDs[0]] = append(out[projectIDs[0]], v)
		}
	}
	slices.SortStableFunc(out[projectIDs[0]], func(a, b releases.Release) int { return a.Seen.Compare(b.Seen) })
	return out, f.err
}

// website is a new version of the site that pug saw at seen, 15 minutes after it last saw the one before.
func website(seen time.Time) releases.Release {
	return releases.Release{Kind: releases.Website, Target: "app.example.com", After: seen.Add(-15 * time.Minute), Seen: seen}
}

// longAgo is the test's project, created long before its events.
var longAgo = Project{ID: projectID, CreateTime: on(-900, 0), Timezone: "UTC"}

// said is what an answer says about a version.
func said(r *commonreleasesv1.Release) string {
	name := r.GetHostname()
	if name == "" {
		name = r.GetPlatform() + " " + r.GetVersion()
	}
	return name + r.GetReleaseTime().AsTime().Format(", Jan 2 15:04")
}

// An event that stopped names the version that went out last before it would have come again.
func TestStoppedEventRelease(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	web := map[string]string{"$platform": "web"}
	f.insert(slices.Concat(
		// Everyone who sends the others keeps visiting, or those stopped with their visitors.
		daily{kind: "page_view", n: 48, pool: 48, first: 60, auto: web}.events("", now),
		// Each was last seen at 11:00, and was due again after half an hour, an hour and 6 hours.
		daily{kind: "often", n: 48, pool: 48, first: 60, last: 10, auto: web}.events("", now),
		daily{kind: "early", n: 24, pool: 24, first: 60, last: 20, auto: web}.events("", now),
		daily{kind: "seldom", n: 4, pool: 20, first: 60, last: 6, auto: web}.events("", now),
	)...)
	early, often, seldom := on(-10, 11), on(0, 11), on(4, 11) // February 18 and 28, and March 4
	type names map[string]string
	for _, tc := range []struct {
		name     string
		versions []releases.Release
		want     names
	}{
		{"none", nil, names{}},
		{"a quarter of an hour before", []releases.Release{website(often.Add(-15 * time.Minute))}, names{"often": "app.example.com, Feb 28 10:45"}},
		{"24 hours before", []releases.Release{website(early.Add(-day24))}, names{"early": "app.example.com, Feb 17 11:00"}},
		{"longer before", []releases.Release{website(early.Add(-day24 - time.Minute))}, names{}},
		{"at pug's next read", []releases.Release{website(often.Add(10 * time.Minute))}, names{"often": "app.example.com, Feb 28 11:10"}},
		{"an hour after one that many send", []releases.Release{website(often.Add(time.Hour))}, names{}},
		{"5 hours after one that few send", []releases.Release{website(seldom.Add(5 * time.Hour))}, names{"seldom": "app.example.com, Mar 4 16:00"}},
		{"at the read after it was due", []releases.Release{website(seldom.Add(6*time.Hour + 10*time.Minute))}, names{"seldom": "app.example.com, Mar 4 17:10"}},
		{"7 hours after it", []releases.Release{website(seldom.Add(7 * time.Hour))}, names{}},
		{
			"one for each", []releases.Release{website(early), website(often), website(seldom)},
			names{"early": "app.example.com, Feb 18 11:00", "often": "app.example.com, Feb 28 11:00", "seldom": "app.example.com, Mar 4 11:00"},
		},
		{
			"an app's", []releases.Release{{Kind: releases.App, Target: "android", Version: "2.4.0", After: often.Add(-time.Hour), Seen: often}},
			names{"often": "android 2.4.0, Feb 28 11:00"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeReleases{versions: tc.versions}
			f.svc.releases = reader
			events := f.check(Project{}, now, stoppedEvents).GetStoppedEvents().GetEvents()
			if len(events) != 3 || reader.reads != 1 {
				t.Errorf("%d events after %d reads of the versions, want 3 after one", len(events), reader.reads)
			}
			got := names{}
			for _, e := range events {
				if e.HasLastRelease() {
					got[e.GetEventKind()] = said(e.GetLastRelease())
				}
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("each event's version (-want +got):\n%s", diff)
			}

			// What stopped in a span says the same.
			stopped, _, err := f.svc.StoppedIn(t.Context(), longAgo, on(-13, 0), on(10, 0))
			if err != nil || len(stopped) != 3 {
				t.Fatalf("StoppedIn = %v, %v, want 3 events", stopped, err)
			}
			got = names{}
			for _, e := range stopped {
				if e.LastRelease != nil {
					got[e.Kind] = said(e.LastRelease)
				}
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("each event's version in a span (-want +got):\n%s", diff)
			}
		})
	}
}

// With new versions off nothing reads them, and neither does a project whose events all go on.
func TestStoppedEventsReadVersionsOnlyWhenNeeded(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	visits := daily{kind: "page_view", n: 8, pool: 20, first: 60}
	f.insert(visits.events("", now)...)
	reader := &fakeReleases{versions: []releases.Release{website(on(1, 11))}}
	f.svc.releases = reader
	if c := f.check(Project{}, now, stoppedEvents); c.GetState() != ok || reader.reads != 0 {
		t.Errorf("state = %v after %d reads of the versions, want OK and none", c.GetState(), reader.reads)
	}

	f.svc.releases = nil
	f.insert(daily{kind: "signup", n: 4, pool: 20, first: 60, last: 10}.events("", now)...)
	c := f.check(Project{}, now, stoppedEvents)
	if got := c.GetStoppedEvents().GetEvents(); len(got) != 1 || got[0].HasLastRelease() {
		t.Errorf("events = %v, want signup without a version", got)
	}
}

// Without its versions the answer would read as if there were none.
func TestStoppedEventsFailWithoutTheirVersions(t *testing.T) {
	f := setup(t)
	now := on(10, 12)
	f.insert(slices.Concat(
		daily{kind: "page_view", n: 8, pool: 20, first: 60}.events("", now),
		daily{kind: "signup", n: 4, pool: 20, first: 60, last: 10}.events("", now),
	)...)
	f.svc.releases = &fakeReleases{err: errRead}
	logs := captureLogs(t)
	if c := f.check(Project{}, now, stoppedEvents); c.GetState() != unknown {
		t.Errorf("state = %v, want UNKNOWN", c.GetState())
	}
	if logs.Len() > 0 {
		t.Errorf("the check logged what the releases service had logged and recorded: %s", logs)
	}
	if got, _, err := f.svc.StoppedIn(t.Context(), longAgo, on(-5, 0), on(9, 0)); !errors.Is(err, errRead) {
		t.Errorf("StoppedIn = %v, %v, want the read's error", got, err)
	}
}

// A nil *releases.Service in the interface wouldn't be nil.
func TestNewServiceWithoutReleases(t *testing.T) {
	if s := NewService(&chdb.Conn{Conn: &fakeClickHouse{}}, nil); s.releases != nil {
		t.Errorf("releases = %v, want nil", s.releases)
	}
}
