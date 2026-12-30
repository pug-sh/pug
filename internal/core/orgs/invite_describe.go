package orgs

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

// Invite is what an invitation says to the person who got it.
type Invite struct {
	OrgID          string
	OrgDisplayName string
	// Who sent it. Without an address there is no name either.
	InviterDisplayName string
	InviterEmail       string
}

// DescribeInvite refuses the invitations that ApplyInviteAcceptanceInTx refuses, and
// changes nothing.
func DescribeInvite(ctx context.Context, r *dbread.Queries, invitationID string) (Invite, error) {
	inv, err := r.GetOrgInvitationEmailContextByID(ctx, invitationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Invite{}, ErrInviteNotFound
		}
		slog.ErrorContext(ctx, "failed to read an org invitation to describe it", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return Invite{}, err
	}
	if err := checkInviteOpen(inv.Status, inv.ExpiresAt.Time); err != nil {
		return Invite{}, err
	}
	name, address := InviteSender(inv.InviterDisplayName, inv.InviterEmail, inv.InviterEmailVerified)
	if address == "" {
		name = ""
	}
	return Invite{OrgID: inv.OrgID, OrgDisplayName: inv.OrgDisplayName, InviterDisplayName: name, InviterEmail: address}, nil
}

// One word of the characters protovalidate allows in an address. A sign-in provider's
// address is only known to be ASCII, so it can hold spaces.
var plainAddress = regexp.MustCompile("^[a-zA-Z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-zA-Z0-9.-]+$")

// InviteSender returns what an invite may say about its sender, each part "" when it may
// not be shown: an address only once it was proved, and no name that holds an @, which
// would read as an address.
func InviteSender(displayName, email string, verified bool) (name, address string) {
	if name = strings.TrimSpace(displayName); strings.ContainsAny(name, "@\uff20\ufe6b") {
		name = ""
	}
	if verified && plainAddress.MatchString(email) {
		address = email
	}
	return name, address
}
