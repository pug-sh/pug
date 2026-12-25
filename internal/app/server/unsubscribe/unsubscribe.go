// Package unsubscribe serves the page behind the unsubscribe link in an alert
// email. It is outside the Connect chain, since a mail app posts to it with no
// session: the link's token says whose alerts for which project to turn off, and
// of which kind, and that is all it can do.
package unsubscribe

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel"

	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	"github.com/pug-sh/pug/internal/core/email/templates"
	"github.com/pug-sh/pug/internal/slogx"
)

// Mount serves the page on mux, at each kind's own address. dashboardURL is where
// the page links to the setting that turns alerts back on; empty leaves the link
// out.
func Mount(mux *http.ServeMux, svc *corealerts.Service, dashboardURL string) {
	h := &handler{alerts: svc, dashboardURL: strings.TrimRight(dashboardURL, "/")}
	for _, kind := range []corealerts.Kind{corealerts.TrafficGap, corealerts.TrafficSource, corealerts.WeekSummary} {
		mux.HandleFunc("GET "+kind.UnsubscribePath(), h.show) // HEAD too.
		mux.HandleFunc("POST "+kind.UnsubscribePath(), h.unsubscribe)
	}
}

type handler struct {
	alerts       *corealerts.Service
	dashboardURL string
}

// show changes nothing: mail scanners open every link in an email.
func (h *handler) show(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("server/unsubscribe").Start(r.Context(), "unsubscribe.show")
	defer span.End()
	alert, err := h.alerts.AlertByToken(ctx, r.URL.Query().Get("token"))
	if err != nil {
		h.fail(ctx, w, err)
		return
	}
	render(ctx, w, http.StatusOK, page{
		Title:     fmt.Sprintf("Unsubscribe from these emails about %s?", alert.ProjectName),
		Text:      fmt.Sprintf("You will no longer get an email when %s. Nobody else's emails change.", about(alert)),
		Button:    "Unsubscribe",
		AllButton: "Stop every email about " + alert.ProjectName,
	})
}

// about is what an email's kind is sent for, after "when".
func about(alert corealerts.Alert) string {
	switch alert.Kind {
	case corealerts.TrafficSource:
		return fmt.Sprintf("a source sends %s far more visitors than usual", alert.ProjectName)
	case corealerts.WeekSummary:
		return fmt.Sprintf("something stood out on %s the week before", alert.ProjectName)
	case corealerts.TrafficGap:
	}
	return fmt.Sprintf("visitors to %s fall far below usual", alert.ProjectName)
}

// unsubscribe takes the page's buttons and a mail app's own request (RFC 8058)
// alike, so it needs nothing but the token and never redirects. Only the page's
// second button asks for every kind, with all=1. Anything else in the body, even
// one that can't be read, stops the email's own kind.
func (h *handler) unsubscribe(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("server/unsubscribe").Start(r.Context(), "unsubscribe.confirm")
	defer span.End()
	every := r.PostFormValue("all") == "1"
	alert, err := h.alerts.Unsubscribe(ctx, r.URL.Query().Get("token"), every)
	if err != nil {
		h.fail(ctx, w, err)
		return
	}
	p := page{
		Title:    "You're unsubscribed",
		Text:     fmt.Sprintf("You will get no more emails when %s.", about(alert)),
		LinkText: "Turn it back on in the project's settings",
	}
	if every {
		p.Text = fmt.Sprintf("You will get no more emails about %s.", alert.ProjectName)
		p.LinkText = "Turn them back on in the project's settings"
	}
	if h.dashboardURL != "" {
		p.Link = h.dashboardURL + "/p/" + alert.ProjectID + "/settings/notifications"
	}
	render(ctx, w, http.StatusOK, p)
}

// fail answers for err, which the service has logged and recorded unless it is
// ErrUnknownToken.
func (h *handler) fail(ctx context.Context, w http.ResponseWriter, err error) {
	if errors.Is(err, corealerts.ErrUnknownToken) {
		render(ctx, w, http.StatusNotFound, page{
			Title: "This link doesn't work",
			Text:  "Nothing was changed. Part of the link may be missing, or its project may be gone.",
		})
		return
	}
	render(ctx, w, http.StatusInternalServerError, page{
		Title: "Something went wrong",
		Text:  "Please try again in a few minutes.",
	})
}

// page is what one answer says. The buttons post back to the page's own address,
// and a page has both or none.
type page struct {
	Title, Text       string
	Button, AllButton string
	Link, LinkText    string
}

func render(ctx context.Context, w http.ResponseWriter, status int, p page) {
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	header.Set("Cache-Control", "no-store")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Robots-Tag", "noindex")
	w.WriteHeader(status)
	if err := pageTemplate.Execute(w, p); err != nil {
		slog.WarnContext(ctx, "unsubscribe page not written", slogx.Error(err)) // The reader left.
	}
}

var pageTemplate = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
body { margin: 0; padding: 48px 16px; background: ` + templates.ColorBackground + `; color: ` + templates.ColorForeground + `; font: 16px/1.5 system-ui, sans-serif; }
main { max-width: 440px; margin: 0 auto; overflow-wrap: anywhere; }
.name { margin: 0 0 16px; font-weight: 600; }
.card { padding: 28px; background: ` + templates.ColorCard + `; border: 1px solid ` + templates.ColorBorder + `; border-radius: 12px; }
h1 { margin: 0 0 12px; font-size: 20px; line-height: 1.3; }
.name, h1 { color: ` + templates.ColorHeading + `; }
p { margin: 0; }
form, .link { margin: 24px 0 0; }
button { padding: 10px 18px; border: 0; border-radius: 8px; background: ` + templates.ColorPrimary + `; color: ` + templates.ColorPrimaryForeground + `; font: inherit; font-weight: 600; cursor: pointer; }
.all { display: block; margin: 16px 0 0; padding: 0; background: none; color: ` + templates.ColorMutedForeground + `; font-size: 14px; font-weight: 400; text-align: left; text-decoration: underline; }
a { color: ` + templates.ColorPrimary + `; }
</style>
</head>
<body>
<main>
<p class="name">` + templates.ProductName + `</p>
<div class="card">
<h1>{{.Title}}</h1>
<p>{{.Text}}</p>
{{- if .Button}}
<form method="post">
<button>{{.Button}}</button>
<button name="all" value="1" class="all">{{.AllButton}}</button>
</form>
{{- end}}
{{- if .Link}}
<p class="link"><a href="{{.Link}}">{{.LinkText}}</a></p>
{{- end}}
</div>
</main>
</body>
</html>
`))
