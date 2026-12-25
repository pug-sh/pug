package notes

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/releases"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// ist is Asia/Kolkata's offset, whose midnight is 18:30 UTC.
var ist = time.FixedZone("IST", 5*60*60+30*60)

// july is a time in ist, of July 2026 for a day from 1 to 31.
func july(d, hh, mm int) time.Time { return time.Date(2026, 7, d, hh, mm, 0, 0, ist) }

// site is a new version of a website that pug saw at seen, 15 minutes after it last saw the one before.
func site(host string, seen time.Time) releases.Release {
	return releases.Release{Kind: releases.Website, Target: host, After: seen.Add(-15 * time.Minute), Seen: seen}
}

// app is a new version of an app that was out on platform at seen, and wasn't 15 minutes before. A third of the people there
// had it at once.
func app(platform, version string, seen time.Time) releases.Release {
	return thirdAt(few(platform, version, seen), seen)
}

// few is app, but a third of the people never had the version.
func few(platform, version string, seen time.Time) releases.Release {
	return releases.Release{
		Kind: releases.App, Target: platform, Version: version, After: seen.Add(-15 * time.Minute), Seen: seen,
		Visitors: 214, PlatformVisitors: 1840,
	}
}

// thirdAt is v, which a third of its platform's people had first at at.
func thirdAt(v releases.Release, at time.Time) releases.Release {
	v.Adopted = at
	return v
}

// threeADay is three versions of host on each of the days of July.
func threeADay(host string, days ...int) []releases.Release {
	var versions []releases.Release
	for _, d := range days {
		versions = append(versions, site(host, july(d, 9, 0)), site(host, july(d, 13, 0)), site(host, july(d, 17, 0)))
	}
	return versions
}

// onDays is a version of host at noon on each of the days of July.
func onDays(host string, days ...int) []releases.Release {
	versions := make([]releases.Release, len(days))
	for i, d := range days {
		versions[i] = site(host, july(d, 12, 0))
	}
	return versions
}

