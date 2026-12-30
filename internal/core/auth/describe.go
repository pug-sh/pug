package auth

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/pug-sh/pug/internal/core/emailaction"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

// MagicLink is what a link from an email is for.
type MagicLink struct {
	Email string
	// Nil for a sign-in link.
	Invite *coreorgs.Invite
}

// DescribeMagicLink says what a link is for and leaves it unused. It returns
// ErrInvalidToken for the links CompleteMagicLink returns it for, and says nothing about
// SSO: only using the link does.
func (s *Service) DescribeMagicLink(ctx context.Context, token string) (MagicLink, error) {
	r := dbread.New(s.pgW) // A replica may not have a new link yet.
	emailToken, err := r.GetValidEmailActionTokenByHash(ctx, hashToken(token))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return MagicLink{}, ErrInvalidToken
		}
		slog.ErrorContext(ctx, "failed to look up a magic-link token to describe it", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return MagicLink{}, err
	}
	switch emailaction.Purpose(emailToken.Purpose) {
	case emailaction.PurposeMagicLink:
		return MagicLink{Email: emailToken.Email}, nil
	case emailaction.PurposeOrgInvite:
		invite, err := coreorgs.DescribeInvite(ctx, r, emailToken.OrgInvitationID.String)
		if err != nil {
			return MagicLink{}, inviteTokenError(err)
		}
		return MagicLink{Email: emailToken.Email, Invite: &invite}, nil
	default:
		return MagicLink{}, ErrInvalidToken
	}
}

// inviteTokenError returns ErrInvalidToken for an invitation that can't be accepted
// anymore, and err itself for any other.
func inviteTokenError(err error) error {
	switch {
	case errors.Is(err, coreorgs.ErrInviteNotFound),
		errors.Is(err, coreorgs.ErrInviteNotPending),
		errors.Is(err, coreorgs.ErrInviteExpired):
		return ErrInvalidToken
	default:
		return err
	}
}
