package findings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/releases"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// fakeReleases answers List from versions as *releases.Service does: with those first seen in [from, to), the earliest first.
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

// siteVersion is a new version of a website that pug saw at seen, and appVersion one of an app.
func siteVersion(host string, seen time.Time) releases.Release {
	return releases.Release{Kind: releases.Website, Target: host, Version: "0123abcd", After: seen.Add(-15 * time.Minute), Seen: seen}
}

func appVersion(platform, version string, seen time.Time) releases.Release {
	return releases.Release{Kind: releases.App, Target: platform, Version: version, After: seen.Add(-15 * time.Minute), Seen: seen}
}

// siteNote is a note about a website's versions that pug saw from first to last.
func siteNote(id string, first, last time.Time) annotations.KeyedNote {
	return annotations.KeyedNote{ID: id, Span: annotations.Span{Start: first.Add(-15 * time.Minute), End: last}}
}

// deleted is n once someone deleted it.
func deleted(n annotations.KeyedNote) annotations.KeyedNote {
	n.Dismissed = true
	return n
}

// appNote is a note about version on the platforms whose times pug saw it at are seen.
func appNote(id, version string, seen map[string]time.Time) annotations.KeyedNote {
	b := annotationsv1.AppRelease_builder{Version: proto.String(version)}
	for platform, at := range seen {
		b.Platforms = append(b.Platforms, annotationsv1.AppReleasePlatform_builder{Platform: &platform, ReleaseTime: timestamppb.New(at)}.Build())
	}
	return annotations.KeyedNote{ID: id, Details: annotationsv1.ReleaseDetails_builder{App: b.Build()}.Build()}
}

// named returns the versions of an answer to anHour, each as what it is of, when it was seen, before or after the window's
// start, and its note.
func named(t *testing.T, tz string, versions *fakeReleases, notes map[string][]annotations.KeyedNote) []string {
	t.Helper()
	f := &fakeCounter{counts: []int64{1000, 1000, 1000, 1000, 1000}, total: value("", 1000, 1000), newest: longAgo.Add(-time.Minute)}
	got, err := (&Service{counts: f, notes: &fakeNotes{keyed: notes}, releases: versions}).Explain(t.Context(), "proj", tz, anHour().Build(), longAgo)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range got.GetReleases() {
		var what string
		switch website, app := r.HasHostname(), r.HasPlatform() && r.HasVersion(); {
		case website && !r.HasPlatform() && !r.HasVersion():
			what = r.GetHostname()
		case app && !website:
			what = r.GetPlatform() + " " + r.GetVersion()
		default:
			t.Errorf("%v is neither a website's nor an app's", r)
		}
		if at := r.GetLatestTime().AsTime(); at.Sub(r.GetEarliestTime().AsTime()) != 15*time.Minute {
			t.Errorf("%s went out between %s and %s, want the quarter hour before pug saw it", what, r.GetEarliestTime().AsTime(), at)
		}
		out = append(out, fmt.Sprintf("%s %s note %q", what, r.GetLatestTime().AsTime().Sub(noon), r.GetAnnotationId()))
	}
	return out
}

