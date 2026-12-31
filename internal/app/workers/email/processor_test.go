package email

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/templates"
	"github.com/pug-sh/pug/internal/core/endpoints"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	orgsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/orgs/v1"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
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

// addLanguage adds a language that has only the emails' subjects.
func addLanguage(t *testing.T) {
	t.Helper()
	before := templates.Languages
	templates.Languages = append(slices.Clone(before),
		templates.Texts{Language: "qaa", SignInSubject: "qaa sign-in", InviteSubject: "qaa invite"})
	t.Cleanup(func() { templates.Languages = before })
}

func TestProcessorMagicLinkTakesTheJobsLanguage(t *testing.T) {
	addLanguage(t)
	provider := &fakeProvider{}
	mailer, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@example.com",
	}, provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	data, err := proto.Marshal(emailworkerv1.EmailJob_builder{
		DispatchId: proto.String("dispatch-1"),
		MagicLink: emailworkerv1.MagicLinkPayload_builder{
			Email:    proto.String("test@example.com"),
			Token:    proto.String("magic-token"),
			Language: proto.String("qaa"),
		}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if err := NewProcessor(nil, mailer).ProcessMessage(t.Context(), data); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
	if got := provider.msgs[0].Subject; got != "qaa sign-in" {
		t.Errorf("subject = %q, want the one in the job's language", got)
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
	job := emailworkerv1.EmailJob_builder{
		DispatchId: proto.String("dispatch-1"),
		OrgMemberInvite: emailworkerv1.OrgMemberInvitePayload_builder{
			Email:        proto.String(inv.Email),
			InvitationId: proto.String(inv.ID),
			Token:        proto.String("invite-token"),
		}.Build(),
	}.Build()
	data, err := proto.Marshal(job)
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

	if _, err := write.MarkCustomerEmailVerified(ctx, customer.ID); err != nil {
		t.Fatalf("MarkCustomerEmailVerified: %v", err)
	}
	if err := processor.ProcessMessage(ctx, data); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
	if want := "Inviter (inviter@example.com) invited you to join Worker Org"; !strings.Contains(provider.msgs[1].TextBody, want) {
		t.Errorf("the invite of someone who proved their address lacks %q: %q", want, provider.msgs[1].TextBody)
	}

	addLanguage(t)
	job.GetOrgMemberInvite().SetLanguage("qaa")
	if data, err = proto.Marshal(job); err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	if err := processor.ProcessMessage(ctx, data); err != nil {
		t.Fatalf("ProcessMessage: %v", err)
	}
	if got := provider.msgs[2].Subject; got != "qaa invite" {
		t.Errorf("subject = %q, want the one in the job's language", got)
	}
}

// newsJob is a job that tells somebody that a proxy has stopped.
func newsJob(change func(*emailworkerv1.EndpointNewsPayload)) *emailworkerv1.EmailJob {
	p := emailworkerv1.EndpointNewsPayload_builder{
		Email: proto.String("to@example.com"), ProjectId: proto.String("p1"), ProjectName: proto.String("Shop"),
		TimeZone: proto.String("Asia/Kolkata"), Address: proto.String("www.example.com/data"),
		News: emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED.Enum(), NewsTime: timestamppb.Now(),
		Problem: proto.String(string(endpoints.ProblemUnreachable)), StopTime: timestamppb.New(time.Date(2026, time.December, 30, 14, 2, 0, 0, time.UTC)),
	}.Build()
	change(p)
	return emailworkerv1.EmailJob_builder{DispatchId: proto.String("endp1-stopped-1-cust1"), EndpointNews: p}.Build()
}

func TestProcessorEndpointNews(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(*emailworkerv1.EndpointNewsPayload)
		says        string // "" when nothing is sent
		isPermanent bool
	}{
		"in the project's zone": {func(*emailworkerv1.EndpointNewsPayload) {}, "since Wed, Dec 30, 7:32 PM IST.", false},
		"in a zone that this server doesn't know": {
			func(p *emailworkerv1.EndpointNewsPayload) { p.SetTimeZone("Mars/Base") }, "since Wed, Dec 30, 2:02 PM UTC.", false,
		},
		"after most of a day": {
			func(p *emailworkerv1.EndpointNewsPayload) {
				p.SetNewsTime(timestamppb.New(time.Now().Add(-23 * time.Hour)))
			}, "Wed, Dec 30", false,
		},
		"after a day": {func(p *emailworkerv1.EndpointNewsPayload) {
			p.SetNewsTime(timestamppb.New(time.Now().Add(-25 * time.Hour)))
		}, "", false},
		"of a kind that this server doesn't know": {
			func(p *emailworkerv1.EndpointNewsPayload) { p.SetNews(emailworkerv1.EndpointNews(99)) }, "", true,
		},
		"without the time": {func(p *emailworkerv1.EndpointNewsPayload) { p.ClearStopTime() }, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			provider := &fakeProvider{}
			mailer, err := coreemail.NewService(coreemail.Config{DashboardBaseURL: "https://dashboard.example", From: "noreply@example.com"}, provider)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			data, err := proto.Marshal(newsJob(tc.change))
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			if err := NewProcessor(nil, mailer).ProcessMessage(t.Context(), data); natsworker.IsPermanentError(err) != tc.isPermanent || (err != nil) != tc.isPermanent {
				t.Fatalf("ProcessMessage: %v, want a permanent error: %t", err, tc.isPermanent)
			}
			if tc.says == "" {
				if len(provider.msgs) > 0 {
					t.Errorf("sent %q, want nothing", provider.msgs[0].TextBody)
				}
				return
			}
			if len(provider.msgs) != 1 || !strings.Contains(provider.msgs[0].TextBody, tc.says) || provider.msgs[0].IdempotencyKey != "endp1-stopped-1-cust1" {
				t.Errorf("sent %+v, want one email that says %q", provider.msgs, tc.says)
			}
		})
	}
}

// The email knows a problem by its name in the table, since its package can't import this one.
func TestEndpointNewsHasWordsForEveryProblem(t *testing.T) {
	said := map[string]endpoints.Problem{}
	for _, problem := range []endpoints.Problem{
		"a problem that nobody knows", endpoints.ProblemUnreachable, endpoints.ProblemRefused, endpoints.ProblemOtherAnswer, endpoints.ProblemOtherPug, endpoints.ProblemNoVisitor,
	} {
		job := newsJob(func(p *emailworkerv1.EndpointNewsPayload) { p.SetProblem(string(problem)) })
		says := coreemail.NewEndpointNews(job.GetEndpointNews(), time.UTC, "https://dashboard.example").Paragraphs[0]
		if other, isTaken := said[says]; isTaken {
			t.Errorf("%q is told as %q: %s", problem, other, says)
		}
		said[says] = problem
	}
}
