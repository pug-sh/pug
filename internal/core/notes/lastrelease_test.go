package notes

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/releases"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// seenAt is a new version that pug first saw at seen, a quarter of an hour after it last saw the one before it.
func seenAt(v releases.Release, seen time.Time) releases.Release {
	v.After, v.Seen = seen.Add(-15*time.Minute), seen
	return v
}

func webVersion(host string, seen time.Time) releases.Release {
	return seenAt(releases.Release{Kind: releases.Website, Target: host, Version: "0123abcd"}, seen)
}

func phoneVersion(platform, version string, seen time.Time) releases.Release {
	return seenAt(releases.Release{Kind: releases.App, Target: platform, Version: version}, seen)
}

func lastWeb(host string, seen time.Time) *commonreleasesv1.Release {
	return commonreleasesv1.Release_builder{Hostname: proto.String(host), ReleaseTime: timestamppb.New(seen)}.Build()
}

func lastPhone(platform, version string, seen time.Time) *commonreleasesv1.Release {
	return commonreleasesv1.Release_builder{Platform: proto.String(platform), Version: proto.String(version), ReleaseTime: timestamppb.New(seen)}.Build()
}

func TestLastReleaseText(t *testing.T) {
	seen := at(4, 20, 50)
	for _, c := range []struct {
		name string
		last *commonreleasesv1.Release
		loc  *time.Location
		want string
	}{
		{"none", nil, time.UTC, ""},
		{"a website's", lastWeb("app.example.com", seen), time.UTC, " A new version of app.example.com went out on Mar 4 around 20:50."},
		{"in the zone's day", lastWeb("app.example.com", seen), mustLoad(t, "Asia/Kolkata"), " A new version of app.example.com went out on Mar 5 around 02:20."},
		{"an app's", lastPhone("ios", "2.4.0", seen), time.UTC, " Version 2.4.0 on iOS went out on Mar 4 around 20:50."},
		{
			"a long hostname is cut", lastWeb(strings.Repeat("a", maxNameRunes)+".example.com", seen), time.UTC,
			" A new version of " + strings.Repeat("a", maxNameRunes) + " went out on Mar 4 around 20:50.",
		},
		{"on a platform pug has no name for", lastPhone("tizen", "2.4.0", seen), time.UTC, " Version 2.4.0 on tizen went out on Mar 4 around 20:50."},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := lastReleaseText(c.last, c.loc); got != c.want {
				t.Errorf("lastReleaseText = %q, want %q", got, c.want)
			}
		})
	}
}

// gapsWithReleases is f's Service with the switches for traffic gaps and new versions on.
func (f *fixture) gapsWithReleases() *Service {
	return f.service(Config{TrafficGaps: true, Releases: true})
}

// A gap note names the last version from before the fall. When the second day had no visitor, the fall is over with the last one's
// half hour. Otherwise it is taken to be over two hours into the note.
func TestGapNoteNamesTheVersionBeforeIt(t *testing.T) {
	f := newFixture(t)
	start := gapEnd.AddDate(0, 0, -2)
	const day = 24 * time.Hour
	stop := start // the end of the last half hour with a visitor, when neither day has one
	for _, c := range []struct {
		name          string
		first, second int // the visitors on each of the note's days
		versions      []releases.Release
		want          *commonreleasesv1.Release
	}{
		{"none", 0, 0, nil, nil},
		{
			"nobody left, a version before the last visitor and one after", 0, 0,
			[]releases.Release{webVersion("example.com", stop.Add(-70*time.Minute)), webVersion("example.com", stop.Add(time.Hour))},
			lastWeb("example.com", stop.Add(-70*time.Minute)),
		},
		{
			"nobody left, a version pug saw at its next read", 0, 0,
			[]releases.Release{webVersion("example.com", stop.Add(5*time.Second))},
			lastWeb("example.com", stop.Add(5*time.Second)),
		},
		{
			"nobody left, a version a day before", 0, 0,
			[]releases.Release{webVersion("example.com", stop.Add(-day))}, lastWeb("example.com", stop.Add(-day)),
		},
		{"nobody left, a version longer before", 0, 0, []releases.Release{webVersion("example.com", stop.Add(-day-time.Minute))}, nil},
		{
			// blocks spreads a day's visitors over it evenly, so the last of these three came in the half hour from 16 hours into it.
			"nobody on the second day, a version on the first", 3, 0,
			[]releases.Release{webVersion("example.com", start.Add(15*time.Hour)), webVersion("example.com", start.Add(18*time.Hour))},
			lastWeb("example.com", start.Add(15*time.Hour)),
		},
		{
			"some left, a version in the note's first two hours and one after", 3, 3,
			[]releases.Release{phoneVersion("android", "2.4.0", start.Add(2*time.Hour)), webVersion("example.com", start.Add(3*time.Hour))},
			lastPhone("android", "2.4.0", start.Add(2*time.Hour)),
		},
		{"some left, a version longer than a day before", 3, 3, []releases.Release{webVersion("example.com", start.Add(-22*time.Hour-time.Minute))}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, blocks(p, "human", gapEnd, func(k int) int {
				if k == 0 {
					return c.second
				}
				return stopped(c.first)(k)
			})...)
			for _, v := range c.versions {
				f.release(t, p, v)
			}
			gapPass(t, f.gapsWithReleases(), gapNow)
			n := f.oneGap(t, p)
			if got := n.details.GetLastRelease(); !proto.Equal(got, c.want) {
				t.Errorf("last release = %v, want %v", got, c.want)
			}
			if want := gapText(n.details, coreannotations.Span{Start: n.start, End: n.end}, time.UTC); n.text != want {
				t.Errorf("text = %q, want %q", n.text, want)
			}
		})
	}
}

