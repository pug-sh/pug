package email

import (
	"fmt"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/core/email/templates"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
)

// NewEndpointNews words how a proxy on a project's own site is doing. loc is the project's zone.
func NewEndpointNews(p *emailworkerv1.EndpointNewsPayload, loc *time.Location, settingsURL string) EndpointNews {
	project := sanitizeDisplay(p.GetProjectName())
	then := templates.At(p.GetStopTime().AsTime().In(loc))
	n := EndpointNews{
		Address: sanitizeDisplay(p.GetAddress()), SettingsURL: settingsURL, Button: "Open Settings",
		Footer: fmt.Sprintf("You get this email because you're an admin of %s.", project),
	}
	switch p.GetNews() {
	case emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY:
		n.Footer = fmt.Sprintf("You get this email because you set up this proxy for %s.", project)
		if p.GetHasEvents() {
			n.Happened, n.Paragraphs = "works", []string{"Events come through your proxy. There's nothing left to do."}
			break
		}
		n.Happened, n.Button = "is ready", "Show the code"
		n.Paragraphs = []string{"Your proxy answers, and Pug can tell your visitors apart. Now add two lines to your site's code, and your events go through it."}
	case emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN:
		n.Happened = "works again"
		n.Paragraphs = []string{fmt.Sprintf("On %s, Pug wrote that this proxy had stopped. It works again, and there's nothing to do.", then)}
	case emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED:
		n.Happened, n.Button = "has stopped working", "See what to do"
		wrong, isBypassed := stopWords(p, project, then)
		// An admin who gets this may never have heard of the proxy.
		n.Paragraphs = []string{"Your site sends its events to Pug through this proxy. " + wrong}
		if isBypassed {
			n.Paragraphs = append(n.Paragraphs,
				"With the code from Settings, browsers meanwhile send your events straight to Pug. Ad blockers may stop more of them there.")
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
