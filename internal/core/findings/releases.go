package findings

import (
	"cmp"
	"context"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/releases"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

// maxReleases is how many new versions an answer lists.
const maxReleases = 20

// releaseReader reads projects' new versions. It is *releases.Service, but in tests.
type releaseReader interface {
	List(ctx context.Context, projectIDs []string, from, to time.Time) (map[string][]releases.Release, error)
}

// releasesNear returns the new versions that pug first saw from nearbyBefore before w to its end, the nearest to w's start
// first, each with the note pug wrote about it. It leaves out those whose note someone deleted.
func (s *Service) releasesNear(ctx context.Context, projectID string, w insights.TimeWindow) ([]*findingsv1.Release, error) {
	if s.releases == nil {
		return nil, nil
	}
	byProject, err := s.releases.List(ctx, []string{projectID}, w.From.Add(-nearbyBefore), w.To)
	if err != nil {
		return nil, err
	}
	seen := byProject[projectID]
	if len(seen) == 0 {
		return nil, nil
	}
	var keys []string
	for _, v := range seen {
		keys = append(keys, v.NoteKeys()...)
	}
	slices.Sort(keys)
	notes, err := s.notes.PugNotesByKey(ctx, projectID, annotationsv1.Origin_ORIGIN_RELEASE, slices.Compact(keys))
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(seen, func(a, b releases.Release) int {
		return cmp.Compare(a.Seen.Sub(w.From).Abs(), b.Seen.Sub(w.From).Abs())
	})
	var near []*findingsv1.Release
	for _, v := range seen {
		note := noteAbout(v, notes)
		if note.Dismissed {
			continue
		}
		if near = append(near, releaseMessage(v, note.ID)); len(near) == maxReleases {
			break
		}
	}
	return near, nil
}

// noteAbout returns the one of notes, which are by key, that v is in, and the zero KeyedNote for none. v can be in two once
// the project's zone changed, and then one that is still on the charts counts.
func noteAbout(v releases.Release, notes map[string][]annotations.KeyedNote) annotations.KeyedNote {
	var about annotations.KeyedNote
	for _, key := range v.NoteKeys() {
		for _, n := range notes[key] {
			if isIn(v, n) && (about.ID == "" || about.Dismissed) {
				about = n
			}
		}
	}
	return about
}

// isIn reports whether v is in n, a note under one of its keys. A website's note spans its versions. An app's version has a
// second note when it reached a platform long after its first, so its notes name each platform and time.
func isIn(v releases.Release, n annotations.KeyedNote) bool {
	if v.Kind == releases.Website {
		return n.Span.Start.Before(v.Seen) && !n.Span.End.Before(v.Seen)
	}
	details, _ := n.Details.(*annotationsv1.ReleaseDetails)
	return slices.ContainsFunc(details.GetApp().GetPlatforms(), func(p *annotationsv1.AppReleasePlatform) bool {
		return p.GetPlatform() == v.Target && p.GetReleaseTime().AsTime().Equal(v.Seen)
	})
}

func releaseMessage(v releases.Release, noteID string) *findingsv1.Release {
	b := findingsv1.Release_builder{EarliestTime: timestamppb.New(v.After), LatestTime: timestamppb.New(v.Seen)}
	if v.Kind == releases.Website {
		b.Hostname = proto.String(v.Target)
	} else {
		b.Platform, b.Version = proto.String(v.Target), proto.String(v.Version)
	}
	if noteID != "" {
		b.AnnotationId = proto.String(noteID)
	}
	return b.Build()
}
