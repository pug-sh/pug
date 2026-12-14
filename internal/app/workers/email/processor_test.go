package email

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	orgsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
)

type fakeProvider struct {
	msgs []coreemail.Message
	err  error
}

func (p *fakeProvider) Send(_ context.Context, msg coreemail.Message) error {
	p.msgs = append(p.msgs, msg)
	return p.err
}

// TestProcessorMagicLinkIdempotencyKeyIsStableOnRetry pins the contract that
// NATS redelivery (or any duplicate ProcessMessage call) produces the SAME
// idempotency key. Resend and other providers dedupe on this header
// server-side, so a regression that derived the key from time.Now() or a
// random nonce would silently break dedup and surface as duplicate emails.
func TestProcessorMagicLinkIdempotencyKeyIsStableOnRetry(t *testing.T) {
	provider := &fakeProvider{}
	mailer, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@example.com",
	}, provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	processor := NewProcessor(nil, mailer)
	data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
		DispatchId: proto.String("dispatch-1"),
		MagicLink: emailworkerv1.MagicLinkPayload_builder{
			Email: proto.String("retry@example.com"),
			Token: proto.String("stable-token"),
		}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	for i := range 2 {
		if err := processor.ProcessMessage(context.Background(), data); err != nil {
			t.Fatalf("ProcessMessage attempt %d: %v", i, err)
		}
	}
	if len(provider.msgs) != 2 {
		t.Fatalf("expected 2 sends, got %d", len(provider.msgs))
	}
	if provider.msgs[0].IdempotencyKey == "" {
		t.Fatal("idempotency key must be non-empty")
	}
	if provider.msgs[0].IdempotencyKey != provider.msgs[1].IdempotencyKey {
		t.Fatalf("idempotency key differs across retries: %q vs %q",
			provider.msgs[0].IdempotencyKey, provider.msgs[1].IdempotencyKey)
	}
	if strings.Contains(provider.msgs[0].IdempotencyKey, "stable-token") {
		t.Fatalf("idempotency key leaks the raw token: %q", provider.msgs[0].IdempotencyKey)
	}
}

// inviteJob builds an invite job carrying dispatchID, for the key tests below.
func inviteJob(dispatchID string) *emailworkerv1.EmailJob {
	return emailworkerv1.EmailJob_builder{
		DispatchId: proto.String(dispatchID),
		OrgMemberInvite: emailworkerv1.OrgMemberInvitePayload_builder{
			Email:        proto.String("invitee@example.com"),
			InvitationId: proto.String("invite-1"),
			Token:        proto.String("a-token"),
		}.Build(),
	}.Build()
}

// inviteJobWithoutDispatchID builds the same job with the field unset, so
// protovalidate's `required` has-bit check is what rejects it.
func inviteJobWithoutDispatchID() *emailworkerv1.EmailJob {
	job := inviteJob("")
	job.ClearDispatchId()
	return job
}

// TestIdempotencyKeyRotatesPerDispatch pins the counterpart to retry stability:
// a resend keeps the invitation id, so only the per-send dispatch id keeps its
// key off the original send's and stops the provider deduping it away.
func TestIdempotencyKeyRotatesPerDispatch(t *testing.T) {
	first, err := idempotencyKeyForJob(inviteJob("dispatch-1"))
	if err != nil {
		t.Fatalf("idempotencyKeyForJob: %v", err)
	}
	second, err := idempotencyKeyForJob(inviteJob("dispatch-2"))
	if err != nil {
		t.Fatalf("idempotencyKeyForJob: %v", err)
	}
	if first == second {
		t.Fatalf("resend reused the original send's idempotency key: %q", first)
	}
}