func TestExplainNamesNewVersions(t *testing.T) {
	const day = 24 * time.Hour
	many := make([]releases.Release, 0, 22)
	for i := range 22 {
		many = append(many, siteVersion("example.com", noon.Add(-time.Duration(i+1)*time.Hour)))
	}
	nearest := make([]string, 0, 20)
	for i := range 20 {
		nearest = append(nearest, fmt.Sprintf("example.com -%dh0m0s note \"\"", i+1))
	}
	for _, c := range []struct {
		name     string
		tz       string
		versions []releases.Release
		notes    map[string][]annotations.KeyedNote
		want     []string
	}{
		{
			name: "from a day before the window to its end, the nearest to its start first",
			versions: []releases.Release{
				siteVersion("example.com", noon.Add(-day-time.Second)),
				siteVersion("example.com", noon.Add(-day)),
				appVersion("android", "2.4.0-beta.3", noon.Add(-20*time.Minute)),
				appVersion("ios", "2.4.0", noon.Add(30*time.Minute)),
				siteVersion("example.com", noon.Add(time.Hour)), // the window's end
			},
			want: []string{`android 2.4.0-beta.3 -20m0s note ""`, `ios 2.4.0 30m0s note ""`, `example.com -24h0m0s note ""`},
		},
		{name: "20 at most", versions: many, want: nearest},
		{
			// 20:00 UTC is the next day in Kolkata, where noon is the 15th too.
			name: "two websites' notes of one day, in the project's zone",
			tz:   "Asia/Kolkata",
			versions: []releases.Release{
				siteVersion("example.com", noon.Add(-16*time.Hour)), siteVersion("app.example.com", noon.Add(-15*time.Hour)),
				siteVersion("example.com", noon.Add(-2*time.Hour)), siteVersion("example.com", noon.Add(-23*time.Hour)),
			},
			notes: map[string][]annotations.KeyedNote{
				"website:example.com:2026-12-15":     {siteNote("site", noon.Add(-16*time.Hour), noon.Add(-2*time.Hour))},
				"website:app.example.com:2026-12-15": {siteNote("app", noon.Add(-15*time.Hour), noon.Add(-15*time.Hour))},
				"website:example.com:2026-12-14":     {siteNote("daybefore", noon.Add(-23*time.Hour), noon.Add(-23*time.Hour))},
			},
			want: []string{
				`example.com -2h0m0s note "site"`, `app.example.com -15h0m0s note "app"`,
				`example.com -16h0m0s note "site"`, `example.com -23h0m0s note "daybefore"`,
			},
		},
		{
			name:     "not one whose note was deleted",
			versions: []releases.Release{siteVersion("example.com", noon.Add(-2*time.Hour)), siteVersion("app.example.com", noon.Add(-time.Hour)), appVersion("ios", "2.4.0", noon.Add(-3*time.Hour))},
			notes: map[string][]annotations.KeyedNote{
				"website:app.example.com:2026-12-15": {deleted(siteNote("site", noon.Add(-time.Hour), noon.Add(-time.Hour)))},
				"app:2.4.0":                          {deleted(appNote("app", "2.4.0", map[string]time.Time{"ios": noon.Add(-3 * time.Hour)}))},
			},
			want: []string{`example.com -2h0m0s note ""`},
		},
		{
			// 23:00 UTC on the 14th is the 15th in Kolkata, so today's zone puts these under other days than their notes' keys. The
			// project was in UTC when pug wrote example.com's and app.example.com's, and in Los Angeles for shop.example.com's.
			name: "by the notes of the zones the project had before",
			tz:   "Asia/Kolkata",
			versions: []releases.Release{
				siteVersion("example.com", noon.Add(-13*time.Hour)), siteVersion("app.example.com", noon.Add(-13*time.Hour)),
				siteVersion("app.example.com", noon.Add(-4*time.Hour)), siteVersion("shop.example.com", noon.Add(-7*time.Hour)),
			},
			notes: map[string][]annotations.KeyedNote{
				"website:example.com:2026-12-14":      {deleted(siteNote("deleted", noon.Add(-13*time.Hour), noon.Add(-13*time.Hour)))},
				"website:app.example.com:2026-12-14":  {siteNote("eve", noon.Add(-13*time.Hour), noon.Add(-13*time.Hour))},
				"website:app.example.com:2026-12-15":  {siteNote("day", noon.Add(-4*time.Hour), noon.Add(-4*time.Hour))},
				"website:shop.example.com:2026-12-14": {siteNote("west", noon.Add(-7*time.Hour), noon.Add(-7*time.Hour))},
			},
			want: []string{
				`app.example.com -4h0m0s note "day"`, `shop.example.com -7h0m0s note "west"`, `app.example.com -13h0m0s note "eve"`,
			},
		},
		{
			// After the zone changed, pug wrote the versions of a day by the new one into its note too.
			name:     "in two notes, by the one that is still there",
			versions: []releases.Release{siteVersion("example.com", noon.Add(-13*time.Hour)), siteVersion("app.example.com", noon.Add(-13*time.Hour))},
			notes: map[string][]annotations.KeyedNote{
				"website:example.com:2026-12-14":     {deleted(siteNote("first", noon.Add(-13*time.Hour), noon.Add(-13*time.Hour)))},
				"website:example.com:2026-12-15":     {siteNote("second", noon.Add(-13*time.Hour), noon.Add(-2*time.Hour))},
				"website:app.example.com:2026-12-14": {siteNote("first", noon.Add(-13*time.Hour), noon.Add(-13*time.Hour))},
				"website:app.example.com:2026-12-15": {deleted(siteNote("second", noon.Add(-13*time.Hour), noon.Add(-2*time.Hour)))},
			},
			want: []string{`example.com -13h0m0s note "second"`, `app.example.com -13h0m0s note "first"`},
		},
		{
			// Pug saw one at 23:45 and one at midnight, when the next day's note starts. The last came out since the pass.
			name: "not by a note that starts with it, nor by one that ended before",
			versions: []releases.Release{
				siteVersion("example.com", noon.Add(-12*time.Hour-15*time.Minute)), siteVersion("example.com", noon.Add(-12*time.Hour)),
				siteVersion("example.com", noon.Add(-time.Hour)),
			},
			notes: map[string][]annotations.KeyedNote{
				"website:example.com:2026-12-14": {deleted(siteNote("eve", noon.Add(-20*time.Hour), noon.Add(-12*time.Hour-15*time.Minute)))},
				"website:example.com:2026-12-15": {siteNote("day", noon.Add(-12*time.Hour), noon.Add(-12*time.Hour))},
			},
			want: []string{`example.com -1h0m0s note ""`, `example.com -12h0m0s note "day"`},
		},
		{
			// iOS got it 5 days after Android, in Android's note. macOS got it back 40 days later, in a note of its own, and
			// Linux with iOS, in neither yet.
			name: "two notes of an app's version, each with its platforms",
			versions: []releases.Release{
				appVersion("ios", "2.4.0", noon.Add(-2*time.Hour)), appVersion("linux", "2.4.0", noon.Add(-2*time.Hour)), appVersion("macos", "2.4.0", noon.Add(-time.Hour)),
			},
			notes: map[string][]annotations.KeyedNote{"app:2.4.0": {
				appNote("first", "2.4.0", map[string]time.Time{"android": noon.Add(-5 * day), "ios": noon.Add(-2 * time.Hour), "macos": noon.Add(-40 * day)}),
				appNote("second", "2.4.0", map[string]time.Time{"macos": noon.Add(-time.Hour)}),
			}},
			want: []string{`macos 2.4.0 -1h0m0s note "second"`, `ios 2.4.0 -2h0m0s note "first"`, `linux 2.4.0 -2h0m0s note ""`},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := named(t, c.tz, &fakeReleases{versions: c.versions}, c.notes); !slices.Equal(got, c.want) {
				t.Errorf("releases:\n%q\nwant:\n%q", got, c.want)
			}
		})
	}
}

