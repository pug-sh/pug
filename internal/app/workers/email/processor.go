package email

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/jackc/pgx/v5"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
	"google.golang.org/protobuf/proto"
)

// newsLasts is how long after a proxy stopped, or worked again, people still hear of it. After that it may be wrong.
const newsLasts = 24 * time.Hour

type Processor struct {
	read   *dbread.Queries
	mailer *coreemail.Service
}

func NewProcessor(read *dbread.Queries, mailer *coreemail.Service) *Processor {
	return &Processor{read: read, mailer: mailer}
}

func (p *Processor) ProcessMessage(ctx context.Context, data []byte) error {
	job := &emailworkerv1.EmailJob{}
	if err := proto.Unmarshal(data, job); err != nil {
		slog.ErrorContext(ctx, "failed to unmarshal email job", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return natsworker.NewPermanentError(err).With("worker", "misc_email")
	}
	if err := protovalidate.Validate(job); err != nil {
		slog.ErrorContext(ctx, "email job failed validation", slogx.Error(err),
			slog.String("dispatch_id", job.GetDispatchId()))
		telemetry.RecordError(ctx, err)
		return natsworker.NewPermanentError(err).With("worker", "misc_email")
	}

	key, err := idempotencyKeyForJob(job)
	if err != nil {
		slog.ErrorContext(ctx, "email job has no usable idempotency key", slogx.Error(err),
			slog.String("dispatch_id", job.GetDispatchId()))
		telemetry.RecordError(ctx, err)
		return natsworker.NewPermanentError(err).With("worker", "misc_email")
	}

	switch job.WhichPayload() {
	case emailworkerv1.EmailJob_MagicLink_case:
		err = p.mailer.SendMagicLink(
			ctx,
			job.GetMagicLink().GetEmail(),
			job.GetMagicLink().GetToken(),
			job.GetMagicLink().GetLanguage(),
			key,
		)
	case emailworkerv1.EmailJob_OrgMemberInvite_case:
		details, lookupErr := p.read.GetOrgInvitationEmailContextByID(ctx, job.GetOrgMemberInvite().GetInvitationId())
		if lookupErr != nil {
			slog.ErrorContext(ctx, "failed to load org invitation email context", slogx.Error(lookupErr),
				slog.String("invitation_id", job.GetOrgMemberInvite().GetInvitationId()))
			telemetry.RecordError(ctx, lookupErr)
			if errors.Is(lookupErr, pgx.ErrNoRows) {
				return natsworker.NewPermanentError(lookupErr).
					With("worker", "misc_email").
					With("invitation_id", job.GetOrgMemberInvite().GetInvitationId())
			}
			return lookupErr
		}
		name, address := coreorgs.InviteSender(details.InviterDisplayName, details.InviterEmail, details.InviterEmailVerified)
		err = p.mailer.SendOrgMemberInvite(
			ctx,
			job.GetOrgMemberInvite().GetEmail(),
			details.OrgDisplayName,
			coreemail.Inviter{Name: name, Email: address},
			job.GetOrgMemberInvite().GetToken(),
			job.GetOrgMemberInvite().GetLanguage(),
			key,
		)
	case emailworkerv1.EmailJob_EndpointNews_case:
		news := job.GetEndpointNews()
		if age := time.Since(news.GetNewsTime().AsTime()); age > newsLasts {
			slog.WarnContext(ctx, "news of an endpoint is too old to send", slog.String("dispatch_id", job.GetDispatchId()), slog.Duration("age", age))
			return nil
		}
		loc, zoneErr := tzx.Load(news.GetTimeZone())
		if zoneErr != nil {
			slog.WarnContext(ctx, "a project's reporting zone doesn't load here, so its email is in UTC", slogx.Error(zoneErr),
				slog.String("project_id", news.GetProjectId()))
			loc = time.UTC
		}
		err = p.mailer.SendEndpointNews(ctx, news, loc, key)
	case emailworkerv1.EmailJob_Payload_not_set_case:
		err := fmt.Errorf("unknown email job payload %v", job.WhichPayload())
		slog.ErrorContext(ctx, "email job carries an unknown payload", slogx.Error(err),
			slog.String("dispatch_id", job.GetDispatchId()))
		telemetry.RecordError(ctx, err)
		return natsworker.NewPermanentError(err).With("worker", "misc_email")
	}

	if err != nil {
		slog.ErrorContext(ctx, "failed to send email", slogx.Error(err),
			slog.String("dispatch_id", job.GetDispatchId())) // puglint:exempt (the mailer recorded it at source)
		if coreemail.IsPermanentError(err) {
			return natsworker.NewPermanentError(err).With("worker", "misc_email")
		}
		return err
	}
	return nil
}

// idempotencyKeyForJob keys the send on the dispatch id: fresh per issuance, so
// a resend never reuses the original's key, and stable across redeliveries.
// Errors on a blank id: providers skip the header, silently disabling dedup.
func idempotencyKeyForJob(job *emailworkerv1.EmailJob) (string, error) {
	id := strings.TrimSpace(job.GetDispatchId())
	if id == "" {
		return "", errors.New("email job has a blank dispatch id")
	}
	return id, nil
}
