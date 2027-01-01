package email_test

import (
	"html"
	"regexp"
	"slices"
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

// ofName makes a job about a name of one about a proxy.
func ofName(p *emailworkerv1.EndpointNewsPayload, foundTarget string) *emailworkerv1.EndpointNewsPayload {
	p.SetAddress("data.example.com")
	p.SetTarget("85jcqi7v37.names.example.net")
	if foundTarget != "" {
		p.SetFoundTarget(foundTarget)
	}
	return p
}

func TestSendEndpointNews(t *testing.T) {
	const (
		admins    = "You get this email because you're an admin of Shop."
		whoSetUp  = "You get this email because you set up this proxy for Shop."
		meanwhile = "With the code from Settings, browsers meanwhile send your events straight to Pug. Ad blockers may stop more of them there. " +
			"If your site loads Pug only through this proxy, new visitors aren't counted until it works again."
		uses = "Your site sends its events to Pug through this proxy. "

		whoSetUpName  = "You get this email because you set up this name for Shop."
		usesName      = "Your site sends its events to Pug through this name. "
		meanwhileName = "With the code from Settings, browsers meanwhile send your events straight to Pug. Ad blockers may stop more of them there. " +
			"If your site loads Pug only through this name, new visitors aren't counted until it works again."
		record    = "data.example.com CNAME 85jcqi7v37.names.example.net"
		notNeeded = "If you don't need the name any more, remove it in Settings."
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
		record           string // below the first paragraph
	}{
		"ready": {
			endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY, nil), time.UTC, "www.example.com/data is ready",
			[]string{"Your proxy answers, and Pug can tell your visitors apart. Now add two lines to your site's code, and your events go through it."},
			"Show the code", whoSetUp, "",
		},
		"ready, and events come already": {
			endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY, func(p *emailworkerv1.EndpointNewsPayload) { p.SetHasEvents(true) }),
			time.UTC, "www.example.com/data works",
			[]string{"Events come through your proxy. There's nothing left to do."}, "Open Settings", whoSetUp, "",
		},
		"nobody answers": {
			stoppedBy("unreachable"), time.UTC, "www.example.com/data has stopped working",
			[]string{uses + "Pug hasn't been able to reach it since Wed, Dec 30, 2:02 PM UTC.", meanwhile}, "See what to do", admins, "",
		},
		"the site refuses the call": {
			stoppedBy("refused"), zone("Asia/Kolkata"), "www.example.com/data has stopped working",
			[]string{
				uses + "The site has refused Pug's check since Wed, Dec 30, 7:32 PM IST, and no events have come through for more than a day. " +
					"If that is its bot protection, let /data/* through.",
				meanwhile,
			}, "See what to do", admins, "",
		},
		"something else answers": {
			stoppedBy("other_answer"), time.UTC, "www.example.com/data has stopped working",
			[]string{
				uses + "Since Wed, Dec 30, 2:02 PM UTC, something else has answered at its address. Its route is missing, or it leads somewhere else.",
				meanwhile,
			}, "See what to do", admins, "",
		},
		"it leads to another pug": {
			stoppedBy("other_pug"), zone("America/Sao_Paulo"), "www.example.com/data has stopped working",
			[]string{uses + "Since Wed, Dec 30, 11:02 AM UTC-03:00, it has sent them to another Pug, so they don't reach Shop."}, "See what to do", admins, "",
		},
		"it no longer says who the visitor is": {
			stoppedBy("no_visitor"), time.UTC, "www.example.com/data has stopped working",
			[]string{
				uses + "It still answers, but since Wed, Dec 30, 2:02 PM UTC it hasn't told Pug who the visitor is. " +
					"So all visitors seem to be where the proxy is, and Pug may count many of them as one person or as bots.",
			}, "See what to do", admins, "",
		},
		"a problem that this server doesn't know": {
			stoppedBy("asleep"), time.UTC, "www.example.com/data has stopped working",
			[]string{uses + "Pug hasn't had the right answer from it since Wed, Dec 30, 2:02 PM UTC.", meanwhile}, "See what to do", admins, "",
		},
		"works again": {
			endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN, nil), time.UTC, "www.example.com/data works again",
			[]string{"On Wed, Dec 30, 2:02 PM UTC, Pug wrote that this proxy had stopped. It works again, and there's nothing to do."},
			"Open Settings", admins, "",
		},

		"a name is ready": {
			ofName(endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY, nil), ""), time.UTC, "data.example.com is ready",
			[]string{"Its DNS record is right, and it has a certificate. Now add two lines to your site's code, and your events go through it."},
			"Show the code", whoSetUpName, "",
		},
		"a name is ready, and events come already": {
			ofName(endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY, func(p *emailworkerv1.EndpointNewsPayload) { p.SetHasEvents(true) }), ""),
			time.UTC, "data.example.com works",
			[]string{"Events come through it. There's nothing left to do."}, "Open Settings", whoSetUpName, "",
		},
		"a name's record is gone": {
			ofName(stoppedBy("no_record"), ""), zone("Asia/Kolkata"), "data.example.com has stopped working",
			[]string{usesName + "Its DNS record has been missing since Wed, Dec 30, 7:32 PM IST. Add it again:", notNeeded, meanwhileName}, "See what to do", admins, record,
		},
		"a name's record leads elsewhere": {
			ofName(stoppedBy("other_target"), "shops.example.net"), time.UTC, "data.example.com has stopped working",
			[]string{
				usesName + "Since Wed, Dec 30, 2:02 PM UTC, its DNS record has led to shops.example.net. It has to be this one:", notNeeded, meanwhileName,
			}, "See what to do", admins, record,
		},
		"a name's record leads elsewhere, behind a proxy": {
			ofName(stoppedBy("other_target"), ""), time.UTC, "data.example.com has stopped working",
			[]string{usesName + "Since Wed, Dec 30, 2:02 PM UTC, its DNS record has led somewhere else. It has to be this one:", notNeeded, meanwhileName},
			"See what to do", admins, record,
		},
		"a name gets no new certificate": {
			ofName(stoppedBy("caa"), ""), time.UTC, "data.example.com has stopped working",
			[]string{
				usesName + "It has had no valid certificate since Wed, Dec 30, 2:02 PM UTC, because your domain's CAA records don't allow a new one.", meanwhileName,
			}, "See what to do", admins, "",
		},
		"Cloudflare refuses a name": {
			ofName(stoppedBy("name_refused"), ""), time.UTC, "data.example.com has stopped working",
			[]string{
				usesName + "Cloudflare hasn't let it lead to Pug since Wed, Dec 30, 2:02 PM UTC. " +
					"If your domain is in a Cloudflare account of your own, somebody may have put a hold on it there.",
				meanwhileName,
			}, "See what to do", admins, "",
		},
		"a proxy before a name stops the calls": {
			ofName(stoppedBy("refused"), ""), time.UTC, "data.example.com has stopped working",
			[]string{
				usesName + "Pug hasn't been able to reach it since Wed, Dec 30, 2:02 PM UTC. Its DNS record goes through your own Cloudflare account. " +
					"Look there for what stops Pug's check, or set the record to DNS only.",
				meanwhileName,
			}, "See what to do", admins, "",
		},
		"a name has a problem that this server doesn't know": {
			ofName(stoppedBy("asleep"), ""), time.UTC, "data.example.com has stopped working",
			[]string{usesName + "Pug hasn't been able to reach it since Wed, Dec 30, 2:02 PM UTC.", meanwhileName}, "See what to do", admins, "",
		},
		"a name works again": {
			ofName(endpointNews(emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN, nil), ""), time.UTC, "data.example.com works again",
			[]string{"On Wed, Dec 30, 2:02 PM UTC, Pug wrote that this name had stopped. It works again, and there's nothing to do."},
			"Open Settings", admins, "",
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
			paragraphs := slices.Clone(tc.says)
			if tc.record != "" {
				paragraphs = slices.Insert(paragraphs, 1, tc.record)
			}
			if want := strings.Join([]string{tc.subject, strings.Join(paragraphs, "\n\n"), tc.button + ":", settings, tc.footnote}, "\n\n") + "\n"; got.TextBody != want {
				t.Errorf("text body = %s\nwant %s", got.TextBody, want)
			}
			// The address links to Settings, and so does a record: a mail app would otherwise link them to the customer's own site, where
			// nobody has a page, or to an address that is only there for browsers.
			link, body := `<a [^>]*href="`+regexp.QuoteMeta(settings)+`"[^>]*>`, html.UnescapeString(got.HTMLBody)
			address, happened, _ := strings.Cut(tc.subject, " ")
			for i, p := range paragraphs {
				if p == tc.record {
					paragraphs[i] = `<div [^>]*>\s*` + link + regexp.QuoteMeta(p) + `</a>\s*</div>`
				} else {
					paragraphs[i] = `<p [^>]*>` + regexp.QuoteMeta(p) + `</p>`
				}
			}
			for _, want := range []string{
				`<title>` + regexp.QuoteMeta(tc.subject) + `</title>`,
				`<span [^>]*>` + regexp.QuoteMeta(tc.says[0]) + `</span>`, // the preview an inbox shows
				`<h1 [^>]*>\s*` + link + regexp.QuoteMeta(address) + `</a> ` + happened + `\s*</h1>`,
				`</h1>\s*` + strings.Join(paragraphs, `\s*`) + `\s*<table`,
				link + tc.button + `</a>`,
				`<p [^>]*>` + regexp.QuoteMeta(tc.footnote) + `</p>`,
			} {
				if !regexp.MustCompile(want).MatchString(body) {
					t.Errorf("HTML body doesn't match %s: %s", want, body)
				}
			}
		})
	}
}

