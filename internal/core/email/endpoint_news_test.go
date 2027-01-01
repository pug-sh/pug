package email_test

import (
	"html"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
)

// endpointNews is a job about a proxy, whose people heard of it, or had to, at 14:02 UTC.
func endpointNews(news emailworkerv1.EndpointNews, change func(*emailworkerv1.EndpointNewsPayload)) *emailworkerv1.EndpointNewsPayload {
	p := emailworkerv1.EndpointNewsPayload_builder{
		Email: proto.String("to@example.com"), ProjectId: proto.String("p1"), ProjectName: proto.String("Shop"),
		Address: proto.String("www.example.com/data"), News: news.Enum(), NewsTime: timestamppb.Now(),
	}.Build()
	if news != emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY {
		p.SetStopTime(timestamppb.New(time.Date(2026, time.December, 30, 14, 2, 0, 0, time.UTC)))
	}
	if change != nil {
		change(p)
	}
	return p
}

func stoppedBy(problem string) *emailworkerv1.EndpointNewsPayload {
	return endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED, func(p *emailworkerv1.EndpointNewsPayload) { p.SetProblem(problem) })
}

func TestSendEndpointNews(t *testing.T) {
	const (
		admins    = "You get this email because you're an admin of Shop."
		whoSetUp  = "You get this email because you set up this proxy for Shop."
		meanwhile = "With the code from Settings, browsers meanwhile send your events straight to Pug. Ad blockers may stop more of them there."
		uses      = "Your site sends its events to Pug through this proxy. "
	)
	zone := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	for name, tc := range map[string]struct {
		job              *emailworkerv1.EndpointNewsPayload
		zone             *time.Location
		subject          string
		says             []string
		button, footnote string
	}{
		"ready": {
			endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY, nil), time.UTC, "www.example.com/data is ready",
			[]string{"Your proxy answers, and Pug can tell your visitors apart. Now add two lines to your site's code, and your events go through it."},
			"Show the code", whoSetUp,
		},
		"ready, and events come already": {
			endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY, func(p *emailworkerv1.EndpointNewsPayload) { p.SetHasEvents(true) }),
			time.UTC, "www.example.com/data works",
			[]string{"Events come through your proxy. There's nothing left to do."}, "Open Settings", whoSetUp,
		},
		"nobody answers": {
			stoppedBy("unreachable"), time.UTC, "www.example.com/data has stopped working",
			[]string{uses + "Pug hasn't been able to reach it since Wed, Dec 30, 2:02 PM UTC.", meanwhile}, "See what to do", admins,
		},
		"the site refuses the call": {
			stoppedBy("refused"), zone("Asia/Kolkata"), "www.example.com/data has stopped working",
			[]string{
				uses + "The site has refused Pug's check since Wed, Dec 30, 7:32 PM IST, and no events have come through for more than a day. " +
					"If that is its bot protection, let /data/* through.",
				meanwhile,
			}, "See what to do", admins,
		},
		"something else answers": {
			stoppedBy("other_answer"), time.UTC, "www.example.com/data has stopped working",
			[]string{
				uses + "Since Wed, Dec 30, 2:02 PM UTC, something else has answered at its address. Its route is missing, or it leads somewhere else.",
				meanwhile,
			}, "See what to do", admins,
		},
		"it leads to another pug": {
			stoppedBy("other_pug"), zone("America/Sao_Paulo"), "www.example.com/data has stopped working",
			[]string{uses + "Since Wed, Dec 30, 11:02 AM UTC-03:00, it has sent them to another Pug, so they don't reach Shop."}, "See what to do", admins,
		},
		"it no longer says who the visitor is": {
			stoppedBy("no_visitor"), time.UTC, "www.example.com/data has stopped working",
			[]string{
				uses + "It still answers, but since Wed, Dec 30, 2:02 PM UTC it hasn't told Pug who the visitor is. " +
					"So all visitors seem to be where the proxy is, and Pug may count many of them as one person or as bots.",
			}, "See what to do", admins,
		},
		"a problem that this server doesn't know": {
			stoppedBy("asleep"), time.UTC, "www.example.com/data has stopped working",
			[]string{uses + "Pug hasn't had the right answer from it since Wed, Dec 30, 2:02 PM UTC.", meanwhile}, "See what to do", admins,
		},
		"works again": {
			endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN, nil), time.UTC, "www.example.com/data works again",
			[]string{"On Wed, Dec 30, 2:02 PM UTC, Pug wrote that this proxy had stopped. It works again, and there's nothing to do."},
			"Open Settings", admins,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cap := &captureProvider{}
			if err := newAlertService(t, cap).SendEndpointNews(t.Context(), tc.job, tc.zone, "key-1"); err != nil {
				t.Fatalf("SendEndpointNews: %v", err)
			}
			got := cap.got
			if got.To != "to@example.com" || got.From != "alerts@operator.com" || got.IdempotencyKey != "key-1" || got.UnsubscribeURL != "" {
				t.Errorf("sent to %q from %q with key %q, unsubscribe at %q", got.To, got.From, got.IdempotencyKey, got.UnsubscribeURL)
			}
			if got.Subject != tc.subject {
				t.Errorf("Subject = %q, want %q", got.Subject, tc.subject)
			}
			const settings = "https://dashboard.example/p/p1/settings/project"
			if want := strings.Join([]string{tc.subject, strings.Join(tc.says, "\n\n"), tc.button + ":", settings, tc.footnote}, "\n\n") + "\n"; got.TextBody != want {
				t.Errorf("text body = %s\nwant %s", got.TextBody, want)
			}
			// The address links to Settings: a mail app would otherwise link it to the customer's own site, where nobody has a page.
			link, body := `<a [^>]*href="`+regexp.QuoteMeta(settings)+`"[^>]*>`, html.UnescapeString(got.HTMLBody)
			_, happened, _ := strings.Cut(tc.subject, " ")
			for _, want := range []string{
				`<title>` + regexp.QuoteMeta(tc.subject) + `</title>`,
				`<span [^>]*>` + regexp.QuoteMeta(tc.says[0]) + `</span>`, // the preview an inbox shows
				`<h1 [^>]*>\s*` + link + `www\.example\.com/data</a> ` + happened + `\s*</h1>`,
				`(?s)<p [^>]*>` + regexp.QuoteMeta(strings.Join(tc.says, "\x00")) + `</p>`,
				link + tc.button + `</a>`,
				`<p [^>]*>` + regexp.QuoteMeta(tc.footnote) + `</p>`,
			} {
				want = strings.ReplaceAll(want, "\x00", `</p>\s*<p [^>]*>`)
				if !regexp.MustCompile(want).MatchString(body) {
					t.Errorf("HTML body doesn't match %s: %s", want, body)
				}
			}
		})
	}
}