// The week's summary counts through Count, and shows no versions, so it doesn't pay for reading them.
func TestCountReadsNoVersions(t *testing.T) {
	versions := &fakeReleases{versions: []releases.Release{siteVersion("example.com", noon.Add(-time.Hour))}}
	f := &fakeCounter{counts: []int64{1000, 1000, 1000, 1000, 1000}, total: value("", 1000, 1000), newest: longAgo.Add(-time.Minute)}
	got, err := (&Service{counts: f, notes: &fakeNotes{}, releases: versions}).Count(t.Context(), "proj", "", anHour().Build(), longAgo, 5)
	if err != nil {
		t.Fatal(err)
	}
	if versions.reads != 0 || len(got.GetReleases()) != 0 {
		t.Errorf("%d reads of the versions and %d of them, want none", versions.reads, len(got.GetReleases()))
	}
}

func TestExplainFailsWithoutItsVersions(t *testing.T) {
	broken := errors.New("connection reset")
	version := []releases.Release{siteVersion("example.com", noon.Add(-time.Hour))}
	for name, s := range map[string]*Service{
		"versions": {notes: &fakeNotes{}, releases: &fakeReleases{err: broken}},
		"notes":    {notes: &fakeNotes{keyedErr: broken}, releases: &fakeReleases{versions: version}},
	} {
		s.counts = &fakeCounter{counts: []int64{1000, 1000, 1000, 1000, 1000}, total: value("", 1000, 1000), newest: longAgo.Add(-time.Minute)}
		if got, err := s.Explain(t.Context(), "proj", "", anHour().Build(), longAgo); !errors.Is(err, broken) || got != nil {
			t.Errorf("with no %s to read: %v, %v; want no finding and the read's error", name, got, err)
		}
	}
}

// A server with new versions' notes off names no versions, as no chart shows any.
func TestExplainWithoutVersions(t *testing.T) {
	f := &fakeCounter{counts: []int64{1000, 1000, 1000, 1000, 1000}, total: value("", 1000, 1000), newest: longAgo.Add(-time.Minute)}
	got, err := (&Service{counts: f, notes: &fakeNotes{keyedErr: errors.New("read")}}).Explain(t.Context(), "proj", "", anHour().Build(), longAgo)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.GetReleases()); n != 0 {
		t.Errorf("%d versions, want none", n)
	}
}
