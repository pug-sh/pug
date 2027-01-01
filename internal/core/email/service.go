package email

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pug-sh/pug/internal/core/email/spec"
	"github.com/pug-sh/pug/internal/core/email/templates"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

type Config struct {
	DashboardBaseURL string `env:"PUG_DASHBOARD_BASE_URL,required"`
	From             string `env:"PUG_EMAIL_FROM,required"`
	ReplyTo          string `env:"PUG_EMAIL_REPLY_TO"`
	LogoURL          string `env:"PUG_EMAIL_LOGO_URL"`
}

// Message, Provider, PermanentError, and the permanent-error helpers live in
// spec so the provider packages in internal/deps/email need not import core/email.
type Message = spec.Message

type Provider = spec.Provider

type PermanentError = spec.PermanentError

func NewPermanentError(err error) *PermanentError { return spec.NewPermanentError(err) }

func IsPermanentError(err error) bool { return spec.IsPermanentError(err) }

type Service struct {
	baseURL         string
	operatorFrom    string
	operatorReplyTo string
	provider        Provider
	renderer        *Renderer
}

func NewService(cfg Config, provider Provider) (*Service, error) {
	if provider == nil {
		return nil, errors.New("email: provider is required")
	}
	baseURL := strings.TrimRight(cfg.DashboardBaseURL, "/")
	if baseURL == "" {
		return nil, errors.New("email: dashboard base URL is required")
	}
	if cfg.From == "" {
		return nil, errors.New("email: from address is required")
	}
	return &Service{
		baseURL:         baseURL,
		operatorFrom:    cfg.From,
		operatorReplyTo: cfg.ReplyTo,
		provider:        provider,
		renderer: NewRenderer(Brand{
			ProductName:  templates.ProductName,
			LogoURL:      cfg.LogoURL,
			DashboardURL: baseURL,
		}),
	}, nil
}

func (s *Service) send(ctx context.Context, msg Message) error {
	if err := s.provider.Send(ctx, msg); err != nil {
		slog.ErrorContext(ctx, "email provider failed to send", slogx.Error(err),
			slog.String("idempotency_key", msg.IdempotencyKey),
			slog.String("subject", msg.Subject))
		telemetry.RecordError(ctx, err)
		return err
	}
	return nil
}

func (s *Service) baseMessage(idempotencyKey, to string) Message {
	return Message{
		IdempotencyKey: idempotencyKey,
		From:           s.operatorFrom,
		ReplyTo:        s.operatorReplyTo,
		To:             to,
	}
}

func (s *Service) SendMagicLink(ctx context.Context, emailAddr, token, language, idempotencyKey string) error {
	link := s.link("/magic-link", token)
	subject, htmlBody, text, err := s.renderer.MagicLink(ctx, language, link)
	if err != nil {
		slog.ErrorContext(ctx, "failed to render email", slogx.Error(err),
			slog.String("template", "magic_link"))
		telemetry.RecordError(ctx, err)
		return err
	}
	msg := s.baseMessage(idempotencyKey, emailAddr)
	msg.Subject = subject
	msg.TextBody = text
	msg.HTMLBody = htmlBody
	return s.send(ctx, msg)
}

func (s *Service) SendOrgMemberInvite(ctx context.Context, emailAddr, orgName string, inviter Inviter, token, language, idempotencyKey string) error {
	link := s.link("/magic-link", token)
	inviter.Name = sanitizeDisplay(inviter.Name)
	subject, htmlBody, text, err := s.renderer.Invite(ctx, language, sanitizeDisplay(orgName), inviter, link)
	if err != nil {
		slog.ErrorContext(ctx, "failed to render email", slogx.Error(err),
			slog.String("template", "org_member_invite"))
		telemetry.RecordError(ctx, err)
		return err
	}
	msg := s.baseMessage(idempotencyKey, emailAddr)
	msg.Subject = subject
	msg.TextBody = text
	msg.HTMLBody = htmlBody
	return s.send(ctx, msg)
}

// checkUnsubscribeURL refuses to send an alert without a link to unsubscribe:
// unlike account email, it can be unsubscribed from.
func checkUnsubscribeURL(ctx context.Context, link, idempotencyKey string) error {
	if u, err := url.Parse(link); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" {
		return nil
	}
	// Without the link, which holds a token.
	err := errors.New("email: the alert's unsubscribe link is not an http or https URL")
	slog.ErrorContext(ctx, "alert not sent", slogx.Error(err), slog.String("idempotency_key", idempotencyKey))
	telemetry.RecordError(ctx, err)
	return err
}

