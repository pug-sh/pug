package email_test

import (
	"context"
	"errors"
	"html"
	"regexp"
	"strings"
	"testing"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
)

type captureProvider struct {
	got coreemail.Message
	err error
}

func (p *captureProvider) Send(_ context.Context, msg coreemail.Message) error {
	p.got = msg
	return p.err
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

	if err := svc.SendMagicLink(context.Background(), "to@example.com", "tok", "", "key-2"); err != nil {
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
	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", "", "tok", "", "key-3"); err != nil {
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
	if err := svc.SendMagicLink(context.Background(), "user@example.com", "tok123", "", "magic_link:tok123"); err != nil {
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

	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Ac\r\nme", "Al\r\nice", "tok", "", "k1"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Alice invited you to join Acme"; cap.got.Subject != want {
		t.Fatalf("with-inviter subject = %q, want %q", cap.got.Subject, want)
	}

	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", "", "tok", "", "k2"); err != nil {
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
			return svc.SendMagicLink(ctx, "to@example.com", "tok", "", "key-1")
		},
		"invite": func(ctx context.Context, svc *coreemail.Service) error {
			return svc.SendOrgMemberInvite(ctx, "to@example.com", "Acme", "Alice", "tok", "", "key-2")
		},
	}
	notes := map[string]string{
		"magic link": "You received this because a sign-in was requested for this address.",
		"invite":     "This invitation expires in 7 days.",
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
			if want := notes[name]; !strings.Contains(cap.got.HTMLBody, want) {
				t.Errorf("HTML body lacks %q: %s", want, cap.got.HTMLBody)
			}
			for part, body := range map[string]string{"HTML": cap.got.HTMLBody, "text": cap.got.TextBody} {
				if strings.Contains(strings.ToLower(body), "unsubscribe") {
					t.Errorf("%s body offers an unsubscribe: %s", part, body)
				}
			}
		})
	}
}

func TestSendTrafficGap(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name          string
		first, second int64
		last          time.Time
		subject, lead string
		lastVisitor   string
	}{
		{"some left", 3, 1, time.Date(2026, 12, 23, 9, 30, 0, 0, kolkata),
			"Visitors to Acme Web are down 96%", "3 visitors one day, 1 the next. Usually about 60 a day.",
			"Wed, Dec 23, around 9:30 AM IST"},
		{"none left", 0, 0, time.Date(2026, 12, 21, 18, 0, 0, 0, kolkata),
			"No visitors to Acme Web for two days", "Usually about 60 a day.",
			"Mon, Dec 21, around 6:00 PM IST"},
		{"a note from before pug kept the last visitor", 3, 0, time.Time{},
			"Visitors to Acme Web are down 97%", "3 visitors one day, none the next. Usually about 60 a day.",
			""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureProvider{}
			svc, err := coreemail.NewService(coreemail.Config{
				DashboardBaseURL: "https://dashboard.example",
				From:             "alerts@operator.com",
				ReplyTo:          "reply@operator.com",
			}, cap)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			err = svc.SendTrafficGap(context.Background(), "to@example.com", coreemail.TrafficGapAlert{
				ProjectName:              "Acme Web",
				UsualDailyVisitorCount:   60,
				FirstWindowVisitorCount:  tc.first,
				SecondWindowVisitorCount: tc.second,
				LastVisitorTime:          tc.last,
				ChartURL:                 "https://dashboard.example/p/p1/overview?gr=3&note=n1",
				UnsubscribeURL:           "https://api.example/alerts/unsubscribe?token=tok",
			}, "key-1")
			if err != nil {
				t.Fatalf("SendTrafficGap: %v", err)
			}

			got := cap.got
			if got.To != "to@example.com" || got.From != "alerts@operator.com" || got.ReplyTo != "reply@operator.com" || got.IdempotencyKey != "key-1" {
				t.Errorf("sent to %q from %q, reply to %q, with key %q", got.To, got.From, got.ReplyTo, got.IdempotencyKey)
			}
			if got.Subject != tc.subject {
				t.Errorf("Subject = %q, want %q", got.Subject, tc.subject)
			}
			if want := "https://api.example/alerts/unsubscribe?token=tok"; got.UnsubscribeURL != want {
				t.Errorf("UnsubscribeURL = %q, want %q", got.UnsubscribeURL, want)
			}
			for _, want := range []string{
				`<title>` + regexp.QuoteMeta(tc.subject) + `</title>`,
				`<span [^>]*>` + regexp.QuoteMeta(tc.lead) + `</span>`, // the preview an inbox shows
				`<h1 [^>]*>` + regexp.QuoteMeta(tc.subject) + `</h1>`,
				`<p [^>]*>` + regexp.QuoteMeta(tc.lead) + `</p>`,
				`<a [^>]*href="https://dashboard\.example/p/p1/overview\?gr=3&amp;note=n1"[^>]*>Open the chart</a>`,
				`<a [^>]*href="https://docs\.pug\.sh/sdks/"[^>]*>Check your setup with the install guide</a>`,
				`You get alerts for Acme Web\. <a [^>]*href="https://api\.example/alerts/unsubscribe\?token=tok"[^>]*>Unsubscribe</a>`,
			} {
				if !regexp.MustCompile(want).MatchString(got.HTMLBody) {
					t.Errorf("HTML body doesn't match %s: %s", want, got.HTMLBody)
				}
			}
			// A mail app makes a link of a URL alone on its line.
			for _, want := range []string{
				tc.subject + "\n\n" + tc.lead + "\n\n",
				"Open the chart:\n\nhttps://dashboard.example/p/p1/overview?gr=3&note=n1\n",
				"Check your setup with the install guide:\n\nhttps://docs.pug.sh/sdks/\n",
				"You get alerts for Acme Web. Unsubscribe:\n\nhttps://api.example/alerts/unsubscribe?token=tok\n",
			} {
				if !strings.Contains(got.TextBody, want) {
					t.Errorf("text body lacks %q: %s", want, got.TextBody)
				}
			}
			for part, body := range map[string]string{"HTML": html.UnescapeString(got.HTMLBody), "text": got.TextBody} {
				for _, want := range []string{
					"A new version of your site or app may have left Pug out.",
					"The API key it uses may have been deleted.",
					"The site or app itself may be down.",
					"If a campaign or launch just ended, this is normal and there's nothing to do.",
				} {
					if !strings.Contains(body, want) {
						t.Errorf("%s body lacks %q: %s", part, want, body)
					}
				}
				if tc.lastVisitor == "" && strings.Contains(body, "Last visitor") {
					t.Errorf("%s body has a last visitor the note doesn't know: %s", part, body)
				}
				if !strings.Contains(body, tc.lastVisitor) {
					t.Errorf("%s body lacks %q: %s", part, tc.lastVisitor, body)
				}
			}
		})
	}
}

