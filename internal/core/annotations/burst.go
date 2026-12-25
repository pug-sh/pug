package annotations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/deps/postgres"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// Span is the time a note pug wrote covers. A burst note's ends are both moments
// a new visitor arrived, so both are inclusive. Any other note's end is exclusive.
type Span struct{ Start, End time.Time }

// Every burst note is about traffic, and its robot face tells it from a
// person's note.
const (
	burstCategory = commonannotationsv1.Category_CATEGORY_TRAFFIC
	burstEmoji    = string(rune(0x1F916))
)

// BurstNote is a burst note as the burst pass reads it.
type BurstNote struct {
	ID   string
	Span Span
	// NewSince is the start of the window that found the burst: a visitor
	// first seen before it is not one of the burst's new visitors.
	NewSince time.Time
	Details  *annotationsv1.BurstDetails
}

// Live is how recent a burst note must be for a pass to extend it, rather
// than write a new one: it ended no earlier than EndedAfter, and its window
// began no earlier than NewSinceAfter.
type Live struct{ EndedAfter, NewSinceAfter time.Time }

// LiveBurstNote returns the project's latest burst note for setupKey that ended
// no earlier than endedAfter and whose window began no earlier than
// newSinceAfter, or nil when there is none. It reads the window's start, not
// the note's: a late view can move a note's start back to its window's start,
// which never moves. A deleted note counts: extending it is what keeps a
// dismissed burst from being noted again.
func (s *Service) LiveBurstNote(ctx context.Context, projectID, setupKey string, endedAfter, newSinceAfter time.Time) (*BurstNote, error) {
	return liveBurstNote(ctx, s.read, projectID, setupKey, endedAfter, newSinceAfter)
}

func liveBurstNote(ctx context.Context, read *dbread.Queries, projectID, setupKey string, endedAfter, newSinceAfter time.Time) (*BurstNote, error) {
	row, err := read.GetLiveBurstAnnotation(ctx, dbread.GetLiveBurstAnnotationParams{
		ProjectID:     projectID,
		SetupKey:      setupKey,
		EndedAfter:    postgres.NewTimestamptz(endedAfter),
		NewSinceAfter: postgres.NewTimestamptz(newSinceAfter),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get live burst annotation: %w", err)
	}
	d, err := decodeBurst(row.Burst)
	if err != nil {
		return nil, fmt.Errorf("annotation %s: %w", row.ID, err)
	}
	return &BurstNote{
		ID:       row.ID,
		Span:     Span{Start: row.StartTime.Time, End: row.EndTime.Time},
		NewSince: row.NewSinceTime.Time,
		Details:  d,
	}, nil
}

// BurstNoteSpans returns the spans of the project's undeleted burst notes for
// setupKeys that overlap [from, to), by setup key.
func (s *Service) BurstNoteSpans(ctx context.Context, projectID string, setupKeys []string, from, to time.Time) (map[string][]Span, error) {
	rows, err := s.read.ListBurstAnnotationSpans(ctx, dbread.ListBurstAnnotationSpansParams{
		ProjectID: projectID,
		SetupKeys: setupKeys,
		StartTime: postgres.NewTimestamptz(from),
		EndTime:   postgres.NewTimestamptz(to),
	})
	if err != nil {
		return nil, fmt.Errorf("list burst annotation spans: %w", err)
	}
	spans := make(map[string][]Span)
	for _, r := range rows {
		spans[r.SetupKey] = append(spans[r.SetupKey], Span{Start: r.StartTime.Time, End: r.EndTime.Time})
	}
	return spans, nil
}

// BurstVisitors are the new visitors a burst note counts, over its span.
type BurstVisitors struct {
	Span  Span
	Count int64
	// Referred is how many of them came with a referrer.
	Referred int64
}

// BurstVisitors returns the new visitors of every project's undeleted burst
// notes that ended at or after endedAfter, by project id, in one read.
func (s *Service) BurstVisitors(ctx context.Context, endedAfter time.Time) (map[string][]BurstVisitors, error) {
	return s.burstVisitors(ctx, dbread.ListBurstAnnotationsParams{EndedAfter: postgres.NewTimestamptz(endedAfter)})
}

// ProjectBurstVisitors is BurstVisitors for one project. A note of another
// project that can't be read doesn't fail it.
func (s *Service) ProjectBurstVisitors(ctx context.Context, projectID string, endedAfter time.Time) ([]BurstVisitors, error) {
	visitors, err := s.burstVisitors(ctx, dbread.ListBurstAnnotationsParams{
		EndedAfter: postgres.NewTimestamptz(endedAfter),
		ProjectID:  postgres.NewText(projectID),
	})
	return visitors[projectID], err
}

func (s *Service) burstVisitors(ctx context.Context, which dbread.ListBurstAnnotationsParams) (map[string][]BurstVisitors, error) {
	rows, err := s.read.ListBurstAnnotations(ctx, which)
	if err != nil {
		return nil, fmt.Errorf("list burst annotations: %w", err)
	}
	visitors := make(map[string][]BurstVisitors)
	for _, r := range rows {
		d, err := decodeBurst(r.Burst)
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %w", r.ID, err)
		}
		visitors[r.ProjectID] = append(visitors[r.ProjectID], BurstVisitors{
			Span:     Span{Start: r.StartTime.Time, End: r.EndTime.Time},
			Count:    d.GetNewVisitorCount(),
			Referred: d.GetReferredVisitorCount(),
		})
	}
	return visitors, nil
}

