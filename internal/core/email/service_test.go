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
	"github.com/pug-sh/pug/internal/core/email/templates"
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
	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", coreemail.Inviter{}, "tok", "", "key-3"); err != nil {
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

	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Ac\r\nme", coreemail.Inviter{Name: "Al\r\nice"}, "tok", "", "k1"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Alice invited you to join Acme"; cap.got.Subject != want {
		t.Fatalf("with-inviter subject = %q, want %q", cap.got.Subject, want)
	}

	if err := svc.SendOrgMemberInvite(context.Background(), "to@example.com", "Acme", coreemail.Inviter{}, "tok", "", "k2"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	if want := "Invitation to join Acme"; cap.got.Subject != want {
		t.Fatalf("no-inviter subject = %q, want %q", cap.got.Subject, want)
	}
}

// A sign-in link or an invite is how its reader gets into pug, so no
// unsubscribe may ever stop one.
// A cut address would name somebody else, and on a phone a long one must wrap.
func TestServiceInviteKeepsTheWholeAddress(t *testing.T) {
	cap := &captureProvider{}
	svc, err := coreemail.NewService(coreemail.Config{DashboardBaseURL: "https://dashboard.example", From: "noreply@operator.com"}, cap)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	address := strings.Repeat("a", 150) + "@example.com"
	if err := svc.SendOrgMemberInvite(t.Context(), "to@example.com", "Acme", coreemail.Inviter{Name: "Alice", Email: address}, "tok", "", "k1"); err != nil {
		t.Fatalf("SendOrgMemberInvite: %v", err)
	}
	want := "Alice (" + address + ") invited you to join Acme on Pug."
	if !strings.Contains(cap.got.TextBody, want) {
		t.Errorf("the plain text lacks %q: %s", want, cap.got.TextBody)
	}
	if wraps := regexp.MustCompile(`<p [^>]*word-break: ?break-word[^>]*>` + regexp.QuoteMeta(want)); !wraps.MatchString(cap.got.HTMLBody) {
		t.Errorf("no paragraph that breaks long words says %q: %s", want, cap.got.HTMLBody)
	}
}

