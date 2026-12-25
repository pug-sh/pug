package annotations

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/deps/postgres"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// SourceNotesWithoutUsual returns the traffic source notes that count who took a next step but not how many usually do in
// as much time, as older passes wrote them: by project id, each project's latest first, without the dismissed ones.
func (s *Service) SourceNotesWithoutUsual(ctx context.Context) (map[string][]*PugNote, error) {
	rows, err := s.read.ListSourceAnnotationsWithoutUsual(ctx)
	if err != nil {
		return nil, fmt.Errorf("list traffic source annotations without a usual number: %w", err)
	}
	notes := make(map[string][]*PugNote)
	for _, r := range rows {
		n, err := pugNote(annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, r.ID, r.StartTime, r.EndTime, r.Details, r.Version)
		if err != nil {
			return nil, err
		}
		notes[r.ProjectID] = append(notes[r.ProjectID], n)
	}
	return notes, nil
}

// RewritePugNote writes n's details, and text, over those of the project's note that n was read from. It returns
// ErrChanged when that note isn't at the version read any more: another write changed it, or somebody dismissed it.
func (s *Service) RewritePugNote(ctx context.Context, projectID string, n *PugNote, text string) error {
	details, err := protojson.Marshal(n.Details)
	if err != nil {
		return fmt.Errorf("encode the details of annotation %s: %w", n.ID, err)
	}
	written, err := s.write.ExtendPugAnnotation(ctx, dbwrite.ExtendPugAnnotationParams{
		StartTime: postgres.NewTimestamptz(n.Span.Start),
		EndTime:   postgres.NewTimestamptz(n.Span.End),
		Text:      text,
		Details:   details,
		ProjectID: projectID,
		ID:        n.ID,
		Version:   n.Version,
	})
	if err != nil {
		return fmt.Errorf("rewrite annotation %s: %w", n.ID, err)
	}
	if written == 0 {
		return ErrChanged
	}
	return nil
}
