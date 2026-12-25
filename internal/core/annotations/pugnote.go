package annotations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/deps/postgres"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// PugNote is a note pug wrote for a source after bursts, as a pass finds it.
type PugNote struct {
	ID string
	// Span is [Start, End): such a note's end is exclusive, as a person's
	// range's is.
	Span Span
	// Details is *annotationsv1.TrafficSourceDetails,
	// *annotationsv1.TrafficGapDetails, *annotationsv1.MilestoneDetails,
	// *annotationsv1.PageLaunchDetails,
	// *annotationsv1.CookielessShiftDetails, *annotationsv1.ReleaseDetails or
	// *annotationsv1.ContentLaunchDetails, by the note's origin.
	Details proto.Message
	// Version is the note's version as it was read. Every change to the note
	// moves it, a dismissal too, so a write can tell the note changed since.
	Version int64
}

// PugNoteWrite is the note a pass would write for one episode of a source.
type PugNoteWrite struct {
	ProjectID string
	// Origin is ORIGIN_TRAFFIC_SOURCE, ORIGIN_TRAFFIC_GAP, ORIGIN_MILESTONE,
	// ORIGIN_PAGE_LAUNCH, ORIGIN_COOKIELESS_SHIFT, ORIGIN_RELEASE or
	// ORIGIN_CONTENT_LAUNCH.
	Origin annotationsv1.Origin
	// GroupKey is what the source's notes have in common, such as
	// referrer:<domain>.
	GroupKey string
	// EndedAfter makes a note of the key that ended at or after it this
	// episode's, to extend rather than write again. EndedBy, unless zero, leaves
	// out those that ended after it, for a key whose episodes can be live at the
	// same time.
	EndedAfter, EndedBy time.Time
	// Live is the note LivePugNote, LivePugNoteEndedBy, LivePugNotes or
	// LivePugNotesByKey gave the caller for the key by EndedAfter and EndedBy, or
	// nil when it gave none. The write applies only while that is still the key's
	// live note, at the version read.
	Live *PugNote
	// OnlyIn, unless zero, holds Span.Start and is a span in which one note of
	// Origin starts at most, dismissed or not: a new note is written only while
	// none does.
	OnlyIn Span
	// Span is the whole note's, so it must cover Live's: Text and Details
	// replace the note's and describe all of it.
	Span Span
	Text string
	// Details is the origin's details message.
	Details  proto.Message
	Emoji    string
	Category commonannotationsv1.Category
}

// LivePugNote returns the project's note of origin and groupKey with the latest
// end at or after endedAfter, dismissed or not, or nil when there is none.
func (s *Service) LivePugNote(ctx context.Context, projectID string, origin annotationsv1.Origin, groupKey string, endedAfter time.Time) (*PugNote, error) {
	return s.LivePugNoteEndedBy(ctx, projectID, origin, groupKey, endedAfter, time.Time{})
}

// LivePugNoteEndedBy is LivePugNote among the notes that ended at or before
// endedBy, or among all when that is zero.
func (s *Service) LivePugNoteEndedBy(ctx context.Context, projectID string, origin annotationsv1.Origin, groupKey string, endedAfter, endedBy time.Time) (*PugNote, error) {
	return livePugNote(ctx, s.read, projectID, origin, groupKey, endedAfter, endedBy)
}