// Whoever may enter a proxy or name a project chooses both, and the others read them.
func TestSendEndpointNewsHostileNames(t *testing.T) {
	cap := &captureProvider{}
	job := endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED, func(p *emailworkerv1.EndpointNewsPayload) {
		p.SetProblem("refused")
		p.SetProjectName("Shop\r\nBcc: x\u202e <b>" + strings.Repeat("y", 200))
		p.SetAddress("www.example.com/data\r\nCc: x <b>")
		p.SetProjectId("p1/../../x?y")
	})
	if err := newAlertService(t, cap).SendEndpointNews(t.Context(), job, time.UTC, "key-1"); err != nil {
		t.Fatalf("SendEndpointNews: %v", err)
	}
	got := cap.got
	if want := "www.example.com/dataCc: x <b> has stopped working"; got.Subject != want {
		t.Errorf("Subject = %q, want %q", got.Subject, want)
	}
	for part, body := range map[string]string{"HTML": got.HTMLBody, "text": got.TextBody} {
		for _, no := range []string{"\nBcc:", "\nCc:", "\r", "\u202e", "/p1/../"} {
			if strings.Contains(body, no) {
				t.Errorf("%s body has %q: %s", part, no, body)
			}
		}
		if n := strings.Count(body, "yy"); n > 60 {
			t.Errorf("%s body has the whole of a very long name", part)
		}
	}
	if strings.Contains(got.HTMLBody, "<b>") {
		t.Errorf("HTML body has a name's markup: %s", got.HTMLBody)
	}
}
