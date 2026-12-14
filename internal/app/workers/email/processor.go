package email

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"buf.build/go/protovalidate"
	"github.com/jackc/pgx/v5"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"google.golang.org/protobuf/proto"
)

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
		err = p.mailer.SendOrgMemberInvite(
			ctx,
			details.OrgID,
			job.GetOrgMemberInvite().GetEmail(),
			details.OrgDisplayName,
			details.InviterDisplayName,
			job.GetOrgMemberInvite().GetToken(),
			key,
		)
	case emailworkerv1.EmailJob_ErasureNotice_case:
		notice, lookupErr := p.loadErasureNotice(ctx, job.GetErasureNotice().GetNoticeId())
		if lookupErr != nil {
			return lookupErr
		}
		if len(notice.rows) == 0 {
			return nil
		}
		to, lookupErr := p.adminAddress(ctx, notice.orgID, job.GetErasureNotice().GetCustomerId())
		if lookupErr != nil {
			return lookupErr
		}
		if to == "" {
			return nil
		}
		err = p.mailer.SendErasureNotice(
			ctx,
			notice.orgID,
			to,
			notice.orgName,
			notice.rows,
			notice.more,
			key,
		)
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

// erasureNoticeRows is the most requests an erasure notice lists. It says how many more finished.
const erasureNoticeRows = 100

// erasureNotice is what an erasure notice's mail tells: its org, and the requests it lists.
type erasureNotice struct {
	orgID, orgName string
	rows           []coreemail.ErasureNoticeRow
	more           int // how many more requests finished
}

// loadErasureNotice loads notice id's org, its first erasureNoticeRows requests, and how many
// more, the last two from one read. A notice whose requests all went with their projects lists
// none, and sends nothing. A notice or org that is gone is a permanent error, as an invitation
// that is gone is.
func (p *Processor) loadErasureNotice(ctx context.Context, id string) (erasureNotice, error) {
	fail := func(msg string, err error) (erasureNotice, error) {
		slog.ErrorContext(ctx, msg, slogx.Error(err), slog.String("notice_id", id))
		telemetry.RecordError(ctx, err)
		if errors.Is(err, pgx.ErrNoRows) {
			return erasureNotice{}, natsworker.NewPermanentError(err).With("worker", "misc_email").With("notice_id", id)
		}
		return erasureNotice{}, err
	}
	notice, err := p.read.GetErasureNotice(ctx, id)
	if err != nil {
		return fail("failed to load an erasure notice", err)
	}
	rows, err := p.read.ListErasureNoticeRequests(ctx, dbread.ListErasureNoticeRequestsParams{
		NoticeID: id,
		RowLimit: erasureNoticeRows,
	})
	if err != nil {
		return fail("failed to list an erasure notice's requests", err)
	}
	if len(rows) == 0 {
		slog.InfoContext(ctx, "erasure notice's requests went with their projects; nothing sent", slog.String("notice_id", id))
		return erasureNotice{}, nil
	}
	org, err := p.read.GetOrgByID(ctx, notice.OrgID)
	if err != nil {
		return fail("failed to load an erasure notice's org", err)
	}
	out := erasureNotice{orgID: notice.OrgID, orgName: org.DisplayName, more: int(rows[0].Total) - len(rows)}
	for _, r := range rows {
		out.rows = append(out.rows, coreemail.ErasureNoticeRow{
			RequestID:   r.ID,
			ProjectName: r.ProjectName,
			RequestedAt: r.RequestedAt.Time,
			CompletedAt: r.CompletedAt.Time,
		})
	}
	return out, nil
}

// adminAddress is customerID's address while they are an admin of orgID, or "" once they are not:
// an erasure notice mails the org's admins as they are when it sends, so one removed or demoted
// since the pass published the job gets nothing.
func (p *Processor) adminAddress(ctx context.Context, orgID, customerID string) (string, error) {
	addr, err := p.read.GetOrgAdminEmail(ctx, dbread.GetOrgAdminEmailParams{OrgID: orgID, CustomerID: customerID})
	if errors.Is(err, pgx.ErrNoRows) {
		slog.InfoContext(ctx, "erasure notice's customer is no longer an admin of its org; nothing sent",
			slog.String("org_id", orgID), slog.String("customer_id", customerID))
		return "", nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to load the address of an erasure notice's admin", slogx.Error(err),
			slog.String("org_id", orgID), slog.String("customer_id", customerID))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	return addr, nil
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