// Extending a note, or a version that goes out later, changes nothing about what went out before the fall.
func TestExtendingAGapNoteKeepsItsVersion(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "")
	f.insert(t, blocks(p, "human", gapEnd, stopped(3))...)
	before := gapEnd.AddDate(0, 0, -2).Add(-time.Hour)
	f.release(t, p, webVersion("example.com", before))
	svc := f.gapsWithReleases()
	gapPass(t, svc, gapNow)
	f.release(t, p, webVersion("example.com", before.Add(2*time.Hour)))
	if res := gapPass(t, svc, gapNow.Add(3*time.Hour)); res.Extended != 1 {
		t.Fatalf("a pass three hours on = %+v, want 1 extended", res)
	}
	n := f.oneGap(t, p)
	if want := lastWeb("example.com", before); !proto.Equal(n.details.GetLastRelease(), want) {
		t.Errorf("last release = %v, want %v", n.details.GetLastRelease(), want)
	}
	if want := " Tracking may have stopped. A new version of example.com went out on Mar 12 around 11:00."; !strings.HasSuffix(n.text, want) {
		t.Errorf("text = %q, want it to end in %q", n.text, want)
	}
}

// With the switch for new versions off, nothing that is shown names one.
func TestNotesAboutAFallNameNoVersionWithTheSwitchOff(t *testing.T) {
	f := newFixture(t)
	gap, shift := f.project(t, ""), f.project(t, "")
	f.insert(t, blocks(gap, "human", gapEnd, stopped(0))...)
	f.release(t, gap, webVersion("example.com", gapEnd.AddDate(0, 0, -2).Add(-2*time.Hour)))
	gapPass(t, f.gapsOn(), gapNow)
	if n := f.oneGap(t, gap); n.details.HasLastRelease() || !strings.HasSuffix(n.text, "Tracking may have stopped.") {
		t.Errorf("a gap's note names %v: %q", n.details.GetLastRelease(), n.text)
	}
	f.insert(t, append(mixedDays(shift, 20, 1, 4, 17), mixedDays(shift, 25, 15, 18, 19)...)...)
	f.release(t, shift, webVersion("example.com", at(18, 9, 0)))
	shiftPass(t, f.shiftsOn(), at(20, 0, 0))
	if n := f.checkShiftDays(t, shift, 18)[0]; n.details.HasLastRelease() || !strings.HasSuffix(n.text, "may have changed.") {
		t.Errorf("a shift's note names %v: %q", n.details.GetLastRelease(), n.text)
	}
}