// What a name's record leads to is whatever its domain's owner wrote there.
func TestSendEndpointNewsHostileTarget(t *testing.T) {
	cap := &captureProvider{}
	job := ofName(stoppedBy("other_target"), "shops.example.net\r\nBcc: x\u202e <b>"+strings.Repeat("y", 200))
	if err := newAlertService(t, cap).SendEndpointNews(t.Context(), job, time.UTC, "key-1"); err != nil {
		t.Fatalf("SendEndpointNews: %v", err)
	}
	for part, body := range map[string]string{"HTML": cap.got.HTMLBody, "text": cap.got.TextBody} {
		if strings.Contains(body, "\nBcc:") || strings.Contains(body, "\u202e") || strings.Count(body, "yy") > 120 || part == "HTML" && strings.Contains(body, "<b>") {
			t.Errorf("%s body has it as it came: %s", part, body)
		}
	}
}

// People copy the record into their DNS. So it is whole however long the name is, and nothing hides in it.
func TestSendEndpointNewsOfALongName(t *testing.T) {
	name := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + ".example.com"
	job := ofName(stoppedBy("no_record"), "")
	job.SetAddress(name + "\r\n\u202e")
	cap := &captureProvider{}
	if err := newAlertService(t, cap).SendEndpointNews(t.Context(), job, time.UTC, "key-1"); err != nil {
		t.Fatalf("SendEndpointNews: %v", err)
	}
	for part, body := range map[string]string{"HTML": cap.got.HTMLBody, "text": cap.got.TextBody} {
		if want := name + " CNAME 85jcqi7v37.names.example.net"; !strings.Contains(body, want) {
			t.Errorf("%s body doesn't have %s: %s", part, want, body)
		}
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
