// Package audiences stores project audience rules and evaluates membership.
package audiences

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/deps/clickhouse"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

var (
	ErrNotFound    = errors.New("audience not found")
	ErrChanged     = errors.New("audience has a newer revision")
	ErrInvalidName = errors.New("audience name must be 1 to 150 characters and contain no null bytes")
	ErrInvalidPage = errors.New("invalid audience page size")
)

type Service struct {
	read  *dbread.Queries
	write *dbwrite.Queries
	ch    *clickhouse.Conn
}

// NewService uses the primary for audience metadata so a saved edit is visible
// immediately when the caller lists, reads or previews the audience.
func NewService(pg *pgxpool.Pool, ch *clickhouse.Conn) *Service {
	return &Service{read: dbread.New(pg), write: dbwrite.New(pg), ch: ch}
}

type Preview struct {
	Count      uint64
	ProfileIDs []string
}

func (s *Service) Preview(ctx context.Context, projectID string, rules *audiencesv1.AudienceRuleSet, asOf time.Time) (Preview, error) {
	query, args, err := buildPreviewQuery(projectID, rules, asOf)
	if err != nil {
		return Preview{}, err
	}
	var preview Preview
	if err := s.ch.QueryRow(ctx, query, args...).Scan(&preview.Count, &preview.ProfileIDs); err != nil {
		return Preview{}, fmt.Errorf("read audience preview: %w", err)
	}
	return preview, nil
}

func (s *Service) Create(ctx context.Context, projectID, name string, rules *audiencesv1.AudienceRuleSet) (*audiencesv1.Audience, error) {
	name, data, err := encodeAudience(projectID, name, rules)
	if err != nil {
		return nil, err
	}
	row, err := s.write.CreateAudience(ctx, dbwrite.CreateAudienceParams{
		ProjectID: projectID, ID: xid.New().String(), Name: name, RuleSet: data,
	})
	if err != nil {
		return nil, fmt.Errorf("create audience: %w", err)
	}
	return decodeAudience(dbread.Audience(row))
}

func (s *Service) Get(ctx context.Context, projectID, id string) (*audiencesv1.Audience, error) {
	row, err := s.read.GetAudience(ctx, dbread.GetAudienceParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get audience: %w", err)
	}
	return decodeAudience(row)
}

func (s *Service) List(ctx context.Context, projectID, afterID string, limit int32) ([]*audiencesv1.Audience, string, error) {
	if limit < 0 || limit > 100 {
		return nil, "", ErrInvalidPage
	}
	if limit == 0 {
		limit = 50
	}
	rows, err := s.read.ListAudiences(ctx, dbread.ListAudiencesParams{
		ProjectID: projectID, AfterID: afterID, RowLimit: limit + 1,
	})
	if err != nil {
		return nil, "", fmt.Errorf("list audiences: %w", err)
	}

	var next string
	if len(rows) > int(limit) {
		rows = rows[:limit]
		next = rows[len(rows)-1].ID
	}
	result := make([]*audiencesv1.Audience, 0, len(rows))
	for _, row := range rows {
		audience, err := decodeAudience(row)
		if err != nil {
			return nil, "", err
		}
		result = append(result, audience)
	}
	return result, next, nil
}

func (s *Service) Update(ctx context.Context, projectID, id string, revision int32, name string, rules *audiencesv1.AudienceRuleSet) (*audiencesv1.Audience, error) {
	name, data, err := encodeAudience(projectID, name, rules)
	if err != nil {
		return nil, err
	}
	row, err := s.write.UpdateAudience(ctx, dbwrite.UpdateAudienceParams{
		ProjectID: projectID, ID: id, Revision: revision, Name: name, RuleSet: data,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, lookupErr := s.Get(ctx, projectID, id); lookupErr != nil {
			return nil, lookupErr
		}
		return nil, ErrChanged
	}
	if err != nil {
		return nil, fmt.Errorf("update audience: %w", err)
	}
	return decodeAudience(dbread.Audience(row))
}

func (s *Service) Delete(ctx context.Context, projectID, id string) error {
	count, err := s.write.DeleteAudience(ctx, dbwrite.DeleteAudienceParams{ProjectID: projectID, ID: id})
	if err != nil {
		return fmt.Errorf("delete audience: %w", err)
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func encodeAudience(projectID, name string, rules *audiencesv1.AudienceRuleSet) (string, []byte, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 150 || strings.IndexByte(name, 0) >= 0 {
		return "", nil, ErrInvalidName
	}
	if _, _, err := buildPreviewQuery(projectID, rules, time.Now()); err != nil {
		return "", nil, err
	}
	data, err := protojson.Marshal(rules)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrInvalidRules, err)
	}
	return name, data, nil
}

func decodeAudience(row dbread.Audience) (*audiencesv1.Audience, error) {
	rules := &audiencesv1.AudienceRuleSet{}
	if err := protojson.Unmarshal(row.RuleSet, rules); err != nil {
		return nil, fmt.Errorf("decode rules for audience %s: %w", row.ID, err)
	}
	return audiencesv1.Audience_builder{
		Id:         proto.String(row.ID),
		Name:       proto.String(row.Name),
		RuleSet:    rules,
		Revision:   proto.Int32(row.Revision),
		CreateTime: timestamppb.New(row.CreateTime.Time),
		UpdateTime: timestamppb.New(row.UpdateTime.Time),
	}.Build(), nil
}