// The version is an extra: a note about a fall, and the email about it, don't wait for one that can't be read.
func TestNotesAboutAFallDontWaitForTheirVersion(t *testing.T) {
	f := newFixture(t)
	gap, shift := f.project(t, ""), f.project(t, "")
	f.insert(t, blocks(gap, "human", gapEnd, stopped(0))...)
	f.insert(t, append(mixedDays(shift, 20, 1, 4, 17), mixedDays(shift, 25, 15, 18, 19)...)...)
	if _, err := f.pg.Exec(t.Context(), "drop table releases"); err != nil {
		t.Fatal(err)
	}
	svc, logs := f.service(Config{TrafficGaps: true, CookielessShifts: true, Releases: true}), logsUntil(t, "", nil)

	if _, err := svc.trafficGaps(t.Context(), []Project{{ID: gap, Loc: time.UTC}}, gapNow); err != nil {
		t.Errorf("trafficGaps = %v, want no failure", err)
	}
	if _, err := svc.cookielessShifts(t.Context(), []Project{{ID: shift, Loc: time.UTC}}, at(20, 0, 0)); err != nil {
		t.Errorf("cookielessShifts = %v, want no failure", err)
	}
	if got := strings.Count(logs.String(), "releases step failed"); got != 2 {
		t.Errorf("the log has %d failed reads, want one for each note:\n%s", got, logs)
	}
	if n := f.oneGap(t, gap); n.details.HasLastRelease() || !strings.HasSuffix(n.text, "Tracking may have stopped.") {
		t.Errorf("a gap's note names %v: %q", n.details.GetLastRelease(), n.text)
	}
	if n := f.checkShiftDays(t, shift, 18)[0]; n.details.HasLastRelease() || !strings.HasSuffix(n.text, "may have changed.") {
		t.Errorf("a shift's note names %v: %q", n.details.GetLastRelease(), n.text)
	}
}

// A shift is known to the day, so its note names the last version of that day and the one before it: one that went out late on a
// day first shows in the next day's share.
func TestShiftNoteNamesTheVersionBeforeIt(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		name     string
		versions []releases.Release
		want     *commonreleasesv1.Release
	}{
		{"none", nil, nil},
		{"on its day", []releases.Release{webVersion("example.com", at(18, 9, 0)), webVersion("example.com", at(19, 9, 0))}, lastWeb("example.com", at(18, 9, 0))},
		{"on the day before", []releases.Release{phoneVersion("ios", "2.4.0", at(17, 0, 0))}, lastPhone("ios", "2.4.0", at(17, 0, 0))},
		{"two days before", []releases.Release{webVersion("example.com", at(16, 23, 45))}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, "")
			f.insert(t, append(mixedDays(p, 20, 1, 4, 17), mixedDays(p, 25, 15, 18, 19)...)...)
			for _, v := range c.versions {
				f.release(t, p, v)
			}
			shiftPass(t, f.service(Config{CookielessShifts: true, Releases: true}), at(20, 0, 0))
			n := f.checkShiftDays(t, p, 18)[0]
			if got := n.details.GetLastRelease(); !proto.Equal(got, c.want) {
				t.Errorf("last release = %v, want %v", got, c.want)
			}
			if want := "The consent banner or SDK setup may have changed." + lastReleaseText(c.want, time.UTC); !strings.HasSuffix(n.text, want) {
				t.Errorf("text = %q, want it to end in %q", n.text, want)
			}
		})
	}
}

// The day before a shift's has 23 hours when the clocks go forward on it, and 25 when they go back.
func TestShiftNoteLooksBackToTheStartOfTheDayBefore(t *testing.T) {
	const zone = "America/New_York"
	f, ny := newFixture(t), mustLoad(t, zone)
	for _, c := range []struct {
		name   string
		first  time.Time // the start of the shift's first day
		seen   time.Time // when pug first saw a new version
		before bool      // whether the note names it
	}{
		{"late two days before, and 23 hours between", time.Date(2026, 3, 9, 0, 0, 0, 0, ny), time.Date(2026, 3, 7, 23, 30, 0, 0, ny), false},
		{"early on a day of 25 hours", time.Date(2026, 11, 2, 0, 0, 0, 0, ny), time.Date(2026, 11, 1, 0, 30, 0, 0, ny), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := f.project(t, zone)
			var events []testutil.Event
			for d := -shiftDaysBefore; d < 2; d++ {
				n, withoutCookies := 20, 1
				if d >= 0 {
					n, withoutCookies = 25, 15
				}
				events = append(events, mixed(p, n, withoutCookies, c.first.AddDate(0, 0, d).Add(8*time.Hour), 12*time.Hour)...)
			}
			f.insert(t, events...)
			f.release(t, p, webVersion("example.com", c.seen))
			shiftPass(t, f.service(Config{CookielessShifts: true, Releases: true}), c.first.AddDate(0, 0, 2))
			got := f.shiftNotes(t, p)
			if len(got) != 1 || !got[0].start.Equal(c.first) {
				t.Fatalf("notes = %+v, want one of %s", got, c.first)
			}
			var want *commonreleasesv1.Release
			if c.before {
				want = lastWeb("example.com", c.seen)
			}
			if last := got[0].details.GetLastRelease(); !proto.Equal(last, want) {
				t.Errorf("last release = %v, want %v", last, want)
			}
		})
	}
}