// TestIdempotencyKeyRejectsBlankDispatchID pins that an unusable key is an error
// rather than a weak key: providers omit the header when it is blank, so a
// fallback would disable dedup with no error, no log and no metric. The empty
// case also covers protovalidate's `required`, which only checks the has-bit.
func TestIdempotencyKeyRejectsBlankDispatchID(t *testing.T) {
	for _, dispatchID := range []string{"", "   "} {
		if _, err := idempotencyKeyForJob(inviteJob(dispatchID)); err == nil {
			t.Fatalf("expected an error for dispatch id %q", dispatchID)
		}
	}
}

// TestProcessorRejectsJobWithoutDispatchID pins that an unusable dispatch id is
// rejected before any send: validation runs ahead of the mailer, so a nil
// mailer is enough to prove nothing was sent.
//
// Two guards, not one: protovalidate's `required` catches an absent id, but
// min_len=1 admits whitespace, which only idempotencyKeyForJob's TrimSpace
// rejects. Covering just the absent case would leave that second guard unrun.
func TestProcessorRejectsJobWithoutDispatchID(t *testing.T) {
	cases := []struct {
		name string
		job  *emailworkerv1.EmailJob
	}{
		{"absent", inviteJobWithoutDispatchID()},
		{"whitespace_only", inviteJob("   ")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := proto.Marshal(tc.job)
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			err = NewProcessor(nil, nil).ProcessMessage(context.Background(), data)
			if err == nil || !natsworker.IsPermanentError(err) {
				t.Fatalf("expected permanent error, got %v", err)
			}
		})
	}
}

func TestProcessorPermanentProviderErrorMapsToDLQ(t *testing.T) {
	provider := &fakeProvider{err: coreemail.NewPermanentError(errors.New("bad request"))}
	mailer, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@example.com",
	}, provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	processor := NewProcessor(nil, mailer)
	data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
		DispatchId: proto.String("dispatch-1"),
		MagicLink: emailworkerv1.MagicLinkPayload_builder{
			Email: proto.String("test@example.com"),
			Token: proto.String("magic-token"),
		}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}

	err = processor.ProcessMessage(context.Background(), data)
	if err == nil || !natsworker.IsPermanentError(err) {
		t.Fatalf("expected permanent error, got %v", err)
	}
}

// TestProcessorRejectsMalformedProtoAsPermanent pins that a non-proto payload
// (corrupted byte stream on the NATS subject) is classified as permanent so
// the worker terminates it instead of looping until MaxDeliver.
func TestProcessorRejectsMalformedProtoAsPermanent(t *testing.T) {
	processor := NewProcessor(nil, nil)
	err := processor.ProcessMessage(context.Background(), []byte("not-a-proto"))
	if err == nil || !natsworker.IsPermanentError(err) {
		t.Fatalf("expected permanent error for malformed proto, got %v", err)
	}
}

// TestProcessorRejectsEmptyPayloadAsPermanent pins that an EmailJob with no
// payload oneof set is classified as permanent (protovalidate rejects it).
func TestProcessorRejectsEmptyPayloadAsPermanent(t *testing.T) {
	processor := NewProcessor(nil, nil)
	data, err := proto.Marshal(&emailworkerv1.EmailJob{})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if err := processor.ProcessMessage(context.Background(), data); err == nil || !natsworker.IsPermanentError(err) {
		t.Fatalf("expected permanent error for empty payload, got %v", err)
	}
}

// TestProcessorOrgInviteMissingInvitationIsPermanent pins that an org invite
// pointing at a missing invitation_id is permanent (DLQ immediately) so the
// worker doesn't burn the retry budget on a row that will never appear.
func TestProcessorOrgInviteMissingInvitationIsPermanent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	provider := &fakeProvider{}
	mailer, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@example.com",
	}, provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	processor := NewProcessor(dbread.New(db.PgW), mailer)
	data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
		DispatchId: proto.String("dispatch-1"),
		OrgMemberInvite: emailworkerv1.OrgMemberInvitePayload_builder{
			Email:        proto.String("ghost@example.com"),
			InvitationId: proto.String("does-not-exist"),
			Token:        proto.String("any-token"),
		}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	err = processor.ProcessMessage(context.Background(), data)
	if err == nil || !natsworker.IsPermanentError(err) {
		t.Fatalf("expected permanent error for missing invitation, got %v", err)
	}
	if len(provider.msgs) != 0 {
		t.Fatalf("expected no send when invitation missing, got %d", len(provider.msgs))
	}
}

