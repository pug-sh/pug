// Package annotations stores the notes drawn on a project's charts: notes that
// people write, and notes that pug's passes write about a project's traffic.
package annotations

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// defaultPageSize is List's page size when the caller asks for none.
const defaultPageSize = 100

var (
	ErrNotFound         = errors.New("annotation not found")
	ErrNotEditable      = errors.New("a note pug wrote can be dismissed but not edited")
	ErrUnknownProject   = errors.New("annotation project has no row")
	ErrUnsupportedEmoji = errors.New("emoji is not one Twemoji draws")
	// ErrInvalidRange is a note whose end isn't 1 minute to 400 days after its
	// start, or an ongoing note with an end. A write meets it when the fields it
	// replaces clash with the ones it keeps.
	ErrInvalidRange = errors.New("annotation range is invalid")
	// ErrChanged is a write with an etag the note no longer has: it changed
	// since the caller read it. WritePugNote returns it too, when the key's
	// live note is no longer the one the pass read, at the version read.
	ErrChanged = errors.New("annotation changed since it was read")
	// ErrInvalidChartQuery is a chart query Postgres can't store: one holding a
	// NUL, which event data can carry into a filter value.
	ErrInvalidChartQuery = errors.New("annotation chart query holds a NUL")

	// errUnknownOrigin is a note whose origin this server doesn't know: one a
	// newer server wrote, read after a rollback. List leaves it out and get
	// treats it as missing, so the rest of the project's notes still show.
	errUnknownOrigin = errors.New("annotation has an unknown origin")
)

// etagOf is the etag of a note at version, the count of writes to it.
func etagOf(version int64) string { return strconv.FormatInt(version, 10) }

// etagVersion is the version an etag was given at, or -1, which no note is at,
// for one never given, such as "007" or a number past int64.
func etagVersion(etag string) int64 {
	v, err := strconv.ParseInt(etag, 10, 64)
	if err != nil || etagOf(v) != etag {
		return -1
	}
	return v
}

// PersonNote is what a person sets on a note.
type PersonNote struct {
	Text     string
	Start    time.Time
	End      time.Time // zero on a point and on an ongoing note
	Ongoing  bool
	Emoji    string // "" for the category's default
	Category commonannotationsv1.Category
	URI      string // "" or https
	// ChartQuery is the query of the chart the note was written on, nil for
	// none.
	ChartQuery *insightsv1.InsightQuerySpec
	// ClientHost is the host of the MCP client making the call, "" for the
	// dashboard. Create keeps it on the note. Update leaves the note's own and
	// reads this one only for whether a client chose URI.
	ClientHost string
}

// uriSetByClient reports whether an MCP client is setting the note's link.
func (n PersonNote) uriSetByClient() bool { return n.ClientHost != "" && n.URI != "" }

// Fields names the fields an Update replaces. A field left out keeps its
// stored value.
type Fields struct {
	Text, Start, End, Ongoing, Emoji, Category, URI, ChartQuery bool
}

// chartQuery is a note's chart query as stored: protojson, or NULL for none.
func chartQuery(n PersonNote) ([]byte, error) {
	if n.ChartQuery == nil {
		return nil, nil
	}
	b, err := protojson.Marshal(n.ChartQuery)
	if err != nil {
		return nil, fmt.Errorf("encode chart query: %w", err)
	}
	return b, nil
}

// reversedRange is the message tstzrange refuses a lower bound above its
// upper one with. Its data exception names no column, so the message is what
// tells it from any other.
const reversedRange = "range lower bound must be less than or equal to range upper bound"

// rangeViolation reports whether err is one of the checks on a note's range
// refusing a write. An end before the start fails before any check does: the
// generated span column's tstzrange refuses it with a data exception.
func rangeViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case pgerrcode.DataException:
		return pgErr.Message == reversedRange
	case pgerrcode.CheckViolation:
		return pgErr.ConstraintName == "annotations_span_length" || pgErr.ConstraintName == "annotations_ongoing_has_no_end"
	}
	return false
}

// nulInJSON reports whether err is jsonb refusing a NUL, which it can't store.
// Text refuses NUL in validation, so on a note's writes only the chart query
// can hold one.
func nulInJSON(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UntranslatableCharacter
}

