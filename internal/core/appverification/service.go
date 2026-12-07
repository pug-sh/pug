// Package appverification binds a store app to a project after a claim-specific grant.
package appverification

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/rs/xid"
)

type Provider string

const (
	GooglePlay      Provider = "google_play"
	AppStoreConnect Provider = "app_store_connect"
)

type State string

const (
	PendingVerifier     State = "pending_verifier"
	AwaitingStoreAccess State = "awaiting_store_access"
	Verified            State = "verified"
	Expired             State = "expired"
	Revoked             State = "revoked"
)

var (
	ErrInvalidInput = errors.New("invalid app verification input")
	ErrNotFound     = errors.New("app verification claim or project not found")
	ErrForbidden    = errors.New("org admin role required")
	ErrConflict     = errors.New("the app or verifier is already in use")
	ErrInvalidState = errors.New("app verification claim cannot complete this operation in its current state")
)

type Claim struct {
	ID              string
	ProjectID       string
	Provider        Provider
	AppID           string
	State           State
	InviteEmail     string
	GoogleAccountID string
	AppleKeyID      string
	BundleID        string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	VerifiedAt      time.Time
}

type Service struct {
	db *pgxpool.Pool
}

// NewService reads from the writer so that a completed verification or revocation
// is visible immediately, including on a retry.
func NewService(pgW *pgxpool.Pool) *Service {
	return &Service{db: pgW}
}

func (s *Service) Create(ctx context.Context, orgID, projectID, actor string, provider Provider, input string) (Claim, error) {
	appID, err := NormalizeAppID(provider, input)
	if err != nil {
		return Claim{}, err
	}
	if !validIDs(orgID, actor) {
		return Claim{}, ErrInvalidInput
	}
	return s.withProject(ctx, orgID, projectID, actor, func(tx pgx.Tx, w *dbwrite.Queries) (Claim, error) {
		// Use the database cutoff of this expiry update for the create decision.
		// The project lock prevents another create between retirement and lookup.
		app := dbread.GetActiveAppClaimParams{ProjectID: projectID, Provider: string(provider), AppID: appID}
		if err := w.ExpireAppClaimsForApp(ctx, dbwrite.ExpireAppClaimsForAppParams(app)); err != nil {
			return Claim{}, err
		}
		active, err := dbread.New(tx).GetActiveAppClaim(ctx, app)
		switch {
		case err == nil:
			return claimFromRow(dbwrite.AppVerificationClaim(active)), nil
		case !errors.Is(err, pgx.ErrNoRows):
			return Claim{}, err
		}
		row, err := w.CreateAppClaim(ctx, dbwrite.CreateAppClaimParams{
			ID: xid.New().String(), ProjectID: projectID, Provider: string(provider), AppID: appID, CreatedBy: actor,
		})
		return claimFromRow(row), err
	})
}

func (s *Service) Get(ctx context.Context, orgID, projectID, claimID, actor string) (Claim, error) {
	if !validIDs(orgID, projectID, claimID, actor) {
		return Claim{}, ErrInvalidInput
	}
	var row dbread.GetAppClaimRow
	err := s.readAsAdmin(ctx, orgID, projectID, actor, func(q *dbread.Queries) error {
		var err error
		row, err = q.GetAppClaim(ctx, dbread.GetAppClaimParams{OrgID: orgID, ProjectID: projectID, ID: claimID})
		return missingAs(err, ErrNotFound)
	})
	if err != nil {
		return Claim{}, err
	}
	return claimFromRow(dbwrite.AppVerificationClaim(row.AppVerificationClaim)).at(row.CheckedAt.Time), nil
}

func (s *Service) List(ctx context.Context, orgID, projectID, afterID, actor string, limit int) ([]Claim, error) {
	if !validIDs(orgID, projectID, actor) || (afterID != "" && !validIDs(afterID)) || limit < 1 || limit > 101 {
		return nil, ErrInvalidInput
	}
	var rows []dbread.ListAppClaimsRow
	err := s.readAsAdmin(ctx, orgID, projectID, actor, func(q *dbread.Queries) error {
		var err error
		rows, err = q.ListAppClaims(ctx, dbread.ListAppClaimsParams{
			OrgID: orgID, ProjectID: projectID, AfterID: afterID, PageLimit: int32(limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	claims := make([]Claim, 0, len(rows))
	for _, row := range rows {
		claims = append(claims, claimFromRow(dbwrite.AppVerificationClaim(row.AppVerificationClaim)).at(row.CheckedAt.Time))
	}
	return claims, nil
}

func (s *Service) Revoke(ctx context.Context, orgID, projectID, claimID, actor string) (Claim, error) {
	if !validIDs(orgID, actor) {
		return Claim{}, ErrInvalidInput
	}
	return s.revoke(ctx, orgID, projectID, claimID, actor)
}

func (s *Service) RevokeByOperator(ctx context.Context, projectID, claimID, actor string) (Claim, error) {
	return s.revoke(ctx, "", projectID, claimID, strings.TrimSpace(actor))
}

func claimFromRow(row dbwrite.AppVerificationClaim) Claim {
	return Claim{
		ID: row.ID, ProjectID: row.ProjectID, Provider: Provider(row.Provider),
		AppID: row.AppID, State: State(row.State), InviteEmail: row.InviteEmail.String,
		GoogleAccountID: row.GoogleAccountID.String, AppleKeyID: row.AppleKeyID.String,
		BundleID: row.BundleID.String, CreatedAt: row.CreateTime.Time,
		ExpiresAt: row.ExpiresAt.Time, VerifiedAt: row.VerifiedAt.Time,
	}
}

func (claim Claim) at(checkedAt time.Time) Claim {
	if (claim.State == PendingVerifier || claim.State == AwaitingStoreAccess) && !checkedAt.Before(claim.ExpiresAt) {
		claim.State = Expired
	}
	return claim
}

func validIDs(ids ...string) bool {
	for _, id := range ids {
		parsed, err := xid.FromString(id)
		if err != nil || parsed.String() != id {
			return false
		}
	}
	return true
}

func missingAs(err, replacement error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return replacement
	}
	return err
}

func reportStorageError(ctx context.Context, projectID string, err error) error {
	switch {
	case err == nil, errors.Is(err, ErrInvalidInput), errors.Is(err, ErrNotFound),
		errors.Is(err, ErrForbidden), errors.Is(err, ErrConflict), errors.Is(err, ErrInvalidState):
		return err
	default:
		slog.ErrorContext(ctx, "app verification storage operation failed", slog.String("project_id", projectID), slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
}
