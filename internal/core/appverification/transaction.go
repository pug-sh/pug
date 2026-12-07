package appverification

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// Check the current role and read the claims in the same writer snapshot. The
// interceptor can still hold a stale positive role after a failed invalidation.
func (s *Service) readAsAdmin(ctx context.Context, orgID, projectID, actor string, run func(*dbread.Queries) error) error {
	options := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.db, options, func(tx pgx.Tx) error {
		q := dbread.New(tx)
		role, err := q.GetOrgMemberRole(ctx, dbread.GetOrgMemberRoleParams{OrgID: orgID, CustomerID: actor})
		if err != nil {
			return missingAs(err, ErrForbidden)
		}
		if role != "ORG_ROLE_ADMIN" {
			return ErrForbidden
		}
		return run(q)
	})
	return reportStorageError(ctx, projectID, err)
}

// All claim mutations lock the live project before the claim. Project deletion
// takes the same project lock before it revokes claims and hides the project.
func (s *Service) withProject(ctx context.Context, orgID, projectID, actor string, run func(pgx.Tx, *dbwrite.Queries) (Claim, error)) (Claim, error) {
	if !validIDs(projectID) || strings.TrimSpace(actor) == "" || len(actor) > 250 || strings.ContainsRune(actor, 0) {
		return Claim{}, ErrInvalidInput
	}
	var result Claim
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		w := dbwrite.New(tx)
		if orgID == "" {
			project, err := w.GetAnyProjectByIDForUpdate(ctx, projectID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && project.DeletionTime.Valid) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		} else {
			_, err := w.GetProjectByIDForUpdate(ctx, dbwrite.GetProjectByIDForUpdateParams{OrgID: orgID, ID: projectID})
			if err != nil {
				return missingAs(err, ErrNotFound)
			}
			_, err = w.GetAppClaimAdminForShare(ctx, dbwrite.GetAppClaimAdminForShareParams{OrgID: orgID, CustomerID: actor})
			if err != nil {
				return missingAs(err, ErrForbidden)
			}
		}
		var err error
		result, err = run(tx, w)
		return err
	})
	if err != nil {
		return Claim{}, reportStorageError(ctx, projectID, err)
	}
	return result, nil
}

func (s *Service) withClaim(ctx context.Context, orgID, projectID, claimID, actor string, run func(*dbwrite.Queries, Claim) (Claim, error)) (Claim, error) {
	if !validIDs(claimID) {
		return Claim{}, ErrInvalidInput
	}
	return s.withProject(ctx, orgID, projectID, actor, func(_ pgx.Tx, w *dbwrite.Queries) (Claim, error) {
		row, err := w.GetAppClaimForUpdate(ctx, dbwrite.GetAppClaimForUpdateParams{ProjectID: projectID, ID: claimID})
		if err != nil {
			return Claim{}, missingAs(err, ErrNotFound)
		}
		return run(w, claimFromRow(row.AppVerificationClaim).at(row.CheckedAt.Time))
	})
}

func (s *Service) revoke(ctx context.Context, orgID, projectID, claimID, actor string) (Claim, error) {
	return s.withClaim(ctx, orgID, projectID, claimID, actor, func(w *dbwrite.Queries, claim Claim) (Claim, error) {
		if claim.State == Revoked || claim.State == Expired {
			return claim, nil
		}
		row, err := w.RevokeAppClaim(ctx, dbwrite.RevokeAppClaimParams{
			ID: claimID, ProjectID: projectID, RevokedBy: postgres.NewText(actor),
		})
		return claimFromRow(row), missingAs(err, ErrInvalidState)
	})
}