func TestProcessorOrgInviteLoadsInvitationContext(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	db := testutil.SetupPostgres(t)
	write := dbwrite.New(db.PgW)
	provider := &fakeProvider{}
	mailer, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@example.com",
	}, provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	processor := NewProcessor(dbread.New(db.PgW), mailer)
	ctx := context.Background()

	customer, err := write.CreateCustomer(ctx, dbwrite.CreateCustomerParams{
		ID:           "cust-inviter",
		Email:        "inviter@example.com",
		DisplayName:  "Inviter",
		PasswordHash: "hash",
		PictureUri:   "",
	})
	if err != nil {
		t.Fatalf("CreateCustomer: %v", err)
	}
	org, err := write.CreateOrg(ctx, dbwrite.CreateOrgParams{
		ID:          "org-worker",
		DisplayName: "Worker Org",
	})
	if err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	inv, err := write.CreateOrgInvitation(ctx, dbwrite.CreateOrgInvitationParams{
		Email:     "invitee@example.com",
		ExpiresAt: postgres.NewTimestamptz(customer.CreateTime.Time.AddDate(0, 0, 7)),
		ID:        "invite-1",
		InviterID: postgres.NewOptionalText(customer.ID),
		OrgID:     org.ID,
		Role:      orgsv1.OrgRole_ORG_ROLE_MEMBER.String(),
		Token:     "invite-token",
	})
	if err != nil {
		t.Fatalf("CreateOrgInvitation: %v", err)
	}
	data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
		DispatchId: proto.String("dispatch-1"),
		OrgMemberInvite: emailworkerv1.OrgMemberInvitePayload_builder{
			Email:        proto.String(inv.Email),
			InvitationId: proto.String(inv.ID),
			Token:        proto.String("invite-token"),
		}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}

	if err := processor.ProcessMessage(ctx, data); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
	if len(provider.msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(provider.msgs))
	}
	if provider.msgs[0].IdempotencyKey != "dispatch-1" {
		t.Fatalf("unexpected org invite idempotency key: %q", provider.msgs[0].IdempotencyKey)
	}
	if !strings.Contains(provider.msgs[0].TextBody, "Inviter invited you to join Worker Org") {
		t.Fatalf("unexpected invite body: %q", provider.msgs[0].TextBody)
	}
	if !strings.Contains(provider.msgs[0].TextBody, "https://dashboard.example/magic-link?token=invite-token") {
		t.Fatalf("unexpected invite link: %q", provider.msgs[0].TextBody)
	}
}

// erasureNoticeSetup is an email processor over a database holding an org with an admin, a
// project and an erasure notice, and the provider it sends through.
type erasureNoticeSetup struct {
	db        *testutil.TestPostgres
	provider  *fakeProvider
	processor *Processor
	orgID     string
	adminID   string // its address is admin@example.com
	projectID string
	noticeID  string
}

func newErasureNoticeSetup(t *testing.T) *erasureNoticeSetup {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	s := &erasureNoticeSetup{
		db:        testutil.SetupPostgres(t),
		provider:  &fakeProvider{},
		orgID:     xid.New().String(),
		adminID:   xid.New().String(),
		projectID: xid.New().String(),
		noticeID:  xid.New().String(),
	}
	mailer, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@example.com",
	}, s.provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	s.processor = NewProcessor(dbread.New(s.db.PgW), mailer)
	if _, err := dbwrite.New(s.db.PgW).CreateOrg(t.Context(), dbwrite.CreateOrgParams{ID: s.orgID, DisplayName: "Erasure Org"}); err != nil {
		t.Fatalf("CreateOrg: %v", err)
	}
	s.exec(t, `insert into customers (id, email, display_name, password_hash, picture_uri)
		values ($1, 'admin@example.com', 'Admin', '', '')`, s.adminID)
	s.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, 'ORG_ROLE_ADMIN')", s.orgID, s.adminID)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Web shop')", s.projectID, s.orgID)
	s.exec(t, "insert into erasure_notices (id, org_id) values ($1, $2)", s.noticeID, s.orgID)
	return s
}

