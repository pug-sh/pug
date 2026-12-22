package email_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	coreemail "github.com/pug-sh/pug/internal/core/email"
)

type captureProvider struct {
	got coreemail.Message
}

func (p *captureProvider) Send(_ context.Context, msg coreemail.Message) error {
	p.got = msg
	return nil
}

func TestServiceSendsFromOperator(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
		ReplyTo:          "reply@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if err := svc.SendMagicLink(context.Background(), "to@example.com", "tok", "key-2"); err != nil {
		t.Fatalf("SendMagicLink: %v", err)
	}
	if cap.got.From != "noreply@operator.com" {
		t.Fatalf("expected operator From, got %q", cap.got.From)
	}
	if cap.got.ReplyTo != "reply@operator.com" {
		t.Fatalf("expected operator ReplyTo, got %q", cap.got.ReplyTo)
	}
}

func TestSendOrgMemberInvite(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", "", "tok", "key-3"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if cap.got.From != "noreply@operator.com" {
		t.Fatalf("expected operator From, got %q", cap.got.From)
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
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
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

func TestServiceInviteSubjectReflectsInviter(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "noreply@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", "Alice", "tok", "k1"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Alice invited you to join Acme"; cap.got.Subject != want {
		t.Fatalf("with-inviter subject = %q, want %q", cap.got.Subject, want)
	}

	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", "", "tok", "k2"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Invitation to join Acme"; cap.got.Subject != want {
		t.Fatalf("no-inviter subject = %q, want %q", cap.got.Subject, want)
	}
}

// A sign-in link or an invite is how its reader gets into pug, so no
// unsubscribe may ever stop one.
func TestAccountEmailNeverUnsubscribes(t *testing.T) {
	sends := map[string]func(context.Context, *coreemail.Service) error{
		"magic link": func(ctx context.Context, svc *coreemail.Service) error {
			return svc.SendMagicLink(ctx, "to@example.com", "tok", "key-1")
		},
		"invite": func(ctx context.Context, svc *coreemail.Service) error {
			return svc.SendOrgMemberInvite(ctx, "to@example.com", "Acme", "Alice", "tok", "key-2")
		},
	}
	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			cap := &captureProvider{}
			svc, err := coreemail.NewService(coreemail.Config{
				DashboardBaseURL: "https://dashboard.example",
				From:             "noreply@operator.com",
			}, cap)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			if err := send(context.Background(), svc); err != nil {
				t.Fatalf("send: %v", err)
			}
			if cap.got.UnsubscribeURL != "" {
				t.Fatalf("UnsubscribeURL = %q, want none", cap.got.UnsubscribeURL)
			}
		})
	}
}
