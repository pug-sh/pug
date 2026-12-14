package email_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
)

type captureProvider struct {
	got coreemail.Message
}

func (p *captureProvider) Send(_ context.Context, msg coreemail.Message) error {
	p.got = msg
	return nil
}

type staticResolver struct {
	provider  coreemail.Provider
	from      coreemail.ResolvedFrom
	gotTenant *string
}

func (r *staticResolver) Resolve(_ context.Context, tenantID *string) (coreemail.Provider, coreemail.ResolvedFrom, error) {
	if tenantID != nil {
		t := *tenantID
		r.gotTenant = &t
	}
	return r.provider, r.from, nil
}

func TestServiceUsesResolverFromOverride(t *testing.T) {
	cap := &captureProvider{}
	resolver := &staticResolver{provider: cap, from: coreemail.ResolvedFrom{From: "tenant@example.com", ReplyTo: "support@example.com"}}
	svc, err := coreemail.NewServiceWithResolver(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, resolver)
	if err != nil {
		t.Fatalf("NewServiceWithResolver: %v", err)
	}

	orgID := "org-abc"
	if err := svc.SendOrgMemberInvite(context.Background(), orgID, "to@example.com", "Acme", "Alice", "tok", "key-1"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if cap.got.From != "tenant@example.com" {
		t.Fatalf("expected From override, got %q", cap.got.From)
	}
	if cap.got.ReplyTo != "support@example.com" {
		t.Fatalf("expected ReplyTo override, got %q", cap.got.ReplyTo)
	}
	if resolver.gotTenant == nil || *resolver.gotTenant != orgID {
		t.Fatalf("expected resolver called with org %q, got %v", orgID, resolver.gotTenant)
	}
}

func TestServicePlatformEmailPassesNilTenant(t *testing.T) {
	cap := &captureProvider{}
	resolver := &staticResolver{provider: cap, from: coreemail.ResolvedFrom{}}
	svc, err := coreemail.NewServiceWithResolver(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
		ReplyTo:          "reply@operator.com",
	}, resolver)
	if err != nil {
		t.Fatalf("NewServiceWithResolver: %v", err)
	}

	if err := svc.SendMagicLink(context.Background(), "to@example.com", "tok", "key-2"); err != nil {
		t.Fatalf("SendMagicLink: %v", err)
	}
	if resolver.gotTenant != nil {
		t.Fatalf("expected nil tenant for platform email, got %q", *resolver.gotTenant)
	}
	if cap.got.From != "noreply@operator.com" {
		t.Fatalf("expected operator From, got %q", cap.got.From)
	}
	if cap.got.ReplyTo != "reply@operator.com" {
		t.Fatalf("expected operator ReplyTo, got %q", cap.got.ReplyTo)
	}
}

