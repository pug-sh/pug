package notes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/releases"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The new version rule's values: docs/architecture/notes-pass.md's "New versions".
const (
	// appSpreadDays is how many days after its first platform a version of an app can reach another and still be in the
	// same note.
	appSpreadDays = 28
	// A website or an app that had new versions on more than releaseMaxDays of the releaseDaysBefore days before a note
	// doesn't get it: where they go out that often, one more is no news.
	releaseDaysBefore = 28
	releaseMaxDays    = 4
	// releaseReadDays are the days of versions that each pass reads. A note that a version joined today or yesterday can
	// have begun appSpreadDays earlier. The days before it count too, and an app's version counts on the day of its first
	// platform, which can be appSpreadDays before those. One day more makes up for clocks that change.
	releaseReadDays = 2 + appSpreadDays + releaseDaysBefore + appSpreadDays + 1
)

// releaseEmoji is a package.
var releaseEmoji = string(rune(0x1F4E6))

// prerelease matches a version for testers by a word in it that no other letter touches: 2.4.0-beta.3 and 2.4.0rc1, but not
// 2.4.0-device.
var prerelease = regexp.MustCompile(`(?i)(^|[^a-z])(alpha|beta|rc|preview|dev|canary|nightly)([^a-z]|$)`)

func isPrerelease(version string) bool { return prerelease.MatchString(version) }

// platformNames are the platforms of apps as people write them.
var platformNames = map[string]string{
	"android": "Android", "fuchsia": "Fuchsia", "ios": "iOS", "linux": "Linux", "macos": "macOS", "windows": "Windows",
}

// releaseNote is what one note tells of: the new versions of a website on one of the project's days, or a new version of its
// app on each platform it reached.
type releaseNote struct {
	key string
	// day is the date of the first version, as dateIn gives it.
	day      time.Time
	versions []releases.Release // the earliest first
}

// releaseNotes is the rule. It sorts a project's versions, given the earliest first, into notes, and returns those that a
// version joined today or yesterday in loc. tooOften is how many more there would be if new versions of their website or app
// went out less often.
func releaseNotes(versions []releases.Release, loc *time.Location, now time.Time) (fresh []releaseNote, tooOften int) {
	var notes []*releaseNote
	last := make(map[string]*releaseNote) // by key
	for _, v := range versions {
		if v.Kind == releases.App && isPrerelease(v.Version) {
			continue
		}
		key, day := v.NoteKey(loc), dateIn(loc, v.Seen)
		if n := last[key]; n != nil && day.Sub(n.day) <= appSpreadDays*24*time.Hour {
			n.versions = append(n.versions, v)
			continue
		}
		n := &releaseNote{key: key, day: day, versions: []releases.Release{v}}
		notes, last[key] = append(notes, n), n
	}
	yesterday := dateIn(loc, now).AddDate(0, 0, -1)
	for _, n := range notes {
		switch {
		case dateIn(loc, n.versions[len(n.versions)-1].Seen).Before(yesterday):
		case n.tooOften(notes):
			tooOften++
		default:
			fresh = append(fresh, *n)
		}
	}
	return fresh, tooOften
}

// tooOften reports whether n's website or app has notes on too many of the days before n's, among all.
func (n *releaseNote) tooOften(all []*releaseNote) bool {
	days := make(map[time.Time]bool)
	for _, o := range all {
		v, before := o.versions[0], n.day.Sub(o.day)
		if v.Kind == n.versions[0].Kind && (v.Kind == releases.App || v.Target == n.versions[0].Target) &&
			before > 0 && before <= releaseDaysBefore*24*time.Hour {
			days[o.day] = true
		}
	}
	return len(days) > releaseMaxDays
}

