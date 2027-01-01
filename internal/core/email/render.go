package email

import (
	"bytes"
	"context"
	"fmt"

	"github.com/a-h/templ"
	"github.com/pug-sh/pug/internal/core/email/templates"
	"github.com/vanng822/go-premailer/premailer"
)

// Brand re-exports the presentation type so callers configure branding without
// importing the templates package (mirrors `type Message = spec.Message`).
type Brand = templates.Brand

// TrafficGapAlert re-exports what the traffic gap email says, as Brand does.
type TrafficGapAlert = templates.TrafficGapAlert

// TrafficSourceAlert re-exports what the traffic source email says.
type TrafficSourceAlert = templates.TrafficSourceAlert

// SourceChart re-exports the chart of the traffic source email.
type SourceChart = templates.SourceChart

// GoalCount re-exports how many of a source's visitors reached a goal.
type GoalCount = templates.GoalCount

// WeekSummary re-exports what the weekly email says.
type WeekSummary = templates.WeekSummary

// EndpointNews re-exports what the email about a proxy or a name says.
type EndpointNews = templates.EndpointNews

// Renderer turns typed templ components into email-safe HTML (CSS inlined by
// go-premailer) plus a hand-written plaintext twin.
type Renderer struct {
	brand templates.Brand
}

func NewRenderer(b templates.Brand) *Renderer {
	return &Renderer{brand: b}
}

// inline renders a templ component to HTML and inlines its CSS. premailer's
// defaults (RemoveClasses=false, CssToAttributes=true) keep media queries and
// mirror CSS to Outlook-friendly attributes, which is what email needs.
func (r *Renderer) inline(ctx context.Context, c templ.Component) (string, error) {
	var buf bytes.Buffer
	if err := c.Render(ctx, &buf); err != nil {
		return "", fmt.Errorf("render email template: %w", err)
	}
	prem, err := premailer.NewPremailerFromString(buf.String(), premailer.NewOptions())
	if err != nil {
		return "", fmt.Errorf("init premailer: %w", err)
	}
	html, err := prem.Transform()
	if err != nil {
		return "", fmt.Errorf("inline email css: %w", err)
	}
	return html, nil
}

// MagicLink renders the sign-in email in a language (HTML + plaintext).
func (r *Renderer) MagicLink(ctx context.Context, language, link string) (subject, html, text string, err error) {
	t := templates.TextsFor(language, "{product}", r.brand.ProductName)
	html, err = r.inline(ctx, templates.MagicLink(r.brand, t, link))
	if err != nil {
		return "", "", "", err
	}
	return t.SignInSubject, html, magicLinkText(t, link), nil
}

// Inviter is who sent an invite. Either part may be empty.
type Inviter struct {
	Name  string
	Email string
}

// String is "Alice (alice@example.com)", or the part there is.
func (i Inviter) String() string {
	if i.Name == "" || i.Email == "" {
		return i.Name + i.Email
	}
	return i.Name + " (" + i.Email + ")"
}

// Invite renders the org-member invite email in a language. orgName and the
// inviter's name must be pre-sanitized by the caller (control chars stripped); templ
// handles HTML escaping.
func (r *Renderer) Invite(ctx context.Context, language, orgName string, inviter Inviter, link string) (subject, html, text string, err error) {
	sender := inviter.String()
	t := templates.TextsFor(language, "{product}", r.brand.ProductName, "{org}", orgName, "{inviter}", inviter.Name, "{sender}", sender)
	if inviter.Name == "" {
		t.InviteSubject = t.UnnamedInviteSubject
	}
	if sender == "" {
		t.InvitePreview, t.InviteBody, t.InvitePlainBody = t.UnnamedInvitePreview, t.UnnamedInviteBody, t.UnnamedInvitePlainBody
	}
	html, err = r.inline(ctx, templates.Invite(r.brand, t, link))
	if err != nil {
		return "", "", "", err
	}
	return t.InviteSubject, html, inviteText(t, link), nil
}

// TrafficGap renders the alert that a project's visitors fell far below usual.
// Its ProjectName must be pre-sanitized by the caller, as Invite's names are.
func (r *Renderer) TrafficGap(ctx context.Context, a TrafficGapAlert) (html, text string, err error) {
	html, err = r.inline(ctx, templates.TrafficGap(r.brand, a))
	if err != nil {
		return "", "", err
	}
	return html, trafficGapText(a), nil
}

// TrafficSource renders the alert that a source sends a project far more visitors
// than usual. Its names and its path must be pre-sanitized by the caller, as
// Invite's names are.
func (r *Renderer) TrafficSource(ctx context.Context, a TrafficSourceAlert) (html, text string, err error) {
	html, err = r.inline(ctx, templates.TrafficSource(r.brand, a))
	if err != nil {
		return "", "", err
	}
	return html, trafficSourceText(a), nil
}

// WeekSummary renders how a project's week went, whose names NewWeekSummary has
// sanitized.
func (r *Renderer) WeekSummary(ctx context.Context, a WeekSummary) (html, text string, err error) {
	html, err = r.inline(ctx, templates.Week(r.brand, a))
	if err != nil {
		return "", "", err
	}
	return html, weekSummaryText(a), nil
}

// EndpointNews renders how a proxy or a name is doing, whose names NewEndpointNews has sanitized.
func (r *Renderer) EndpointNews(ctx context.Context, n EndpointNews) (html, text string, err error) {
	html, err = r.inline(ctx, templates.Endpoint(r.brand, n))
	if err != nil {
		return "", "", err
	}
	return html, endpointNewsText(n), nil
}