func TestReleaseNotes(t *testing.T) {
	const host = "app.example.com"
	for _, c := range []struct {
		name     string
		versions []releases.Release
		now      time.Time
		want     []string // each note's key, span and text
		tooOften int
	}{
		{
			name:     "one version of a website",
			versions: []releases.Release{site(host, july(9, 14, 20))},
			now:      july(9, 14, 25),
			want:     []string{"website:app.example.com:2026-07-09 | Jul 9 14:05 to Jul 9 14:20 | New version of app.example.com, seen at 14:20."},
		},
		{
			name: "seven on one day",
			versions: []releases.Release{
				site(host, july(9, 8, 57)), site(host, july(9, 10, 0)), site(host, july(9, 11, 30)), site(host, july(9, 13, 0)),
				site(host, july(9, 15, 15)), site(host, july(9, 17, 0)), site(host, july(9, 18, 40)),
			},
			now:  july(9, 18, 45),
			want: []string{"website:app.example.com:2026-07-09 | Jul 9 08:42 to Jul 9 18:40 | 7 new versions of app.example.com, 08:57 to 18:40."},
		},
		{
			name:     "either side of the project's midnight",
			versions: []releases.Release{site(host, july(9, 23, 50)), site(host, july(10, 0, 20))},
			now:      july(10, 0, 25),
			want: []string{
				"website:app.example.com:2026-07-09 | Jul 9 23:35 to Jul 9 23:50 | New version of app.example.com, seen at 23:50.",
				"website:app.example.com:2026-07-10 | Jul 10 00:05 to Jul 10 00:20 | New version of app.example.com, seen at 00:20.",
			},
		},
		{
			name:     "two websites on one day",
			versions: []releases.Release{site(host, july(9, 9, 0)), site("example.com", july(9, 10, 0)), site(host, july(9, 11, 0))},
			now:      july(9, 12, 0),
			want: []string{
				"website:app.example.com:2026-07-09 | Jul 9 08:45 to Jul 9 11:00 | 2 new versions of app.example.com, 09:00 to 11:00.",
				"website:example.com:2026-07-09 | Jul 9 09:45 to Jul 9 10:00 | New version of example.com, seen at 10:00.",
			},
		},
		{
			name:     "a version pug saw at the instant it last saw the one before: a minute, the shortest a note can be",
			versions: []releases.Release{{Kind: releases.Website, Target: host, After: july(9, 14, 20), Seen: july(9, 14, 20)}},
			now:      july(9, 14, 25),
			want:     []string{"website:app.example.com:2026-07-09 | Jul 9 14:19 to Jul 9 14:20 | New version of app.example.com, seen at 14:20."},
		},
		{
			name: "which keeps its start when another joins it",
			versions: []releases.Release{
				{Kind: releases.Website, Target: host, After: july(9, 14, 20), Seen: july(9, 14, 20)}, site(host, july(9, 15, 0)),
			},
			now:  july(9, 15, 5),
			want: []string{"website:app.example.com:2026-07-09 | Jul 9 14:19 to Jul 9 15:00 | 2 new versions of app.example.com, 14:20 to 15:00."},
		},
		{
			name:     "an app on one platform",
			versions: []releases.Release{app("android", "2.4.0", july(3, 11, 0))},
			now:      july(3, 11, 5),
			want:     []string{"app:2.4.0 | Jul 3 10:45 to Jul 3 11:00 | Version 2.4.0 on Android. 214 of 1,840 people had it in its first day."},
		},
		{
			name:     "on two platforms the same day",
			versions: []releases.Release{app("android", "2.4.0", july(3, 11, 0)), app("ios", "2.4.0", july(3, 16, 0))},
			now:      july(3, 17, 0),
			want:     []string{"app:2.4.0 | Jul 3 10:45 to Jul 3 11:00 | Version 2.4.0 on Android and iOS."},
		},
		{
			name:     "on another two days later",
			versions: []releases.Release{app("android", "2.4.0", july(3, 11, 0)), app("ios", "2.4.0", july(5, 16, 0))},
			now:      july(5, 17, 0),
			want:     []string{"app:2.4.0 | Jul 3 10:45 to Jul 3 11:00 | Version 2.4.0 on Android from Jul 3 and iOS from Jul 5."},
		},
		{
			name:     "28 days later",
			versions: []releases.Release{app("android", "2.4.0", july(1, 11, 0)), app("ios", "2.4.0", july(29, 16, 0))},
			now:      july(29, 17, 0),
			want:     []string{"app:2.4.0 | Jul 1 10:45 to Jul 1 11:00 | Version 2.4.0 on Android from Jul 1 and iOS from Jul 29."},
		},
		{
			name:     "29 days later: a note of its own",
			versions: []releases.Release{app("android", "2.4.0", july(1, 11, 0)), app("ios", "2.4.0", july(30, 10, 0))},
			now:      july(30, 17, 0),
			want:     []string{"app:2.4.0 | Jul 30 09:45 to Jul 30 10:00 | Version 2.4.0 on iOS. 214 of 1,840 people had it in its first day."},
		},
		{
			name:     "that few people had",
			versions: []releases.Release{few("android", "2.4.0", july(9, 9, 0))},
			now:      july(9, 12, 0),
		},
		{
			name:     "a beta that a third had",
			versions: []releases.Release{app("android", "2.4.0-beta.3", july(9, 9, 0))},
			now:      july(9, 12, 0),
			want:     []string{"app:2.4.0-beta.3 | Jul 9 08:45 to Jul 9 09:00 | Version 2.4.0-beta.3 on Android. 214 of 1,840 people had it in its first day."},
		},
		{
			name:     "a third on one platform, few on the next",
			versions: []releases.Release{app("android", "2.4.0", july(3, 11, 0)), few("ios", "2.4.0", july(5, 16, 0))},
			now:      july(5, 17, 0),
			want:     []string{"app:2.4.0 | Jul 3 10:45 to Jul 3 11:00 | Version 2.4.0 on Android from Jul 3 and iOS from Jul 5."},
		},
		{
			name:     "few on the first platform, a third on the next",
			versions: []releases.Release{few("android", "2.4.0", july(3, 11, 0)), app("ios", "2.4.0", july(5, 16, 0))},
			now:      july(5, 17, 0),
			want:     []string{"app:2.4.0 | Jul 3 10:45 to Jul 3 11:00 | Version 2.4.0 on Android from Jul 3 and iOS from Jul 5."},
		},
		{
			name:     "a third 20 days later: a note at its own time",
			versions: []releases.Release{thirdAt(few("android", "2.4.0", july(1, 11, 0)), july(21, 9, 0))},
			now:      july(21, 9, 5),
			want:     []string{"app:2.4.0 | Jul 1 10:45 to Jul 1 11:00 | Version 2.4.0 on Android. 214 of 1,840 people had it in its first day."},
		},
		{
			name:     "a third 20 days later on the first of two platforms",
			versions: []releases.Release{thirdAt(few("android", "2.4.0", july(1, 11, 0)), july(21, 9, 0)), few("ios", "2.4.0", july(5, 16, 0))},
			now:      july(22, 23, 55),
			want:     []string{"app:2.4.0 | Jul 1 10:45 to Jul 1 11:00 | Version 2.4.0 on Android from Jul 1 and iOS from Jul 5."},
		},
		{
			name:     "a third the day before yesterday",
			versions: []releases.Release{thirdAt(few("android", "2.4.0", july(1, 11, 0)), july(21, 9, 0))},
			now:      july(23, 0, 0),
		},
		{
			name:     "a third on one platform, and few on another 29 days later: no note of its own",
			versions: []releases.Release{app("android", "2.4.0", july(1, 11, 0)), few("ios", "2.4.0", july(30, 10, 0))},
			now:      july(30, 17, 0),
		},
		{
			name:     "a website with versions on 5 of the 28 days before",
			versions: onDays(host, 2, 9, 16, 23, 28, 30),
			now:      july(30, 13, 0),
			tooOften: 1,
		},
		{
			name:     "on 4, and on the 29th day before",
			versions: onDays(host, 1, 9, 16, 23, 29, 30),
			now:      july(30, 13, 0),
			want: []string{
				"website:app.example.com:2026-07-29 | Jul 29 11:45 to Jul 29 12:00 | New version of app.example.com, seen at 12:00.",
				"website:app.example.com:2026-07-30 | Jul 30 11:45 to Jul 30 12:00 | New version of app.example.com, seen at 12:00.",
			},
		},
		{
			name:     "three versions a day on 4 days, and another website's",
			versions: slices.Concat(threeADay(host, 2, 9, 16, 23), onDays("example.com", 24), onDays(host, 30)),
			now:      july(30, 13, 0),
			want:     []string{"website:app.example.com:2026-07-30 | Jul 30 11:45 to Jul 30 12:00 | New version of app.example.com, seen at 12:00."},
		},
		{
			name: "an app with versions on 5 days, and a website",
			versions: []releases.Release{
				app("android", "2.1.0", july(6, 9, 0)), app("ios", "2.1.1", july(9, 9, 0)), app("android", "2.2.0", july(14, 9, 0)),
				app("ios", "2.2.1", july(18, 9, 0)), app("macos", "2.3.0", july(24, 9, 0)), site(host, july(30, 12, 0)),
			},
			now:  july(30, 13, 0),
			want: []string{"website:app.example.com:2026-07-30 | Jul 30 11:45 to Jul 30 12:00 | New version of app.example.com, seen at 12:00."},
		},
		{
			name: "two versions that reached three platforms on three days each count twice, not six times",
			versions: []releases.Release{
				app("android", "2.2.0", july(6, 9, 0)), app("ios", "2.2.0", july(7, 9, 0)), app("macos", "2.2.0", july(8, 9, 0)),
				app("android", "2.3.0", july(16, 9, 0)), app("ios", "2.3.0", july(17, 9, 0)), app("macos", "2.3.0", july(18, 9, 0)),
				app("android", "2.4.0", july(30, 9, 0)),
			},
			now:  july(30, 13, 0),
			want: []string{"app:2.4.0 | Jul 30 08:45 to Jul 30 09:00 | Version 2.4.0 on Android. 214 of 1,840 people had it in its first day."},
		},
		{
			name: "five versions, on whichever platform",
			versions: []releases.Release{
				app("android", "2.1.0", july(6, 9, 0)), app("ios", "2.1.1", july(9, 9, 0)), app("android", "2.2.0", july(14, 9, 0)),
				app("ios", "2.2.1", july(18, 9, 0)), app("macos", "2.3.0", july(24, 9, 0)), app("android", "2.4.0", july(30, 9, 0)),
			},
			now:      july(30, 13, 0),
			tooOften: 1,
		},
		{
			name: "versions that few had, on five days, don't count",
			versions: []releases.Release{
				few("android", "2.3.1", july(6, 9, 0)), few("android", "2.3.2", july(9, 9, 0)), few("android", "2.3.3", july(14, 9, 0)),
				few("android", "2.3.4", july(18, 9, 0)), few("android", "2.3.5", july(24, 9, 0)), app("android", "2.4.0", july(30, 9, 0)),
			},
			now:  july(30, 13, 0),
			want: []string{"app:2.4.0 | Jul 30 08:45 to Jul 30 09:00 | Version 2.4.0 on Android. 214 of 1,840 people had it in its first day."},
		},
		{
			name: "five versions after the first platform's, before the next one's: the days before the note are what counts",
			versions: []releases.Release{
				app("android", "2.4.0", july(3, 9, 0)), app("android", "2.4.1", july(6, 9, 0)), app("android", "2.4.2", july(9, 9, 0)),
				app("android", "2.4.3", july(14, 9, 0)), app("android", "2.4.4", july(18, 9, 0)), app("android", "2.4.5", july(20, 9, 0)),
				app("ios", "2.4.0", july(30, 9, 0)),
			},
			now:  july(30, 13, 0),
			want: []string{"app:2.4.0 | Jul 3 08:45 to Jul 3 09:00 | Version 2.4.0 on Android from Jul 3 and iOS from Jul 30."},
		},
		{
			name:     "seen a minute before yesterday began",
			versions: []releases.Release{site(host, july(8, 23, 59))},
			now:      july(10, 12, 0),
		},
		{
			name:     "seen as yesterday began",
			versions: []releases.Release{site(host, july(9, 0, 0))},
			now:      july(10, 12, 0),
			want:     []string{"website:app.example.com:2026-07-09 | Jul 8 23:45 to Jul 9 00:00 | New version of app.example.com, seen at 00:00."},
		},
		{
			name:     "on one platform before the notes were on, and on another today",
			versions: []releases.Release{app("android", "2.4.0", july(1, 9, 0)), app("ios", "2.4.0", july(10, 9, 0))},
			now:      july(10, 12, 0),
			want:     []string{"app:2.4.0 | Jul 1 08:45 to Jul 1 09:00 | Version 2.4.0 on Android from Jul 1 and iOS from Jul 10."},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			notes, tooOften := releaseNotes(c.versions, ist, c.now)
			var got []string
			for _, n := range notes {
				span := releaseSpan(n.versions)
				got = append(got, n.key+" | "+span.Start.In(ist).Format("Jan 2 15:04")+" to "+span.End.In(ist).Format("Jan 2 15:04")+" | "+releaseText(n.versions, ist))
			}
			if !slices.Equal(got, c.want) || tooOften != c.tooOften {
				t.Errorf("notes:\n%s\nand %d too often, want:\n%s\nand %d", strings.Join(got, "\n"), tooOften, strings.Join(c.want, "\n"), c.tooOften)
			}
		})
	}
}