func (s *erasureNoticeSetup) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.db.PgW.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// job is an erasure_notice job for the setup's notice, to its admin.
func (s *erasureNoticeSetup) job(t *testing.T) []byte {
	t.Helper()
	data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
		DispatchId: proto.String(s.noticeID + ":" + s.adminID),
		ErasureNotice: emailworkerv1.ErasureNoticePayload_builder{
			CustomerId: proto.String(s.adminID),
			NoticeId:   proto.String(s.noticeID),
		}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	return data
}

// The mail names each request, never the person it erased, and lists 100 at most.
func TestProcessorErasureNoticeListsItsRequests(t *testing.T) {
	s := newErasureNoticeSetup(t)
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	ids := make([]string, 102)
	for n := range ids {
		ids[n] = fmt.Sprintf("req%017d", n)
		s.exec(t, `insert into compliance_requests
			(id, project_id, kind, external_id, status, requested_at, completed_at, notice_id)
			values ($1, $2, 'erase', $3, 'completed', $4, $5, $6)`,
			ids[n], s.projectID, fmt.Sprintf("person-%d@example.com", n), base, base.Add(time.Duration(n)*time.Minute), s.noticeID)
	}

	if err := s.processor.ProcessMessage(t.Context(), s.job(t)); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if len(s.provider.msgs) != 1 {
		t.Fatalf("sent %d messages, want 1", len(s.provider.msgs))
	}
	msg := s.provider.msgs[0]
	if msg.To != "admin@example.com" || msg.IdempotencyKey != s.noticeID+":"+s.adminID {
		t.Errorf("sent to %q keyed %q, want admin@example.com keyed by the dispatch id", msg.To, msg.IdempotencyKey)
	}
	if want := "102 erasures finished in Erasure Org"; msg.Subject != want {
		t.Errorf("subject %q, want %q", msg.Subject, want)
	}
	for name, body := range map[string]string{"text": msg.TextBody, "html": msg.HTMLBody} {
		for n, id := range ids {
			// The first 100 to complete.
			if got, want := strings.Contains(body, id), n < 100; got != want {
				t.Errorf("%s lists %s: %t, want %t", name, id, got, want)
			}
		}
		if !strings.Contains(body, "And 2 more.") || !strings.Contains(body, "Web shop") {
			t.Errorf("%s lacks the project or the count of more: %s", name, body)
		}
		if strings.Contains(body, "person-") {
			t.Errorf("%s names an erased person", name)
		}
	}
}