// endTime is a note's end as stored: NULL on a point and on an ongoing note.
func endTime(n PersonNote) pgtype.Timestamptz {
	if n.End.IsZero() {
		return pgtype.Timestamptz{}
	}
	return postgres.NewTimestamptz(n.End)
}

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
// then id, leaving out soft-deleted notes pug wrote and notes of an origin this
// server doesn't know. A pageSize of 0 means 100. A page may hold fewer notes
// than that and still not be the last: the token it returns is empty only on
// the last page.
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
		if errors.Is(err, errUnknownOrigin) {
			// next comes from the rows read, so paging still moves past it.
			slog.WarnContext(ctx, "annotation of an unknown origin left out",
				slog.String("annotation_id", r.ID), slog.String("origin", r.Origin))
			continue
		}
		if err != nil {
			return nil, "", err
		}
		notes = append(notes, n)
	}
	return notes, next, nil
}

// Lister is *Service, but in its callers' tests.
type Lister interface {
	List(ctx context.Context, projectID string, start, end time.Time, pageSize int32, pageToken string) ([]*annotationsv1.Annotation, string, error)
}

// ListAll returns the notes of every page l lists of the project's in
// [start, end).
func ListAll(ctx context.Context, l Lister, projectID string, start, end time.Time) ([]*annotationsv1.Annotation, error) {
	var all []*annotationsv1.Annotation
	token := ""
	for {
		notes, next, err := l.List(ctx, projectID, start, end, 500, token)
		if err != nil {
			return nil, fmt.Errorf("list notes: %w", err)
		}
		all = append(all, notes...)
		if next == "" {
			return all, nil
		}
		token = next
	}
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

// Get returns one of the project's notes. It returns ErrNotFound for one that
// isn't there, was dismissed, or has an origin this server doesn't know.
func (s *Service) Get(ctx context.Context, projectID, id string) (_ *annotationsv1.Annotation, err error) {
	defer func() { recordFailure(ctx, "get", err) }()
	return s.get(ctx, projectID, id)
}

// Create adds a person's note, written by authorID. It returns
// ErrUnsupportedEmoji for an emoji Twemoji doesn't draw.
func (s *Service) Create(ctx context.Context, projectID, authorID string, n PersonNote) (_ *annotationsv1.Annotation, err error) {
	defer func() { recordFailure(ctx, "create", err) }()
	if n.Emoji != "" && !drawable(n.Emoji) {
		return nil, ErrUnsupportedEmoji
	}
	query, err := chartQuery(n)
	if err != nil {
		return nil, err
	}
	id := xid.New().String()
	if err := s.write.CreateAnnotation(ctx, dbwrite.CreateAnnotationParams{
		ID:             id,
		ProjectID:      projectID,
		StartTime:      postgres.NewTimestamptz(n.Start),
		EndTime:        endTime(n),
		Ongoing:        n.Ongoing,
		Text:           n.Text,
		AuthorID:       authorID,
		Emoji:          n.Emoji,
		Category:       n.Category.String(),
		Uri:            n.URI,
		ChartQuery:     query,
		ClientHost:     n.ClientHost,
		UriSetByClient: n.uriSetByClient(),
	}); err != nil {
		if rangeViolation(err) {
			return nil, ErrInvalidRange
		}
		if nulInJSON(err) {
			return nil, ErrInvalidChartQuery
		}
		return nil, fmt.Errorf("create annotation: %w", err)
	}
	return s.get(ctx, projectID, id)
}

// Update replaces the fields of a person's note that replace names, from n,
// and keeps the rest. With an etag it writes only if the note is still at that
// etag, and returns ErrChanged otherwise; with none the last write wins. With
// no field named it writes nothing and returns the note, as AIP-134 has an
// empty update mask do, still holding to the etag. It returns
// ErrUnsupportedEmoji for an emoji Twemoji doesn't draw, ErrInvalidRange
// when the fields it replaces and the ones it keeps make an invalid range,
// ErrNotEditable for a note pug wrote, and ErrNotFound when the project has no
// such note, pug's note is dismissed, or the note's origin is one this server
// doesn't know.
func (s *Service) Update(ctx context.Context, projectID, id, etag string, n PersonNote, replace Fields) (_ *annotationsv1.Annotation, err error) {
	defer func() { recordFailure(ctx, "update", err) }()
	if replace.Emoji && n.Emoji != "" && !drawable(n.Emoji) {
		return nil, ErrUnsupportedEmoji
	}
	var updated int64
	if replace != (Fields{}) {
		// Only a chart query the edit names is bound: Postgres converts every
		// parameter, so one it keeps could still refuse the write.
		var query []byte
		if replace.ChartQuery {
			if query, err = chartQuery(n); err != nil {
				return nil, err
			}
		}
		updated, err = s.write.UpdatePersonAnnotation(ctx, dbwrite.UpdatePersonAnnotationParams{
			SetText:        replace.Text,
			Text:           n.Text,
			SetStartTime:   replace.Start,
			StartTime:      postgres.NewTimestamptz(n.Start),
			SetEndTime:     replace.End,
			EndTime:        endTime(n),
			SetOngoing:     replace.Ongoing,
			Ongoing:        n.Ongoing,
			SetEmoji:       replace.Emoji,
			Emoji:          n.Emoji,
			SetCategory:    replace.Category,
			Category:       n.Category.String(),
			SetUri:         replace.URI,
			Uri:            n.URI,
			UriSetByClient: n.uriSetByClient(),
			SetChartQuery:  replace.ChartQuery,
			ChartQuery:     query,
			CheckEtag:      etag != "",
			Version:        etagVersion(etag),
			ProjectID:      projectID,
			ID:             id,
		})
		if rangeViolation(err) {
			return nil, ErrInvalidRange
		}
		if nulInJSON(err) {
			return nil, ErrInvalidChartQuery
		}
		if err != nil {
			return nil, fmt.Errorf("update annotation: %w", err)
		}
	}
	note, err := s.get(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	switch {
	case note.GetOrigin() != annotationsv1.Origin_ORIGIN_PERSON:
		return nil, ErrNotEditable
	case replace != (Fields{}) && updated == 0:
		// A person's note is there, so only its etag kept the write out.
		return nil, ErrChanged
	case replace == (Fields{}) && etag != "" && note.GetEtag() != etag:
		return nil, ErrChanged
	}
	return note, nil
}

// Delete deletes a person's note, and soft-deletes a note pug wrote, so that
// later passes extend it instead of writing it again. With an etag it does so
// only if the note is still at that etag, and returns ErrChanged otherwise. It
// returns ErrNotFound when the project has no such note, pug's note is already
// deleted, or the note's origin is one this server doesn't know, as List
// leaves such a note out.
func (s *Service) Delete(ctx context.Context, projectID, id, etag string) (err error) {
	defer func() { recordFailure(ctx, "delete", err) }()
	check, version := etag != "", etagVersion(etag)
	deleted, err := s.write.DeletePersonAnnotation(ctx, dbwrite.DeletePersonAnnotationParams{
		ProjectID: projectID, ID: id, CheckEtag: check, Version: version,
	})
	if err != nil {
		return fmt.Errorf("delete annotation: %w", err)
	}
	if deleted > 0 {
		return nil
	}
	dismissed, err := s.write.DismissPugAnnotation(ctx, dbwrite.DismissPugAnnotationParams{
		ProjectID: projectID, ID: id, Origins: knownPugOrigins(), CheckEtag: check, Version: version,
	})
	if err != nil {
		return fmt.Errorf("dismiss annotation: %w", err)
	}
	if dismissed > 0 {
		return nil
	}
	if !check {
		return ErrNotFound
	}
	// Neither wrote: the note is gone, or only its etag kept the write out.
	if _, err := s.get(ctx, projectID, id); err != nil {
		return err
	}
	return ErrChanged
}

// recordFailure logs and records an error a person-facing method returns,
// where it was met, so the handler only translates it. ErrNotFound,
// ErrNotEditable, ErrUnsupportedEmoji, ErrInvalidRange and ErrChanged are
// answers, not failures. The methods a pass calls to write pug's notes, the
// burst notes', WritePugNote and those whose names start with LivePugNote,
// return their errors unrecorded: the pass logs and records each failure
// itself, with the step and project, so recording here too would record it
// twice. It skips WritePugNote's ErrChanged, which is an answer there too.
func recordFailure(ctx context.Context, op string, err error) {
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotEditable) || errors.Is(err, ErrUnsupportedEmoji) ||
		errors.Is(err, ErrInvalidRange) || errors.Is(err, ErrChanged) || errors.Is(err, ErrInvalidChartQuery) {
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
	note, err := decode(dbread.ListAnnotationsRow(row))
	if errors.Is(err, errUnknownOrigin) {
		return nil, ErrNotFound
	}
	return note, err
}

func decode(r dbread.ListAnnotationsRow) (*annotationsv1.Annotation, error) {
	origin, ok := annotationsv1.Origin_value[r.Origin]
	if !ok {
		return nil, fmt.Errorf("annotation %s has origin %q: %w", r.ID, r.Origin, errUnknownOrigin)
	}
	category, ok := commonannotationsv1.Category_value[r.Category]
	if !ok {
		return nil, fmt.Errorf("annotation %s has unknown category %q", r.ID, r.Category)
	}
	b := annotationsv1.Annotation_builder{
		Id:         proto.String(r.ID),
		StartTime:  timestamppb.New(r.StartTime.Time),
		Text:       proto.String(r.Text),
		Origin:     annotationsv1.Origin(origin).Enum(),
		Category:   commonannotationsv1.Category(category).Enum(),
		CreateTime: timestamppb.New(r.CreateTime.Time),
		UpdateTime: timestamppb.New(r.UpdateTime.Time),
		Etag:       proto.String(etagOf(r.Version)),
	}
	if r.AuthorDisplayName != "" {
		b.AuthorDisplayName = proto.String(r.AuthorDisplayName)
	}
	if r.Emoji != "" {
		b.Emoji = proto.String(r.Emoji)
	}
	if r.Uri != "" {
		b.Uri = proto.String(r.Uri)
	}
	if r.UriSetByClient {
		b.UriSetByClient = proto.Bool(true)
	}
	if r.ClientHost != "" {
		b.ClientHost = proto.String(r.ClientHost)
	}
	if r.EndTime.Valid {
		b.EndTime = timestamppb.New(r.EndTime.Time)
	}
	if r.Ongoing {
		b.Ongoing = proto.Bool(true)
	}
	if r.Burst != nil {
		d, err := decodeBurst(r.Burst)
		if err != nil {
			return nil, fmt.Errorf("annotation %s: %w", r.ID, err)
		}
		b.Burst = d
	}
	if d := detailsMessage(annotationsv1.Origin(origin)); d != nil && r.Details != nil {
		// As decodeBurst does, so a server rolled back past a newer pass still
		// lists that pass's notes.
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(r.Details, d); err != nil {
			return nil, fmt.Errorf("annotation %s: decode %s details: %w", r.ID, r.Origin, err)
		}
		switch d := d.(type) {
		case *annotationsv1.TrafficSourceDetails:
			b.TrafficSource = d
		case *annotationsv1.TrafficGapDetails:
			b.TrafficGap = d
		case *annotationsv1.MilestoneDetails:
			b.Milestone = d
		case *annotationsv1.PageLaunchDetails:
			b.PageLaunch = d
		case *annotationsv1.CookielessShiftDetails:
			b.CookielessShift = d
		case *annotationsv1.ReleaseDetails:
			b.Release = d
		case *annotationsv1.ContentLaunchDetails:
			b.ContentLaunch = d
		}
	}
	if r.ChartQuery != nil {
		// As decodeBurst does, so a server rolled back past a newer one still
		// lists the notes written on the newer one's charts.
		q := &insightsv1.InsightQuerySpec{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(r.ChartQuery, q); err != nil {
			return nil, fmt.Errorf("annotation %s: decode chart query: %w", r.ID, err)
		}
		b.ChartQuery = q
	}
	return b.Build(), nil
}

// detailsMessage is an empty details message for an origin whose notes keep
// theirs in the details column, and nil for any other origin.
func detailsMessage(origin annotationsv1.Origin) proto.Message {
	switch origin {
	case annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE:
		return &annotationsv1.TrafficSourceDetails{}
	case annotationsv1.Origin_ORIGIN_TRAFFIC_GAP:
		return &annotationsv1.TrafficGapDetails{}
	case annotationsv1.Origin_ORIGIN_MILESTONE:
		return &annotationsv1.MilestoneDetails{}
	case annotationsv1.Origin_ORIGIN_PAGE_LAUNCH:
		return &annotationsv1.PageLaunchDetails{}
	case annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT:
		return &annotationsv1.CookielessShiftDetails{}
	case annotationsv1.Origin_ORIGIN_RELEASE:
		return &annotationsv1.ReleaseDetails{}
	case annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH:
		return &annotationsv1.ContentLaunchDetails{}
	case annotationsv1.Origin_ORIGIN_PERSON, annotationsv1.Origin_ORIGIN_BURST:
		// A person's note has no details, and a burst's are in the burst column.
	}
	return nil
}

// knownPugOrigins names every origin of the notes pug writes that this server
// knows: every origin but a person's. A dismissal leaves out a note of an
// origin it doesn't know, as decode leaves one out of a read.
func knownPugOrigins() []string {
	names := make([]string, 0, len(annotationsv1.Origin_name))
	for v, name := range annotationsv1.Origin_name {
		if o := annotationsv1.Origin(v); o != annotationsv1.Origin_ORIGIN_UNSPECIFIED && o != annotationsv1.Origin_ORIGIN_PERSON {
			names = append(names, name)
		}
	}
	return names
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