func TestReleaseDetails(t *testing.T) {
	android, ios := app("android", "2.4.0", july(3, 11, 0)), app("ios", "2.4.0", july(5, 16, 0))
	ios.Visitors, ios.PlatformVisitors = 96, 700
	notes, _ := releaseNotes([]releases.Release{android, site("example.com", july(5, 9, 0)), site("example.com", july(5, 10, 0)), ios}, ist, july(5, 17, 0))
	want := []*annotationsv1.ReleaseDetails{
		annotationsv1.ReleaseDetails_builder{App: annotationsv1.AppRelease_builder{
			Version: proto.String("2.4.0"),
			Platforms: []*annotationsv1.AppReleasePlatform{
				annotationsv1.AppReleasePlatform_builder{
					Platform: proto.String("android"), ReleaseTime: timestamppb.New(july(3, 11, 0)),
					VisitorCount: proto.Int64(214), PlatformVisitorCount: proto.Int64(1840),
				}.Build(),
				annotationsv1.AppReleasePlatform_builder{
					Platform: proto.String("ios"), ReleaseTime: timestamppb.New(july(5, 16, 0)),
					VisitorCount: proto.Int64(96), PlatformVisitorCount: proto.Int64(700),
				}.Build(),
			},
		}.Build()}.Build(),
		annotationsv1.ReleaseDetails_builder{Website: annotationsv1.WebsiteRelease_builder{
			Hostname: proto.String("example.com"), VersionCount: proto.Int64(2),
		}.Build()}.Build(),
	}
	if len(notes) != len(want) {
		t.Fatalf("%d notes, want %d", len(notes), len(want))
	}
	for i, n := range notes {
		if got := releaseDetails(n.versions); !proto.Equal(got, want[i]) {
			t.Errorf("%s: details = %v, want %v", n.key, got, want[i])
		}
	}
}