// dateIn returns the date in loc at t, as a UTC midnight. A version is seen at an instant, so unlike localDate it needs no
// days of whole rollup buckets.
func dateIn(loc *time.Location, t time.Time) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// newVersions runs the source of new versions: it notes those that the releases pass saw today or yesterday, and brings the
// notes of these days up to date. A note that fails doesn't stop the others. The pass's deadline stops them all.
func (s *Service) newVersions(ctx context.Context, projects []Project, now time.Time) (Result, error) {
	var res Result
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}
	versions, err := s.releases.List(ctx, ids, now.AddDate(0, 0, -releaseReadDays), now)
	if err != nil {
		return res, fmt.Errorf("notes: %w", err) // List has logged and recorded it
	}
	var errs []error
	for _, p := range projects {
		notes, tooOften := releaseNotes(versions[p.ID], p.Loc, now)
		res.Candidates += len(notes) + tooOften
		res.Skipped += tooOften
		for _, n := range notes {
			if ctx.Err() != nil {
				return res, errors.Join(cutShort(ctx, "the new versions", errs)...)
			}
			if err := s.writeRelease(ctx, p, n, &res); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return res, errors.Join(cutShort(ctx, "the new versions", errs)...)
}

// writeRelease writes n, or brings the note already there up to date. A note never shrinks: once the project's zone changes,
// a day can have fewer versions than its note, which then stays as it was.
func (s *Service) writeRelease(ctx context.Context, p Project, n releaseNote, res *Result) error {
	seen, span, details := n.versions[0].Seen, releaseSpan(n.versions), releaseDetails(n.versions)
	// An app's version can have two live notes, and each ends when its first platform got the version. A website's day has one,
	// which can start after n does once the zone changed.
	var endedBy time.Time
	if n.versions[0].Kind == releases.App {
		endedBy = seen
	}
	live, err := s.notes.LivePugNoteEndedBy(ctx, p.ID, annotationsv1.Origin_ORIGIN_RELEASE, n.key, seen, endedBy)
	if err != nil {
		return failed(ctx, "look up a new version's note", err, slog.String("project_id", p.ID),
			slog.String("group_key_digest", keyDigest(n.key)))
	}
	if live != nil {
		shrinks := span.Start.After(live.Span.Start) || span.End.Before(live.Span.End)
		if shrinks || sameSpan(span, live.Span) && proto.Equal(details, live.Details) {
			return nil
		}
	}
	return s.note(ctx, s.cfg.Releases, coreannotations.PugNoteWrite{
		ProjectID:  p.ID,
		Origin:     annotationsv1.Origin_ORIGIN_RELEASE,
		GroupKey:   n.key,
		EndedAfter: seen,
		EndedBy:    endedBy,
		Live:       live,
		Span:       span,
		Text:       releaseText(n.versions, p.Loc),
		Details:    details,
		Emoji:      releaseEmoji,
		Category:   commonannotationsv1.Category_CATEGORY_RELEASE,
	}, res)
}

// releaseSpan returns the span of the note about versions: from when pug last saw the version before the first, to when it saw
// the last of a website's or the first of an app's. It starts at least a minute before the first, since a note can't span less.
func releaseSpan(versions []releases.Release) coreannotations.Span {
	first := versions[0]
	span := coreannotations.Span{Start: first.After, End: first.Seen}
	if latest := first.Seen.Add(-minSpan); span.Start.After(latest) {
		span.Start = latest
	}
	if first.Kind == releases.Website {
		span.End = versions[len(versions)-1].Seen
	}
	return span
}

// releaseDetails returns the details of the note about versions.
func releaseDetails(versions []releases.Release) *annotationsv1.ReleaseDetails {
	first := versions[0]
	if first.Kind == releases.Website {
		return annotationsv1.ReleaseDetails_builder{Website: annotationsv1.WebsiteRelease_builder{
			Hostname:     proto.String(first.Target),
			VersionCount: proto.Int64(int64(len(versions))),
		}.Build()}.Build()
	}
	platforms := make([]*annotationsv1.AppReleasePlatform, len(versions))
	for i, v := range versions {
		platforms[i] = annotationsv1.AppReleasePlatform_builder{
			Platform:             proto.String(v.Target),
			ReleaseTime:          timestamppb.New(v.Seen),
			VisitorCount:         proto.Int64(v.Visitors),
			PlatformVisitorCount: proto.Int64(v.PlatformVisitors),
		}.Build()
	}
	return annotationsv1.ReleaseDetails_builder{App: annotationsv1.AppRelease_builder{
		Version:   proto.String(first.Version),
		Platforms: platforms,
	}.Build()}.Build()
}

// releaseText words the note about versions, its times and dates in loc. An app's names the day it reached each platform once
// those differ, and while there is one platform, how many of its people had the version.
func releaseText(versions []releases.Release, loc *time.Location) string {
	const clock = "15:04"
	first, last := versions[0], versions[len(versions)-1]
	if first.Kind == releases.Website {
		host, at := cut(first.Target, maxDomainRunes), first.Seen.In(loc).Format(clock)
		if len(versions) == 1 {
			return fmt.Sprintf("New version of %s, seen at %s.", host, at)
		}
		return fmt.Sprintf("%d new versions of %s, %s to %s.", len(versions), host, at, last.Seen.In(loc).Format(clock))
	}
	if len(versions) == 1 {
		return fmt.Sprintf("Version %s on %s. %s of %s people had it in its first day.", first.Version, platformName(first),
			thousands(first.Visitors), thousands(first.PlatformVisitors))
	}
	day := dateIn(loc, first.Seen)
	oneDay := dateIn(loc, last.Seen).Equal(day)
	platforms := make([]string, len(versions))
	for i, v := range versions {
		platforms[i] = platformName(v)
		if !oneDay {
			platforms[i] += " from " + shortDate(dateIn(loc, v.Seen), day)
		}
	}
	return fmt.Sprintf("Version %s on %s and %s.", first.Version, strings.Join(platforms[:len(platforms)-1], ", "), platforms[len(platforms)-1])
}

func platformName(v releases.Release) string { return cmp.Or(platformNames[v.Target], v.Target) }
