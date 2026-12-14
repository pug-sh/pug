package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"google.golang.org/protobuf/proto"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

// mail publishes, for each notice not yet sent, one email job per admin of its org, and marks the
// notice sent once every one of them published. A job's dispatch id, its mail's idempotency key,
// is the notice's id and the admin's, so a pass that fails before it marks a notice sent publishes
// the same jobs again at the next. A notice with no requests left, which went with their projects,
// is marked sent with none.
func (s *Service) mail(ctx context.Context) error {
	notices, err := s.read.ListUnsentErasureNotices(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to list unsent erasure notices", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	var errs []error
	for _, n := range notices {
		errs = append(errs, s.mailNotice(ctx, n))
	}
	return errors.Join(errs...)
}

// mailNotice publishes the email jobs of notice n, and marks it sent.
func (s *Service) mailNotice(ctx context.Context, n dbread.ListUnsentErasureNoticesRow) error {
	fail := func(msg string, err error) error {
		err = fmt.Errorf("erasure notice %s: %w", n.ID, err)
		slog.ErrorContext(ctx, msg, slog.String("notice_id", n.ID), slog.String("org_id", n.OrgID), slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	count, err := s.read.CountErasureNoticeRequests(ctx, n.ID)
	if err != nil {
		return fail("failed to count an erasure notice's requests", err)
	}
	if count > 0 {
		admins, err := s.read.ListOrgAdmins(ctx, n.OrgID)
		if err != nil {
			return fail("failed to list the admins an erasure notice mails", err)
		}
		for _, customerID := range admins {
			data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
				DispatchId: proto.String(n.ID + ":" + customerID),
				ErasureNotice: emailworkerv1.ErasureNoticePayload_builder{
					CustomerId: proto.String(customerID),
					NoticeId:   proto.String(n.ID),
				}.Build(),
			}.Build())
			if err != nil {
				return fail("failed to marshal an erasure notice's email job", err)
			}
			if err := s.pub.Publish(ctx, natsdeps.MiscEmailJobsSubject, data); err != nil {
				return fail("failed to publish an erasure notice's email job", err)
			}
		}
	}
	if err := s.write.MarkErasureNoticeSent(ctx, n.ID); err != nil {
		return fail("failed to mark an erasure notice sent", err)
	}
	return nil
}