// Anyone who can rename a project picks what this email says to the others.
func TestSendTrafficGapHostileName(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "alerts@operator.com",
	}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	err = svc.SendTrafficGap(context.Background(), "to@example.com", coreemail.TrafficGapAlert{
		ProjectName:            "A\r\nBcc: x <b>" + strings.Repeat("y", 150),
		UsualDailyVisitorCount: 60,
		ChartURL:               "https://dashboard.example/p/p1/overview",
		UnsubscribeURL:         "https://api.example/alerts/unsubscribe?token=tok",
	}, "key-1")
	if err != nil {
		t.Fatalf("SendTrafficGap: %v", err)
	}
	subject := cap.got.Subject
	if strings.ContainsAny(subject, "\r\n") {
		t.Errorf("Subject %q has a line break", subject)
	}
	if len(subject) > 160 {
		t.Errorf("Subject is %d bytes, want at most 160", len(subject))
	}
	if !strings.HasPrefix(subject, "No visitors to ABcc: x <b>yyy") || !strings.HasSuffix(subject, "yyy for two days") {
		t.Errorf("Subject = %q, want the name shortened and the rest kept", subject)
	}
	if strings.Contains(cap.got.HTMLBody, "<b>") {
		t.Errorf("HTML body has the name's markup: %s", cap.got.HTMLBody)
	}
	if strings.Contains(cap.got.TextBody, "\nBcc:") {
		t.Errorf("text body has the name's line break: %s", cap.got.TextBody)
	}
}

// The alerts pass picks sent, retry or failed from this error.
func TestSendTrafficGapReturnsTheSendError(t *testing.T) {
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "alerts@operator.com",
	}, &captureProvider{err: coreemail.NewPermanentError(errors.New("blocked"))})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	err = svc.SendTrafficGap(context.Background(), "to@example.com", coreemail.TrafficGapAlert{
		ProjectName:    "Acme Web",
		UnsubscribeURL: "https://api.example/alerts/unsubscribe?token=tok",
	}, "key-1")
	if !coreemail.IsPermanentError(err) {
		t.Fatalf("SendTrafficGap error = %v, want the provider's permanent error", err)
	}
}

// Everyone can unsubscribe from an alert, so one without a link must not go out.
// The link comes from a setting, so the send can work once that is fixed.
func TestSendTrafficGapNeedsAnUnsubscribeLink(t *testing.T) {
	cases := []struct {
		name, link string
		sent       bool
	}{
		{"https", "https://api.example/alerts/unsubscribe?token=tok", true},
		{"http, as in development", "http://localhost:3000/alerts/unsubscribe?token=tok", true},
		{"none", "", false},
		{"only a path", "/alerts/unsubscribe?token=tok", false},
		{"no scheme", "api.example/alerts/unsubscribe?token=tok", false},
		{"no host", "https:///alerts/unsubscribe?token=tok", false},
		{"only a port", "https://:443/alerts/unsubscribe?token=tok", false},
		{"an email address", "mailto:alerts@operator.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureProvider{}
			svc, err := coreemail.NewService(coreemail.Config{
				DashboardBaseURL: "https://dashboard.example",
				From:             "alerts@operator.com",
			}, cap)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			err = svc.SendTrafficGap(context.Background(), "to@example.com",
				coreemail.TrafficGapAlert{ProjectName: "Acme Web", UnsubscribeURL: tc.link}, "key-1")
			if sent := cap.got.To != ""; sent != tc.sent {
				t.Errorf("sent = %t, want %t", sent, tc.sent)
			}
			if tc.sent {
				if err != nil {
					t.Errorf("SendTrafficGap: %v", err)
				}
				return
			}
			if err == nil || coreemail.IsPermanentError(err) {
				t.Fatalf("SendTrafficGap error = %v, want one that isn't permanent", err)
			}
			if strings.Contains(err.Error(), "token=tok") {
				t.Errorf("error %q holds the link's token", err)
			}
		})
	}
}