// A project purged while the mail loads takes its requests with it. The mail's count must come
// from the read that lists them, or it says "And 1 more" under a list that holds them all.
func TestProcessorErasureNoticeCountsWhatItLists(t *testing.T) {
	s := newErasureNoticeSetup(t)
	gone := xid.New().String()
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, 'Gone')", gone, s.orgID)
	for n, project := range []string{s.projectID, gone} {
		s.exec(t, `insert into compliance_requests
			(id, project_id, kind, external_id, status, requested_at, completed_at, notice_id)
			values ($1, $2, 'erase', $3, 'completed', now(), now(), $4)`,
			xid.New().String(), project, fmt.Sprintf("person-%d@example.com", n), s.noticeID)
	}
	job := s.job(t)

	// The purge holds projects from before the mail reads its requests' projects until it has
	// deleted one, so the mail's reads before that see both requests and the ones after see one.
	var wg sync.WaitGroup
	defer wg.Wait()
	purge, err := s.db.PgW.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = purge.Rollback(t.Context()) }()
	if _, err := purge.Exec(t.Context(), "lock table projects in access exclusive mode"); err != nil {
		t.Fatalf("lock projects: %v", err)
	}
	var processErr error
	returned := make(chan struct{})
	wg.Go(func() {
		defer close(returned)
		processErr = s.processor.ProcessMessage(t.Context(), job)
	})
	for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		select {
		case <-returned:
			t.Fatalf("the mail loaded before it waited on projects: %v", processErr)
		default:
		}
		if err := s.db.PgW.QueryRow(t.Context(), `select count(*) from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := purge.Exec(t.Context(), "delete from projects where id = $1", gone); err != nil {
		t.Fatalf("purge the project: %v", err)
	}
	if err := purge.Commit(t.Context()); err != nil {
		t.Fatalf("commit: %v", err)
	}
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the mail never loaded after the purge committed")
	}

	if processErr != nil {
		t.Fatalf("ProcessMessage: %v", processErr)
	}
	if len(s.provider.msgs) != 1 {
		t.Fatalf("sent %d messages, want 1", len(s.provider.msgs))
	}
	msg := s.provider.msgs[0]
	if want := "Erasure finished in Erasure Org"; msg.Subject != want {
		t.Errorf("subject %q, want %q", msg.Subject, want)
	}
	for name, body := range map[string]string{"text": msg.TextBody, "html": msg.HTMLBody} {
		if strings.Contains(body, " more.") {
			t.Errorf("%s counts more than it lists: %s", name, body)
		}
	}
}

// The notice mails its org's admins as they are when it sends: one removed or demoted since the
// pass published the job gets nothing.
func TestProcessorErasureNoticeSkipsACustomerNoLongerAdmin(t *testing.T) {
	for name, change := range map[string]string{
		"removed": "delete from org_members where org_id = $1 and customer_id = $2",
		"demoted": "update org_members set role = 'ORG_ROLE_MEMBER' where org_id = $1 and customer_id = $2",
	} {
		t.Run(name, func(t *testing.T) {
			s := newErasureNoticeSetup(t)
			s.exec(t, `insert into compliance_requests
				(id, project_id, kind, external_id, status, requested_at, completed_at, notice_id)
				values ($1, $2, 'erase', 'person@example.com', 'completed', now(), now(), $3)`,
				xid.New().String(), s.projectID, s.noticeID)
			s.exec(t, change, s.orgID, s.adminID)

			if err := s.processor.ProcessMessage(t.Context(), s.job(t)); err != nil {
				t.Fatalf("ProcessMessage: %v", err)
			}

			if len(s.provider.msgs) != 0 {
				t.Errorf("sent %d messages, want none", len(s.provider.msgs))
			}
		})
	}
}

// A notice whose requests all went with their projects sends nothing.
func TestProcessorErasureNoticeWithNoRequestsSendsNothing(t *testing.T) {
	s := newErasureNoticeSetup(t)

	if err := s.processor.ProcessMessage(t.Context(), s.job(t)); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}

	if len(s.provider.msgs) != 0 {
		t.Errorf("sent %d messages, want none", len(s.provider.msgs))
	}
}

// A job whose notice is gone is permanent, as one whose invitation is gone.
func TestProcessorErasureNoticeMissingIsPermanent(t *testing.T) {
	s := newErasureNoticeSetup(t)
	s.exec(t, "delete from erasure_notices where id = $1", s.noticeID)

	err := s.processor.ProcessMessage(t.Context(), s.job(t))

	if err == nil || !natsworker.IsPermanentError(err) {
		t.Errorf("ProcessMessage = %v, want a permanent error", err)
	}
	if len(s.provider.msgs) != 0 {
		t.Errorf("sent %d messages, want none", len(s.provider.msgs))
	}
}
