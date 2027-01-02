package email

import (
	"fmt"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/core/email/templates"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
)

// NewEndpointNews words how a proxy on a project's own site, or a name on its domain, is doing. loc is the project's zone.
func NewEndpointNews(p *emailworkerv1.EndpointNewsPayload, loc *time.Location, settingsURL string) EndpointNews {
	project := sanitizeDisplay(p.GetProjectName())
	then := templates.At(p.GetStopTime().AsTime().In(loc))
	n := EndpointNews{
		Address: sanitizeDisplay(p.GetAddress()), SettingsURL: settingsURL, Button: "Open Settings",
		Footer: fmt.Sprintf("You get this email because you're an admin of %s.", project),
	}
	kind, hasEvents := "proxy", "Events come through your proxy."
	ready := "Your proxy answers, and Pug can tell your visitors apart."
	isName := p.GetTarget() != ""
	if isName {
		kind, hasEvents, ready = "name", "Events come through it.", "Its DNS record is right, and it has a certificate."
	}
	switch p.GetNews() {
	case emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY:
		n.Footer = fmt.Sprintf("You get this email because you set up this %s for %s.", kind, project)
		if p.GetHasEvents() {
			n.Happened, n.Paragraphs = "works", []string{hasEvents + " There's nothing left to do."}
			break
		}
		n.Happened, n.Button = "is ready", "Show the code"
		n.Paragraphs = []string{ready + " Now add two lines to your site's code, and your events go through it."}
	case emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN:
		n.Happened = "works again"
		n.Paragraphs = []string{fmt.Sprintf("On %s, Pug wrote that this %s had stopped. It works again, and there's nothing to do.", then, kind)}
	case emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED:
		n.Happened, n.Button = "has stopped working", "See what to do"
		var wrong string
		isBypassed := true
		if isName {
			wrong = nameStopWords(p, then)
			if problem := p.GetProblem(); problem == "no_record" || problem == "other_target" {
				n.Record = stripControls(p.GetAddress() + " CNAME " + p.GetTarget()) // whole, since people copy it
			}
		} else {
			wrong, isBypassed = stopWords(p, project, then)
		}
		// An admin who gets this may never have heard of it.
		n.Paragraphs = []string{fmt.Sprintf("Your site sends its events to Pug through this %s. ", kind) + wrong}
		if n.Record != "" {
			n.Paragraphs = append(n.Paragraphs, "If you don't need the name any more, remove it in Settings.")
		}
		if isBypassed {
			n.Paragraphs = append(n.Paragraphs, fmt.Sprintf("With the code from Settings, browsers meanwhile send your events straight to Pug. "+
				"Ad blockers may stop more of them there. If your site loads Pug only through this %s, new visitors aren't counted until it works again.", kind))
		}
	}
	return n
}

// stopWords says what is wrong with a proxy that has stopped, by its problem's name in the endpoints table, and whether
// browsers notice it and send to pug's own address instead.
func stopWords(p *emailworkerv1.EndpointNewsPayload, project, since string) (wrong string, isBypassed bool) {
	switch p.GetProblem() {
	case "unreachable":
		return fmt.Sprintf("Pug hasn't been able to reach it since %s.", since), true
	case "refused":
		_, path, _ := strings.Cut(p.GetAddress(), "/")
		return fmt.Sprintf("The site has refused Pug's check since %s, and no events have come through for more than a day. "+
			"If that is its bot protection, let /%s/* through.", since, sanitizeDisplay(path)), true
	case "other_answer":
		return fmt.Sprintf("Since %s, something else has answered at its address. Its route is missing, or it leads somewhere else.", since), true
	case "other_pug":
		return fmt.Sprintf("Since %s, it has sent them to another Pug, so they don't reach %s.", since, project), false
	case "no_visitor":
		return fmt.Sprintf("It still answers, but since %s it hasn't told Pug who the visitor is. "+
			"So all visitors seem to be where the proxy is, and Pug may count many of them as one person or as bots.", since), false
	}
	return fmt.Sprintf("Pug hasn't had the right answer from it since %s.", since), true
}

// nameStopWords says the same about a name. Where its DNS record is wrong, the right one comes below. Browsers notice every one
// of these.
func nameStopWords(p *emailworkerv1.EndpointNewsPayload, since string) string {
	switch p.GetProblem() {
	case "no_record":
		return fmt.Sprintf("Its DNS record has been missing since %s. Add it again:", since)
	case "other_target":
		if found := p.GetFoundTarget(); found != "" {
			return fmt.Sprintf("Since %s, its DNS record has led to %s. It has to be this one:", since, sanitizeDisplay(found))
		}
		return fmt.Sprintf("Since %s, its DNS record has led somewhere else. It has to be this one:", since)
	case "caa":
		return fmt.Sprintf("It has had no valid certificate since %s, because your domain's CAA records don't allow a new one.", since)
	case "name_refused":
		return fmt.Sprintf("Cloudflare hasn't let it lead to Pug since %s. If your domain is in a Cloudflare account of your own, somebody may have put a hold on it there.", since)
	case "unreachable", "refused", "other_answer", "other_pug": // with the right record in sight, these would be pug's own fault
		return fmt.Sprintf("Pug hasn't been able to reach it since %s. Its DNS record goes through your own Cloudflare account. "+
			"Look there for what stops Pug's check, or set the record to DNS only.", since)
	}
	return fmt.Sprintf("Pug hasn't been able to reach it since %s.", since)
}