func TestReleaseText(t *testing.T) {
	for _, c := range []struct {
		name     string
		versions []releases.Release
		want     string
	}{
		{
			"three platforms on one day",
			[]releases.Release{app("windows", "7.1", july(3, 9, 0)), app("macos", "7.1", july(3, 10, 0)), app("linux", "7.1", july(3, 11, 0))},
			"Version 7.1 on Windows, macOS and Linux.",
		},
		{
			"three platforms on two days",
			[]releases.Release{app("ios", "7.1", july(31, 9, 0)), app("android", "7.1", july(31, 10, 0)), app("fuchsia", "7.1", july(32, 11, 0))},
			"Version 7.1 on iOS from Jul 31, Android from Jul 31 and Fuchsia from Aug 1.",
		},
		{
			"two platforms in two years",
			[]releases.Release{app("android", "7.1", time.Date(2026, 12, 30, 9, 0, 0, 0, ist)), app("ios", "7.1", time.Date(2027, 1, 2, 9, 0, 0, 0, ist))},
			"Version 7.1 on Android from Dec 30 and iOS from Jan 2, 2027.",
		},
		{
			"a platform without a name of its own here",
			[]releases.Release{app("visionos", "7.1", july(3, 9, 0))},
			"Version 7.1 on visionos. 214 of 1,840 people had it in its first day.",
		},
		{
			"a hostname of 128 characters",
			[]releases.Release{site(longDomain, july(3, 9, 0))},
			"New version of " + longDomain[:maxNameRunes] + ", seen at 09:00.",
		},
	} {
		if got := releaseText(c.versions, ist); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