func livePugNote(ctx context.Context, read *dbread.Queries, projectID string, origin annotationsv1.Origin, groupKey string, endedAfter, endedBy time.Time) (*PugNote, error) {
	row, err := read.GetLivePugAnnotation(ctx, dbread.GetLivePugAnnotationParams{
		ProjectID:  projectID,
		Origin:     origin.String(),
		GroupKey:   groupKey,
		EndedAfter: postgres.NewTimestamptz(endedAfter),
		EndedBy:    postgres.NewOptionalTimestamptz(endedBy),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get live %s annotation: %w", origin, err)
	}
	return pugNote(origin, row.ID, row.StartTime, row.EndTime, row.Details, row.Version)
}

// LivePugNotes returns LivePugNote's note for every project that has one, by
// project id, in one read.
func (s *Service) LivePugNotes(ctx context.Context, origin annotationsv1.Origin, groupKey string, endedAfter time.Time) (map[string]*PugNote, error) {
	rows, err := s.read.ListLivePugAnnotations(ctx, dbread.ListLivePugAnnotationsParams{
		Origin:     origin.String(),
		GroupKey:   groupKey,
		EndedAfter: postgres.NewTimestamptz(endedAfter),
	})
	if err != nil {
		return nil, fmt.Errorf("list live %s annotations: %w", origin, err)
	}
	notes := make(map[string]*PugNote, len(rows))
	for _, r := range rows {
		n, err := pugNote(origin, r.ID, r.StartTime, r.EndTime, r.Details, r.Version)
		if err != nil {
			return nil, err
		}
		notes[r.ProjectID] = n
	}
	return notes, nil
}

// LivePugNotesByKey returns LivePugNote's note for every key of origin that has
// one, for each of projectIDs, by project id and then by key, in one read.
func (s *Service) LivePugNotesByKey(ctx context.Context, origin annotationsv1.Origin, projectIDs []string, endedAfter time.Time) (map[string]map[string]*PugNote, error) {
	rows, err := s.read.ListLivePugAnnotationsByKey(ctx, dbread.ListLivePugAnnotationsByKeyParams{
		ProjectIds: projectIDs,
		Origin:     origin.String(),
		EndedAfter: postgres.NewTimestamptz(endedAfter),
	})
	if err != nil {
		return nil, fmt.Errorf("list live %s annotations by key: %w", origin, err)
	}
	notes := make(map[string]map[string]*PugNote)
	for _, r := range rows {
		n, err := pugNote(origin, r.ID, r.StartTime, r.EndTime, r.Details, r.Version)
		if err != nil {
			return nil, err
		}
		if notes[r.ProjectID] == nil {
			notes[r.ProjectID] = make(map[string]*PugNote)
		}
		notes[r.ProjectID][r.GroupKey] = n
	}
	return notes, nil
}

// KeyedNote is a note pug wrote, as PugNotesByKey finds it.
type KeyedNote struct {
	ID string
	// Span and Details are what PugNote's are.
	Span    Span
	Details proto.Message
	// Dismissed is whether someone deleted the note.
	Dismissed bool
}

// PugNotesByKey returns the project's notes of origin under each of keys, the
// earliest first, dismissed ones too. It is for the server, unlike the
// LivePugNote methods above, so it records its failure.
func (s *Service) PugNotesByKey(ctx context.Context, projectID string, origin annotationsv1.Origin, keys []string) (_ map[string][]KeyedNote, err error) {
	defer func() { recordFailure(ctx, "lookup by key", err) }()
	rows, err := s.read.ListPugAnnotationsByKeys(ctx, dbread.ListPugAnnotationsByKeysParams{
		ProjectID: projectID,
		Origin:    origin.String(),
		GroupKeys: keys,
	})
	if err != nil {
		return nil, fmt.Errorf("list %s annotations by key: %w", origin, err)
	}
	notes := make(map[string][]KeyedNote)
	for _, r := range rows {
		d, err := pugDetails(origin, r.ID, r.Details)
		if err != nil {
			return nil, err
		}
		notes[r.GroupKey] = append(notes[r.GroupKey], KeyedNote{
			ID: r.ID, Span: Span{Start: r.StartTime.Time, End: r.EndTime.Time}, Details: d, Dismissed: r.Dismissed,
		})
	}
	return notes, nil
}

func pugNote(origin annotationsv1.Origin, id string, start, end pgtype.Timestamptz, details []byte, version int64) (*PugNote, error) {
	d, err := pugDetails(origin, id, details)
	if err != nil {
		return nil, err
	}
	return &PugNote{ID: id, Span: Span{Start: start.Time, End: end.Time}, Details: d, Version: version}, nil
}

// pugDetails decodes a note's details as decode does, dropping the fields that
// a newer pass wrote.
func pugDetails(origin annotationsv1.Origin, id string, details []byte) (proto.Message, error) {
	d := detailsMessage(origin)
	if d == nil {
		return nil, fmt.Errorf("annotation %s: origin %s keeps no details", id, origin)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(details, d); err != nil {
		return nil, fmt.Errorf("annotation %s: decode %s details: %w", id, origin, err)
	}
	return d, nil
}

// WritePugNote writes the note for one episode of a source, and returns its id
// and whether it extended a note already there. Under a lock on the project,
// origin and key, it looks again for the key's note live by w.EndedAfter and
// w.EndedBy, which must still be w.Live, the note the caller read, at the
// version read. When another write made, changed or dismissed a note of the key
// since, as a pass that lost its lock's connection can beside the next one, it
// changes nothing and returns ErrChanged: the caller's numbers may not hold for
// the note as it is now, and its next pass reads it again. When the caller read
// none and none is there, it writes a new note, unless another starts in
// w.OnlyIn, which is ErrChanged too. Otherwise it extends the note: w's span,
// text and details replace the note's, and a dismissed note stays dismissed. A
// span that doesn't cover the note's is refused. It returns ErrUnknownProject
// when the project has no row, as when a deleted project's events are still
// being read, or the purge job deleted the project after the caller read the
// note.
func (s *Service) WritePugNote(ctx context.Context, w PugNoteWrite) (id string, extended bool, err error) {
	want := detailsMessage(w.Origin)
	if want == nil {
		return "", false, fmt.Errorf("pug writes no %s note through WritePugNote", w.Origin)
	}
	if w.Details == nil || w.Details.ProtoReflect().Descriptor() != want.ProtoReflect().Descriptor() {
		return "", false, fmt.Errorf("a %s note's details must be %s", w.Origin, want.ProtoReflect().Descriptor().FullName())
	}
	if w.Live != nil && (w.Span.Start.After(w.Live.Span.Start) || w.Span.End.Before(w.Live.Span.End)) {
		return "", false, fmt.Errorf("a %s note's new span must cover the note's", w.Origin)
	}
	details, err := protojson.Marshal(w.Details)
	if err != nil {
		return "", false, fmt.Errorf("encode %s details: %w", w.Origin, err)
	}
	origin := w.Origin.String()
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		write := s.write.WithTx(tx)
		// Held until commit, so a pass that looks after this one wrote sees
		// its note.
		if err := write.LockPugNote(ctx, dbwrite.LockPugNoteParams{ProjectID: w.ProjectID, Origin: origin, GroupKey: w.GroupKey}); err != nil {
			return err
		}
		live, err := livePugNote(ctx, s.read.WithTx(tx), w.ProjectID, w.Origin, w.GroupKey, w.EndedAfter, w.EndedBy)
		if err != nil {
			return err
		}
		if err := unchanged(live, w.Live); err != nil {
			return err
		}
		if live != nil {
			changed, err := write.ExtendPugAnnotation(ctx, dbwrite.ExtendPugAnnotationParams{
				StartTime: postgres.NewTimestamptz(w.Span.Start),
				EndTime:   postgres.NewTimestamptz(w.Span.End),
				Text:      w.Text,
				Details:   details,
				ProjectID: w.ProjectID,
				ID:        live.ID,
				Version:   live.Version,
			})
			if err != nil {
				return err
			}
			if changed == 0 {
				// The write had nothing to change, or the note changed or went
				// after the lookup above: the lock keeps out neither a dismissal
				// nor the purge job.
				again, err := livePugNote(ctx, s.read.WithTx(tx), w.ProjectID, w.Origin, w.GroupKey, w.EndedAfter, w.EndedBy)
				if err != nil {
					return err
				}
				if err := unchanged(again, live); err != nil {
					return err
				}
			}
			id, extended = live.ID, true
			return nil
		}
		if !w.OnlyIn.Start.IsZero() {
			// After the key's in every write, so that no two wait for each other.
			if err := write.LockPugNote(ctx, dbwrite.LockPugNoteParams{ProjectID: w.ProjectID, Origin: origin, GroupKey: onlyInKey}); err != nil {
				return err
			}
			taken, err := s.read.WithTx(tx).HasPugAnnotationStarting(ctx, dbread.HasPugAnnotationStartingParams{
				ProjectID:   w.ProjectID,
				Origin:      origin,
				StartFrom:   postgres.NewTimestamptz(w.OnlyIn.Start),
				StartBefore: postgres.NewTimestamptz(w.OnlyIn.End),
			})
			if err != nil {
				return fmt.Errorf("look for another note in the span: %w", err)
			}
			if taken {
				return ErrChanged
			}
		}
		id, extended = xid.New().String(), false
		return write.CreatePugAnnotation(ctx, dbwrite.CreatePugAnnotationParams{
			ID:        id,
			ProjectID: w.ProjectID,
			StartTime: postgres.NewTimestamptz(w.Span.Start),
			EndTime:   postgres.NewTimestamptz(w.Span.End),
			Text:      w.Text,
			Origin:    origin,
			Details:   details,
			GroupKey:  w.GroupKey,
			Emoji:     w.Emoji,
			Category:  w.Category.String(),
		})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ForeignKeyViolation {
		return "", false, ErrUnknownProject
	}
	if errors.Is(err, ErrChanged) || errors.Is(err, ErrUnknownProject) {
		return "", false, err
	}
	if err != nil {
		return "", false, fmt.Errorf("write %s annotation: %w", origin, err)
	}
	return id, extended, nil
}

// onlyInKey is what every new note with an OnlyIn locks in place of a group key,
// none of which looks like it. It doesn't name the span, since two can overlap
// without being the same, as a day does in two time zones.
const onlyInKey = "only in a span"

// unchanged compares live, the key's note now, with read, the note the caller
// read. It returns nil for the same note at the same version, or none in both,
// and ErrChanged for another note or version. None where there was one is
// ErrUnknownProject: a note pug wrote is dismissed, never deleted, so only its
// project's deletion takes it away.
func unchanged(live, read *PugNote) error {
	switch {
	case live == nil && read == nil:
		return nil
	case live == nil:
		return ErrUnknownProject
	case read == nil || live.ID != read.ID || live.Version != read.Version:
		return ErrChanged
	default:
		return nil
	}
}
