// Package annotations stores the notes drawn on a project's charts: notes that
// people write, and burst notes that the burst pass writes.
package annotations

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// defaultPageSize is List's page size when the caller asks for none.
const defaultPageSize = 100

var (
	ErrNotFound       = errors.New("annotation not found")
	ErrNotEditable    = errors.New("a burst note can be dismissed but not edited")
	ErrUnknownProject = errors.New("annotation project has no row")
)

type Service struct {
	pg    *pgxpool.Pool
	read  *dbread.Queries
	write *dbwrite.Queries
}

// NewService reads from the primary too, so a note shows in List as soon as it
// is saved.
func NewService(pg *pgxpool.Pool) *Service {
	return &Service{pg: pg, read: dbread.New(pg), write: dbwrite.New(pg)}
}

// List returns the project's notes that overlap [start, end), by start time and
// then id, leaving out soft-deleted burst notes. A pageSize of 0 means 100. The
// token it returns is empty on the last page.
func (s *Service) List(ctx context.Context, projectID string, start, end time.Time, pageSize int32, pageToken string) (_ []*annotationsv1.Annotation, _ string, err error) {
	defer func() { recordFailure(ctx, "list", err) }()
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	afterStart, afterID, err := parsePageToken(pageToken)
	if err != nil {
		return nil, "", err
	}
	rows, err := s.read.ListAnnotations(ctx, dbread.ListAnnotationsParams{
		ProjectID:      projectID,
		StartTime:      postgres.NewTimestamptz(start),
		EndTime:        postgres.NewTimestamptz(end),
		AfterStartTime: postgres.NewTimestamptz(afterStart),
		AfterID:        afterID,
		RowLimit:       pageSize + 1,
	})
	if err != nil {
		return nil, "", fmt.Errorf("list annotations: %w", err)
	}
	next := ""
	if len(rows) > int(pageSize) {
		rows = rows[:pageSize]
		last := rows[len(rows)-1]
		next = fmt.Sprintf("%d_%s", last.StartTime.Time.UnixMicro(), last.ID)
	}
	notes := make([]*annotationsv1.Annotation, 0, len(rows))
	for _, r := range rows {
		n, err := decode(r)
		if err != nil {
			return nil, "", err
		}
		notes = append(notes, n)
	}
	return notes, next, nil
}

// parsePageToken reads a token List returned: the last note's start time in
// unix microseconds, an underscore, and its id. An empty token starts at the
// beginning.
func parsePageToken(token string) (time.Time, string, error) {
	if token == "" {
		return time.Time{}, "", nil
	}
	micros, id, ok := strings.Cut(token, "_")
	if !ok {
		return time.Time{}, "", fmt.Errorf("page token %q has no id", token)
	}
	n, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("page token %q: %w", token, err)
	}
	return time.UnixMicro(n), id, nil
}

// Create adds a person's note at start, written by authorID.
func (s *Service) Create(ctx context.Context, projectID, authorID, text string, start time.Time) (_ *annotationsv1.Annotation, err error) {
	defer func() { recordFailure(ctx, "create", err) }()
	id := xid.New().String()
	if err := s.write.CreateAnnotation(ctx, dbwrite.CreateAnnotationParams{
		ID:        id,
		ProjectID: projectID,
		StartTime: postgres.NewTimestamptz(start),
		Text:      text,
		AuthorID:  authorID,
	}); err != nil {
		return nil, fmt.Errorf("create annotation: %w", err)
	}
	return s.get(ctx, projectID, id)
}

// Update changes a person's note's text and start time; the last write wins.
// It returns ErrNotEditable for a burst note, and ErrNotFound when the project
// has no such note, or the burst note is deleted.
func (s *Service) Update(ctx context.Context, projectID, id, text string, start time.Time) (_ *annotationsv1.Annotation, err error) {
	defer func() { recordFailure(ctx, "update", err) }()
	updated, err := s.write.UpdatePersonAnnotation(ctx, dbwrite.UpdatePersonAnnotationParams{
		Text:      text,
		StartTime: postgres.NewTimestamptz(start),
		ProjectID: projectID,
		ID:        id,
	})
	if err != nil {
		return nil, fmt.Errorf("update annotation: %w", err)
	}
	note, err := s.get(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if updated == 0 {
		if note.GetOrigin() == annotationsv1.Origin_ORIGIN_BURST {
			return nil, ErrNotEditable
		}
		return nil, ErrNotFound
	}
	return note, nil
}

// Delete deletes a person's note, and soft-deletes a burst note, so that later
// passes extend it instead of noting its burst again. It returns ErrNotFound
// when the project has no such note, or the burst note is already deleted.
func (s *Service) Delete(ctx context.Context, projectID, id string) (err error) {
	defer func() { recordFailure(ctx, "delete", err) }()
	deleted, err := s.write.DeletePersonAnnotation(ctx, dbwrite.DeletePersonAnnotationParams{ProjectID: projectID, ID: id})
	if err != nil {
		return fmt.Errorf("delete annotation: %w", err)
	}
	if deleted > 0 {
		return nil
	}
	dismissed, err := s.write.DismissBurstAnnotation(ctx, dbwrite.DismissBurstAnnotationParams{ProjectID: projectID, ID: id})
	if err != nil {
		return fmt.Errorf("dismiss burst annotation: %w", err)
	}
	if dismissed == 0 {
		return ErrNotFound
	}
	return nil
}

// recordFailure logs and records an error a person-facing method returns,
// where it was met, so the handler only translates it. ErrNotFound and
// ErrNotEditable are answers, not failures. The burst pass logs and records
// the errors of the methods it calls itself, with the step and project.
func recordFailure(ctx context.Context, op string, err error) {
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotEditable) {
		return
	}
	slog.ErrorContext(ctx, "annotation "+op+" failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
}

func (s *Service) get(ctx context.Context, projectID, id string) (*annotationsv1.Annotation, error) {
	row, err := s.read.GetAnnotation(ctx, dbread.GetAnnotationParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get annotation: %w", err)
	}
	return decode(dbread.ListAnnotationsRow(row))
}

func decode(r dbread.ListAnnotationsRow) (*annotationsv1.Annotation, error) {
	origin, ok := annotationsv1.Origin_value[r.Origin]
	if !ok {
		return nil, fmt.Errorf("annotation %s has unknown origin %q", r.ID, r.Origin)
	}
	b := annotationsv1.Annotation_builder{
		Id:         proto.String(r.ID),
		StartTime:  timestamppb.New(r.StartTime.Time),
		Text:       proto.String(r.Text),
		Origin:     annotationsv1.Origin(origin).Enum(),
		CreateTime: timestamppb.New(r.CreateTime.Time),
		UpdateTime: timestamppb.New(r.UpdateTime.Time),
	}
	if r.AuthorDisplayName != "" {
		b.AuthorDisplayName = proto.String(r.AuthorDisplayName)
	}
	if r.EndTime.Valid {
		b.EndTime = timestamppb.New(r.EndTime.Time)
	}
	if r.Burst != nil {
		d, err := decodeBurst(r.Burst)
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %w", r.ID, err)
		}
		b.Burst = d
	}
	return b.Build(), nil
}

// decodeBurst drops fields it doesn't know, so a server rolled back past a
// newer burst pass still lists that pass's notes.
func decodeBurst(b []byte) (*annotationsv1.BurstDetails, error) {
	d := &annotationsv1.BurstDetails{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, d); err != nil {
		return nil, fmt.Errorf("decode burst details: %w", err)
	}
	return d, nil
}
