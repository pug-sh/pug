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
// first, each with the note pug wrote about it. It leaves out those whose note someone deleted. loc is the project's zone,
// which says what day a version was seen on.
func (s *Service) releasesNear(ctx context.Context, projectID string, w insights.TimeWindow, loc *time.Location) ([]*findingsv1.Release, error) {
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
	keys := make([]string, len(seen))
	for i, v := range seen {
		keys[i] = v.NoteKey(loc)
	}
	notes, err := s.notes.PugNotesByKey(ctx, projectID, annotationsv1.Origin_ORIGIN_RELEASE, keys)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(seen, func(a, b releases.Release) int {
		return cmp.Compare(a.Seen.Sub(w.From).Abs(), b.Seen.Sub(w.From).Abs())
	})
	var near []*findingsv1.Release
	for _, v := range seen {
		note := noteAbout(v, notes[v.NoteKey(loc)])
		if note.Dismissed {
			continue
		}
		if near = append(near, releaseMessage(v, note.ID)); len(near) == maxReleases {
			break
		}
	}
	return near, nil
}

// noteAbout returns the one of its key's notes that v is in, and the zero KeyedNote for none. A website has one a day. An
// app's version has a second when it reached a platform long after its first, so v's own names its platform and time.
func noteAbout(v releases.Release, notes []annotations.KeyedNote) annotations.KeyedNote {
	for _, n := range notes {
		if v.Kind == releases.Website {
			return n
		}
		details, _ := n.Details.(*annotationsv1.ReleaseDetails)
		for _, p := range details.GetApp().GetPlatforms() {
			if p.GetPlatform() == v.Target && p.GetReleaseTime().AsTime().Equal(v.Seen) {
				return n
			}
		}
	}
	return annotations.KeyedNote{}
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