// CreateBurstNote writes a burst note for the setup whose key is setupKey, and
// returns its id. newSince is the start of the window that found the burst,
// no later than span.Start. Under a lock on the project and setup key, it
// first looks again for a note live by live, and when one is there, as when
// another pass wrote it since the caller looked, it writes nothing and returns
// that note instead. It returns ErrUnknownProject when projectID has no project row, as when a
// deleted project's events are still being read.
func (s *Service) CreateBurstNote(ctx context.Context, projectID, setupKey, text string, span Span, newSince time.Time, live Live, d *annotationsv1.BurstDetails) (string, *BurstNote, error) {
	burst, err := protojson.Marshal(d)
	if err != nil {
		return "", nil, fmt.Errorf("encode burst details: %w", err)
	}
	id := xid.New().String()
	var found *BurstNote
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		// Held until commit, so a pass that looks after this one wrote sees
		// its note.
		if err := s.write.WithTx(tx).LockBurstSetup(ctx, dbwrite.LockBurstSetupParams{ProjectID: projectID, SetupKey: setupKey}); err != nil {
			return err
		}
		var err error
		found, err = liveBurstNote(ctx, s.read.WithTx(tx), projectID, setupKey, live.EndedAfter, live.NewSinceAfter)
		if err != nil || found != nil {
			return err
		}
		return s.write.WithTx(tx).CreateBurstAnnotation(ctx, dbwrite.CreateBurstAnnotationParams{
			ID:           id,
			ProjectID:    projectID,
			StartTime:    postgres.NewTimestamptz(span.Start),
			EndTime:      postgres.NewTimestamptz(span.End),
			NewSinceTime: postgres.NewTimestamptz(newSince),
			Text:         text,
			Burst:        burst,
			SetupKey:     setupKey,
			Emoji:        burstEmoji,
			Category:     burstCategory.String(),
		})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ForeignKeyViolation {
		return "", nil, ErrUnknownProject
	}
	if err != nil {
		return "", nil, fmt.Errorf("create burst annotation: %w", err)
	}
	if found != nil {
		return "", found, nil
	}
	return id, nil, nil
}

// ExtendBurstNote moves a burst note to span, and rewrites its text and
// details. A deleted note stays deleted.
func (s *Service) ExtendBurstNote(ctx context.Context, projectID, id, text string, span Span, d *annotationsv1.BurstDetails) error {
	burst, err := protojson.Marshal(d)
	if err != nil {
		return fmt.Errorf("encode burst details: %w", err)
	}
	extended, err := s.write.ExtendBurstAnnotation(ctx, dbwrite.ExtendBurstAnnotationParams{
		StartTime: postgres.NewTimestamptz(span.Start),
		EndTime:   postgres.NewTimestamptz(span.End),
		Text:      text,
		Burst:     burst,
		ProjectID: projectID,
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("extend burst annotation: %w", err)
	}
	if extended == 0 {
		return ErrNotFound
	}
	return nil
}
