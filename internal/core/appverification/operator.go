package appverification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"strings"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

func (s *Service) Assign(ctx context.Context, projectID, claimID, actor, inviteEmail, verifierID string) (Claim, error) {
	inviteEmail = strings.ToLower(strings.TrimSpace(inviteEmail))
	addr, err := mail.ParseAddress(inviteEmail)
	if err != nil || addr.Address != inviteEmail || len(inviteEmail) > 254 {
		return Claim{}, ErrInvalidInput
	}
	actor = strings.TrimSpace(actor)
	return s.withClaim(ctx, "", projectID, claimID, actor, func(w *dbwrite.Queries, claim Claim) (Claim, error) {
		switch claim.Provider {
		case GooglePlay:
			// Verify compares the ID as text with the token's azp, which never
			// carries a leading zero, so a padded ID could never verify. Google's
			// examples show 21 digits, but its docs promise only a unique numeric
			// ID, so the length is only capped, not fixed.
			if !strings.HasSuffix(inviteEmail, ".iam.gserviceaccount.com") || len(verifierID) > 32 ||
				!digits.MatchString(verifierID) || strings.HasPrefix(verifierID, "0") {
				return Claim{}, ErrInvalidInput
			}
		case AppStoreConnect:
			if verifierID != "" {
				return Claim{}, ErrInvalidInput
			}
		}
		if claim.State == AwaitingStoreAccess && claim.InviteEmail == inviteEmail && claim.GoogleAccountID == verifierID {
			return claim, nil
		}
		if claim.State != PendingVerifier {
			return Claim{}, ErrInvalidState
		}
		if err := reserve(ctx, w, claim.Provider, "invite_email", inviteEmail); err != nil {
			return Claim{}, err
		}
		if claim.Provider == GooglePlay {
			if err := reserve(ctx, w, claim.Provider, "google_account_id", verifierID); err != nil {
				return Claim{}, err
			}
		}
		row, err := w.AssignAppClaimVerifier(ctx, dbwrite.AssignAppClaimVerifierParams{
			ID: claimID, ProjectID: projectID, InviteEmail: postgres.NewText(inviteEmail),
			GoogleAccountID: postgres.NewOptionalText(verifierID), AssignedBy: postgres.NewText(actor),
		})
		return claimFromRow(row), missingAs(err, ErrInvalidState)
	})
}

func (s *Service) BindAppleKey(ctx context.Context, projectID, claimID, actor, keyID string) (Claim, error) {
	if !appleKey.MatchString(keyID) {
		return Claim{}, ErrInvalidInput
	}
	actor = strings.TrimSpace(actor)
	return s.withClaim(ctx, "", projectID, claimID, actor, func(w *dbwrite.Queries, claim Claim) (Claim, error) {
		if claim.Provider != AppStoreConnect || claim.State != AwaitingStoreAccess {
			return Claim{}, ErrInvalidState
		}
		if claim.AppleKeyID == keyID {
			return claim, nil
		}
		if claim.AppleKeyID != "" {
			return Claim{}, ErrInvalidState
		}
		if err := reserve(ctx, w, claim.Provider, "apple_key_id", keyID); err != nil {
			return Claim{}, err
		}
		row, err := w.BindAppClaimAppleKey(ctx, dbwrite.BindAppClaimAppleKeyParams{
			ID: claimID, ProjectID: projectID, AppleKeyID: postgres.NewText(keyID), AppleKeyBoundBy: postgres.NewText(actor),
		})
		return claimFromRow(row), missingAs(err, ErrInvalidState)
	})
}

// StoreLookup checks the exact app using the assigned verifier and returns the
// provider-confirmed bundle ID for Apple. This callback is only wired into the
// local operator CLI.
type StoreLookup func(context.Context, Claim) (string, error)

func (s *Service) Verify(ctx context.Context, projectID, claimID, actor string, lookup StoreLookup) (Claim, error) {
	actor = strings.TrimSpace(actor)
	initial, err := s.withClaim(ctx, "", projectID, claimID, actor, func(_ *dbwrite.Queries, claim Claim) (Claim, error) {
		if claim.State == Verified || canCheckStore(claim) {
			return claim, nil
		}
		return Claim{}, ErrInvalidState
	})
	if err != nil || initial.State == Verified {
		return initial, err
	}

	// Remote work holds neither a transaction nor a project lock.
	bundleID, err := lookup(ctx, initial)
	if err != nil {
		return Claim{}, err
	}
	if initial.Provider == AppStoreConnect && bundleID == "" {
		return Claim{}, ErrInvalidInput
	}
	return s.withClaim(ctx, "", projectID, claimID, actor, func(w *dbwrite.Queries, current Claim) (Claim, error) {
		if current.State == Verified {
			return current, nil
		}
		if !canCheckStore(current) || current.Provider != initial.Provider || current.AppID != initial.AppID ||
			current.InviteEmail != initial.InviteEmail || current.GoogleAccountID != initial.GoogleAccountID || current.AppleKeyID != initial.AppleKeyID {
			return Claim{}, ErrInvalidState
		}
		row, err := w.VerifyAppClaim(ctx, dbwrite.VerifyAppClaimParams{
			ID: claimID, ProjectID: projectID, BundleID: postgres.NewOptionalText(bundleID), VerifiedBy: postgres.NewText(actor),
		})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UniqueViolation && pgErr.ConstraintName == "app_verification_claims_verified_app_idx" {
			return Claim{}, ErrConflict
		}
		if err != nil {
			return Claim{}, missingAs(err, ErrInvalidState)
		}
		// The update checks the deadline before the unique index makes it wait
		// for another transaction that holds this app's verified row, so check
		// it again after that wait. Returning an error rolls the update back.
		after, err := w.GetAppClaimForUpdate(ctx, dbwrite.GetAppClaimForUpdateParams{ProjectID: projectID, ID: claimID})
		if err != nil {
			return Claim{}, err
		}
		if !after.CheckedAt.Time.Before(row.ExpiresAt.Time) {
			return Claim{}, ErrInvalidState
		}
		return claimFromRow(row), nil
	})
}

func canCheckStore(claim Claim) bool {
	return claim.State == AwaitingStoreAccess && claim.InviteEmail != "" &&
		((claim.Provider == GooglePlay && claim.GoogleAccountID != "") ||
			(claim.Provider == AppStoreConnect && claim.AppleKeyID != ""))
}

func reserve(ctx context.Context, w *dbwrite.Queries, provider Provider, kind, identity string) error {
	digest := sha256.Sum256([]byte(identity))
	count, err := w.ReserveAppVerifier(ctx, dbwrite.ReserveAppVerifierParams{
		Provider: string(provider), Kind: kind, Discriminator: hex.EncodeToString(digest[:]),
	})
	if err == nil && count == 0 {
		return ErrConflict
	}
	return err
}