func TestAccountEmailNeverUnsubscribes(t *testing.T) {
	sends := map[string]func(context.Context, *coreemail.Service) error{
		"magic link": func(ctx context.Context, svc *coreemail.Service) error {
			return svc.SendMagicLink(ctx, "to@example.com", "tok", "", "key-1")
		},
		"invite": func(ctx context.Context, svc *coreemail.Service) error {
			return svc.SendOrgMemberInvite(ctx, "to@example.com", "Acme", coreemail.Inviter{Name: "Alice"}, "tok", "", "key-2")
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
				`You get an email when visitors to Acme Web fall far below usual\. <a [^>]*href="https://api\.example/alerts/unsubscribe\?token=tok"[^>]*>Unsubscribe</a>`,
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
				"You get an email when visitors to Acme Web fall far below usual. Unsubscribe:\n\nhttps://api.example/alerts/unsubscribe?token=tok\n",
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
		// Anyone can send events with a version of their own making.
		ReleaseName:    "B\r\nCc: x <b>" + strings.Repeat("z", 150),
		ReleaseTime:    time.Date(2026, 12, 19, 14, 20, 0, 0, time.UTC),
		ChartURL:       "https://dashboard.example/p/p1/overview",
		UnsubscribeURL: "https://api.example/alerts/unsubscribe?token=tok",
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
		t.Errorf("HTML body has a name's markup: %s", cap.got.HTMLBody)
	}
	if strings.Contains(cap.got.TextBody, "\nBcc:") || strings.Contains(cap.got.TextBody, "\nCc:") {
		t.Errorf("text body has a name's line break: %s", cap.got.TextBody)
	}
	if n := strings.Count(cap.got.TextBody, "z"); n > 120 {
		t.Errorf("text body has %d characters of the version, want at most 120", n)
	}
}

func newAlertService(t *testing.T, provider coreemail.Provider) *coreemail.Service {
	t.Helper()
	svc, err := coreemail.NewService(coreemail.Config{
		DashboardBaseURL: "https://dashboard.example",
		From:             "alerts@operator.com",
		ReplyTo:          "reply@operator.com",
	}, provider)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestSendTrafficSource(t *testing.T) {
	cap := &captureProvider{}
	if err := newAlertService(t, cap).SendTrafficSource(t.Context(), "to@example.com", sourceAlert, "key-1"); err != nil {
		t.Fatalf("SendTrafficSource: %v", err)
	}
	got := cap.got
	if got.To != "to@example.com" || got.From != "alerts@operator.com" || got.ReplyTo != "reply@operator.com" || got.IdempotencyKey != "key-1" {
		t.Errorf("sent to %q from %q, reply to %q, with key %q", got.To, got.From, got.ReplyTo, got.IdempotencyKey)
	}
	if want := "news.ycombinator.com is sending visitors to Acme Web"; got.Subject != want {
		t.Errorf("Subject = %q, want %q", got.Subject, want)
	}
	if got.UnsubscribeURL != sourceAlert.UnsubscribeURL {
		t.Errorf("UnsubscribeURL = %q, want %q", got.UnsubscribeURL, sourceAlert.UnsubscribeURL)
	}
	const chart = `<a [^>]*href="https://dashboard\.example/p/p1/overview\?gr=2&amp;note=n1"[^>]*>`
	const number = `\s*</td>\s*<td [^>]*>`
	for _, want := range []string{
		`<title>news\.ycombinator\.com is sending visitors to Acme Web</title>`,
		`<span [^>]*>27 in 2 hours\. Usually none\.</span>`,                                               // the preview an inbox shows
		`<h1 [^>]*>\s*27 visitors from ` + chart + `news\.ycombinator\.com</a> in\x{a0}2\x{a0}hours</h1>`, // never "in 2" at a line's end
		`<p [^>]*>On Acme Web, since 2:00 PM UTC\. Usually it sends none\.</p>`,
		`So far</td>`,
		`Landed on ` + chart + `/launch</a>` + number + `20 of 27</td>`,
		`Sign up` + number + `3 of 27</td>`,
		chart + `Open the chart</a>`,
		`You get an email when a source sends Acme Web far more visitors than usual\. <a [^>]*href="https://api\.example/alerts/unsubscribe\?token=tok"[^>]*>Unsubscribe</a>`,
	} {
		if !regexp.MustCompile(want).MatchString(got.HTMLBody) {
			t.Errorf("HTML body doesn't match %s: %s", want, got.HTMLBody)
		}
	}
	if want := `27 visitors from news.ycombinator.com in 2 hours

On Acme Web, since 2:00 PM UTC. Usually it sends none.

Visitors every half hour, 10:05 AM to 4:05 PM:

- news.ycombinator.com: 0, 0, 0, 0, 0, 0, 0, 1, 5, 6, 8, 9
- everyone else: 1, 2, 1, 2, 3, 0, 2, 2, 1, 2, 3, 2

So far:

- Landed on /launch: 20 of 27
- Sign up: 3 of 27

While it lasts:

- Find the post or link that sent them, and answer questions there.
- Open the page they land on and check that it works.
- Make the next step easy to find, such as signing up.

Open the chart:

https://dashboard.example/p/p1/overview?gr=2&note=n1

You get an email when a source sends Acme Web far more visitors than usual. Unsubscribe:

https://api.example/alerts/unsubscribe?token=tok
`; got.TextBody != want {
		t.Errorf("text body = %s\nwant %s", got.TextBody, want)
	}
	for _, step := range templates.SourceSteps {
		if !strings.Contains(got.HTMLBody, ">"+step+"</li>") {
			t.Errorf("HTML body lacks the step %q: %s", step, got.HTMLBody)
		}
	}
}

// A note from before pug kept the chart has none to draw. When some surges are first noted, no page has enough visitors to
// be named, and nobody has gone on to do anything.
func TestSendTrafficSourceWithoutItsParts(t *testing.T) {
	cap := &captureProvider{}
	a := sourceAlert
	a.Chart, a.LandingPath, a.LandingVisitorCount, a.Goals = coreemail.SourceChart{}, "", 0, nil
	if err := newAlertService(t, cap).SendTrafficSource(t.Context(), "to@example.com", a, "key-1"); err != nil {
		t.Fatalf("SendTrafficSource: %v", err)
	}
	for part, body := range map[string]string{"HTML": cap.got.HTMLBody, "text": cap.got.TextBody} {
		for _, left := range []string{"Visitors every", "everyone else", "So far", "anded on"} {
			if strings.Contains(body, left) {
				t.Errorf("%s body has %q: %s", part, left, body)
			}
		}
	}
}

// Anyone can send a project events from any domain and path, so neither may add
// markup or a link, nor a mail app make one of them.
func TestSendTrafficSourceHostileNames(t *testing.T) {
	cap := &captureProvider{}
	a := sourceAlert
	a.Domain = strings.Repeat("a.", 120) + "evil.example"
	a.LandingPath = "/<script>x</script>https://evil.example/pay"
	a.ProjectName = "Acme\r\nBcc: x"
	a.Goals = []coreemail.GoalCount{{Name: "Sign up\r\nBcc: x", VisitorCount: 3}}
	if err := newAlertService(t, cap).SendTrafficSource(t.Context(), "to@example.com", a, "key-1"); err != nil {
		t.Fatalf("SendTrafficSource: %v", err)
	}
	got := cap.got
	if strings.Contains(got.HTMLBody, "<script>") || strings.ContainsAny(got.Subject, "\r\n") || len(got.Subject) > 200 {
		t.Errorf("hostile names got through: %q %s", got.Subject, got.HTMLBody)
	}
	if strings.Contains(got.TextBody, "\nBcc:") {
		t.Errorf("text body has the name's line break: %s", got.TextBody)
	}
	links := regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(got.HTMLBody, -1)
	if len(links) == 0 {
		t.Fatalf("no links: %s", got.HTMLBody)
	}
	for _, m := range links {
		if link := html.UnescapeString(m[1]); link != a.ChartURL && link != a.UnsubscribeURL {
			t.Errorf("the email links to %s", link)
		}
	}
	// The title is no part of what a mail app shows.
	bare := regexp.MustCompile(`(?s)<title>.*?</title>|<a [^>]*>.*?</a>`).ReplaceAllString(got.HTMLBody, "")
	for _, name := range []string{a.Domain[:120], html.EscapeString(a.LandingPath)} {
		if !strings.Contains(got.HTMLBody, ">"+name+"</a>") || strings.Contains(bare, name) {
			t.Errorf("%q isn't always inside a link to the chart, so a mail app may make its own: %s", name, got.HTMLBody)
		}
	}
	if name := a.Goals[0].Name; name != "Sign up\r\nBcc: x" {
		t.Errorf("sending changed the caller's goal to %q", name)
	}
}

// alertSends sends each kind of alert with an unsubscribe link.
var alertSends = map[string]func(ctx context.Context, svc *coreemail.Service, unsubscribeURL string) error{
	"traffic gap": func(ctx context.Context, svc *coreemail.Service, unsubscribeURL string) error {
		a := gapAlert
		a.UnsubscribeURL = unsubscribeURL
		return svc.SendTrafficGap(ctx, "to@example.com", a, "key-1")
	},
	"traffic source": func(ctx context.Context, svc *coreemail.Service, unsubscribeURL string) error {
		a := sourceAlert
		a.UnsubscribeURL = unsubscribeURL
		return svc.SendTrafficSource(ctx, "to@example.com", a, "key-1")
	},
	"week summary": func(ctx context.Context, svc *coreemail.Service, unsubscribeURL string) error {
		a := newWeek(goodWeek())
		a.UnsubscribeURL = unsubscribeURL
		return svc.SendWeekSummary(ctx, "to@example.com", a, "key-1")
	},
}

// The alerts pass picks sent, retry or failed from this error.
func TestAlertsReturnTheSendError(t *testing.T) {
	for kind, send := range alertSends {
		svc := newAlertService(t, &captureProvider{err: coreemail.NewPermanentError(errors.New("blocked"))})
		if err := send(t.Context(), svc, "https://api.example/alerts/unsubscribe?token=tok"); !coreemail.IsPermanentError(err) {
			t.Errorf("%s: error = %v, want the provider's permanent error", kind, err)
		}
	}
}

func TestAlertsNeedAnUnsubscribeLink(t *testing.T) {
	for _, tc := range []struct {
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
	} {
		for kind, send := range alertSends {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				cap := &captureProvider{}
				err := send(t.Context(), newAlertService(t, cap), tc.link)
				if sent := cap.got.To != ""; sent != tc.sent {
					t.Errorf("sent = %t, want %t", sent, tc.sent)
				}
				if tc.sent {
					if err != nil {
						t.Errorf("error = %v, want none", err)
					}
					return
				}
				if err == nil || coreemail.IsPermanentError(err) {
					t.Fatalf("error = %v, want one that isn't permanent", err)
				}
				if strings.Contains(err.Error(), "token=tok") {
					t.Errorf("error %q holds the link's token", err)
				}
			})
		}
	}
}