func TestServiceLegacyNewServiceUsesOperatorOnly(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.SendOrgMemberInvite(context.Background(), "org-x", "to@example.com", "Acme", "", "tok", "key-3"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if cap.got.From != "noreply@operator.com" {
		t.Fatalf("expected operator From via legacy wrapper, got %q", cap.got.From)
	}
	if !strings.Contains(cap.got.TextBody, "Acme") {
		t.Fatalf("expected org name in body, got %q", cap.got.TextBody)
	}
	if errors.Unwrap(coreemail.NewPermanentError(errors.New("x"))) == nil {
		t.Fatal("smoke: PermanentError unwrap broken")
	}
}

func TestSendMagicLink(t *testing.T) {
	cap := &captureProvider{}
	resolver := &staticResolver{provider: cap, from: coreemail.ResolvedFrom{}}
	svc, err := coreemail.NewServiceWithResolver(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, resolver)
	if err != nil {
		t.Fatalf("NewServiceWithResolver: %v", err)
	}
	if err := svc.SendMagicLink(context.Background(), "user@example.com", "tok123", "magic_link:tok123"); err != nil {
		t.Fatalf("SendMagicLink: %v", err)
	}
	if cap.got.To != "user@example.com" {
		t.Fatalf("To = %q", cap.got.To)
	}
	if !strings.Contains(cap.got.TextBody, "/magic-link?token=tok123") {
		t.Fatalf("TextBody missing magic link: %q", cap.got.TextBody)
	}
}

func TestServiceSendTestUsesOrgIDWhenProvided(t *testing.T) {
	cap := &captureProvider{}
	resolver := &staticResolver{provider: cap, from: coreemail.ResolvedFrom{From: "tenant@example.com"}}
	svc, err := coreemail.NewServiceWithResolver(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, resolver)
	if err != nil {
		t.Fatalf("NewServiceWithResolver: %v", err)
	}

	if err := svc.SendTest(context.Background(), "org-y", "qa@example.com", "test-key"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if resolver.gotTenant == nil || *resolver.gotTenant != "org-y" {
		t.Fatalf("expected resolver called with org-y, got %v", resolver.gotTenant)
	}
	if cap.got.To != "qa@example.com" {
		t.Fatalf("To: got %q", cap.got.To)
	}
	if cap.got.From != "tenant@example.com" {
		t.Fatalf("From override should apply, got %q", cap.got.From)
	}
}

func TestServiceInviteSubjectReflectsInviter(t *testing.T) {
	cap := &captureProvider{}
	resolver := &staticResolver{provider: cap, from: coreemail.ResolvedFrom{}}
	svc, err := coreemail.NewServiceWithResolver(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, resolver)
	if err != nil {
		t.Fatalf("NewServiceWithResolver: %v", err)
	}

	if err := svc.SendOrgMemberInvite(context.Background(), "org-1", "to@example.com", "Acme", "Alice", "tok", "k1"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Alice invited you to join Acme"; cap.got.Subject != want {
		t.Fatalf("with-inviter subject = %q, want %q", cap.got.Subject, want)
	}

	if err := svc.SendOrgMemberInvite(context.Background(), "org-1", "to@example.com", "Acme", "", "tok", "k2"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Invitation to join Acme"; cap.got.Subject != want {
		t.Fatalf("no-inviter subject = %q, want %q", cap.got.Subject, want)
	}
}

func TestServiceErasureNoticeSubjectCountsRequests(t *testing.T) {
	cap := &captureProvider{}
	resolver := &staticResolver{provider: cap, from: coreemail.ResolvedFrom{}}
	svc, err := coreemail.NewServiceWithResolver(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, resolver)
	if err != nil {
		t.Fatalf("NewServiceWithResolver: %v", err)
	}
	row := coreemail.ErasureNoticeRow{RequestID: "r1", ProjectName: "Web", RequestedAt: time.Now(), CompletedAt: time.Now()}

	if err := svc.SendErasureNotice(context.Background(), "org-1", "admin@example.com", "Acme",
		[]coreemail.ErasureNoticeRow{row}, 0, "notice-1:admin-1"); err != nil {
		t.Fatalf("SendErasureNotice: %v", err)
	}
	if want := "Erasure finished in Acme"; cap.got.Subject != want {
		t.Errorf("one-request subject = %q, want %q", cap.got.Subject, want)
	}
	if cap.got.To != "admin@example.com" || cap.got.IdempotencyKey != "notice-1:admin-1" {
		t.Errorf("sent to %q keyed %q, want admin@example.com keyed notice-1:admin-1", cap.got.To, cap.got.IdempotencyKey)
	}
	if resolver.gotTenant == nil || *resolver.gotTenant != "org-1" {
		t.Errorf("resolved provider for tenant %v, want org-1", resolver.gotTenant)
	}

	if err := svc.SendErasureNotice(context.Background(), "org-1", "admin@example.com", "Acme",
		[]coreemail.ErasureNoticeRow{row, row}, 3, "notice-2:admin-1"); err != nil {
		t.Fatalf("SendErasureNotice: %v", err)
	}
	if want := "5 erasures finished in Acme"; cap.got.Subject != want {
		t.Errorf("five-request subject = %q, want %q", cap.got.Subject, want)
	}

	// One request listed, two more not: the subject counts all three.
	if err := svc.SendErasureNotice(context.Background(), "org-1", "admin@example.com", "Acme",
		[]coreemail.ErasureNoticeRow{row}, 2, "notice-3:admin-1"); err != nil {
		t.Fatalf("SendErasureNotice: %v", err)
	}
	if want := "3 erasures finished in Acme"; cap.got.Subject != want {
		t.Errorf("three-request subject = %q, want %q", cap.got.Subject, want)
	}
}

// Project names are set by people, so line breaks in one never reach a body: in the plaintext
// twin they would start a line the mail never wrote.
func TestServiceErasureNoticeSanitizesProjectNames(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	row := coreemail.ErasureNoticeRow{RequestID: "r1", ProjectName: "Web\r\nAnd 9 more.", RequestedAt: time.Now(), CompletedAt: time.Now()}

	if err := svc.SendErasureNotice(context.Background(), "org-1", "admin@example.com", "Acme",
		[]coreemail.ErasureNoticeRow{row}, 0, "notice-1:admin-1"); err != nil {
		t.Fatalf("SendErasureNotice: %v", err)
	}

	if !strings.Contains(cap.got.TextBody, "WebAnd 9 more.") || strings.Contains(cap.got.TextBody, "\nAnd 9 more.") {
		t.Errorf("project name not sanitized in the text body: %q", cap.got.TextBody)
	}
}