// SendTrafficGap emails one person that a project's visitors fell far below
// usual.
func (s *Service) SendTrafficGap(ctx context.Context, emailAddr string, a TrafficGapAlert, idempotencyKey string) error {
	if err := checkUnsubscribeURL(ctx, a.UnsubscribeURL, idempotencyKey); err != nil {
		return err
	}
	a.ProjectName = sanitizeDisplay(a.ProjectName)
	a.ReleaseName = sanitizeDisplay(a.ReleaseName)
	htmlBody, text, err := s.renderer.TrafficGap(ctx, a)
	if err != nil {
		slog.ErrorContext(ctx, "failed to render email", slogx.Error(err),
			slog.String("template", "traffic_gap"))
		telemetry.RecordError(ctx, err)
		return err
	}
	msg := s.baseMessage(idempotencyKey, emailAddr)
	msg.Subject = a.Headline()
	msg.TextBody = text
	msg.HTMLBody = htmlBody
	msg.UnsubscribeURL = a.UnsubscribeURL
	return s.send(ctx, msg)
}

// SendTrafficSource emails one person that a source sends a project far more
// visitors than usual.
func (s *Service) SendTrafficSource(ctx context.Context, emailAddr string, a TrafficSourceAlert, idempotencyKey string) error {
	if err := checkUnsubscribeURL(ctx, a.UnsubscribeURL, idempotencyKey); err != nil {
		return err
	}
	a.ProjectName = sanitizeDisplay(a.ProjectName)
	a.Domain = sanitizeDisplay(a.Domain)
	a.LandingPath = sanitizeDisplay(a.LandingPath)
	a.Goals = slices.Clone(a.Goals)
	for i := range a.Goals {
		a.Goals[i].Name = sanitizeDisplay(a.Goals[i].Name)
	}
	htmlBody, text, err := s.renderer.TrafficSource(ctx, a)
	if err != nil {
		slog.ErrorContext(ctx, "failed to render email", slogx.Error(err),
			slog.String("template", "traffic_source"))
		telemetry.RecordError(ctx, err)
		return err
	}
	msg := s.baseMessage(idempotencyKey, emailAddr)
	msg.Subject = a.Subject()
	msg.TextBody = text
	msg.HTMLBody = htmlBody
	msg.UnsubscribeURL = a.UnsubscribeURL
	return s.send(ctx, msg)
}

// SendWeekSummary emails one person how a project's week went.
func (s *Service) SendWeekSummary(ctx context.Context, emailAddr string, a WeekSummary, idempotencyKey string) error {
	if err := checkUnsubscribeURL(ctx, a.UnsubscribeURL, idempotencyKey); err != nil {
		return err
	}
	htmlBody, text, err := s.renderer.WeekSummary(ctx, a)
	if err != nil {
		slog.ErrorContext(ctx, "failed to render email", slogx.Error(err),
			slog.String("template", "week_summary"))
		telemetry.RecordError(ctx, err)
		return err
	}
	msg := s.baseMessage(idempotencyKey, emailAddr)
	msg.Subject = a.Subject
	msg.TextBody = text
	msg.HTMLBody = htmlBody
	msg.UnsubscribeURL = a.UnsubscribeURL
	return s.send(ctx, msg)
}

// SendEndpointNews emails one person how a proxy on their project's own site, or a name on its domain, is doing, with times in
// loc. Nobody unsubscribes from it, as from account email: it is about something that they set up, and tells them only when
// that changes.
func (s *Service) SendEndpointNews(ctx context.Context, p *emailworkerv1.EndpointNewsPayload, loc *time.Location, idempotencyKey string) error {
	n := NewEndpointNews(p, loc, s.baseURL+"/p/"+url.PathEscape(p.GetProjectId())+"/settings/project")
	htmlBody, text, err := s.renderer.EndpointNews(ctx, n)
	if err != nil {
		slog.ErrorContext(ctx, "failed to render email", slogx.Error(err),
			slog.String("template", "endpoint_news"))
		telemetry.RecordError(ctx, err)
		return err
	}
	msg := s.baseMessage(idempotencyKey, p.GetEmail())
	msg.Subject = n.Headline()
	msg.TextBody = text
	msg.HTMLBody = htmlBody
	return s.send(ctx, msg)
}

// stripControls strips control characters, line breaks and direction marks, so an
// attacker-set name can't smuggle line breaks into text bodies, turn around the text
// after it, or put weird characters into subjects.
func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			return -1
		}
		return r
	}, s)
}

// sanitizeDisplay does what stripControls does, and caps the length.
func sanitizeDisplay(s string) string {
	const maxLen = 120
	stripped := stripControls(s)
	if len(stripped) > maxLen {
		// Back off to a rune boundary so a multi-byte rune straddling the cap
		// isn't split into invalid UTF-8 (which would corrupt subjects/bodies).
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(stripped[cut]) {
			cut--
		}
		stripped = stripped[:cut]
	}
	return stripped
}

func (s *Service) link(path, token string) string {
	return fmt.Sprintf("%s%s?token=%s", s.baseURL, path, url.QueryEscape(token))
}
