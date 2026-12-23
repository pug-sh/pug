// Package cloudflare sends email through Cloudflare Email Sending, using
// Cloudflare's Go SDK.
package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"

	"github.com/cloudflare/cloudflare-go/v7/email_sending"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	emailspec "github.com/pug-sh/pug/internal/core/email/spec"
	"github.com/pug-sh/pug/internal/httpx"
)

type Config struct {
	AccountID string `env:"PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID"`
	APIToken  string `env:"PUG_CLOUDFLARE_EMAIL_API_TOKEN"`
}

type Provider struct {
	accountID string
	token     string
	sending   *email_sending.EmailSendingService
}

func New(cfg Config) (*Provider, error) {
	return newProvider(cfg, httpx.NewClient(0))
}

func newProvider(cfg Config, hc *http.Client) (*Provider, error) {
	// Secrets mounted from files often end in a newline.
	accountID, token := strings.TrimSpace(cfg.AccountID), strings.TrimSpace(cfg.APIToken)
	if accountID == "" {
		return nil, errors.New("cloudflare: account ID is required (set PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID)")
	}
	if token == "" {
		return nil, errors.New("cloudflare: API token is required (set PUG_CLOUDFLARE_EMAIL_API_TOKEN)")
	}
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	hc.Transport = keepRedirects{next: next}
	return &Provider{
		// The SDK puts the account ID into the path as given.
		accountID: url.PathEscape(accountID),
		token:     token,
		// Only the email_sending service: the SDK's root client would build every
		// Cloudflare API into pug.
		sending: email_sending.NewEmailSendingService(
			option.WithEnvironmentProduction(),
			option.WithAPIToken(token),
			option.WithHTTPClient(hc),
			// The email worker retries a failed send through NATS. The SDK's own
			// two retries would send up to three times per delivery, and their
			// backoff runs into the worker's processing timeout.
			option.WithMaxRetries(0),
		),
	}, nil
}

// keepRedirects makes a redirect the answer. Go would follow a redirected POST
// as a GET, whose answer says nothing about the send, and it parses the Location
// before CheckRedirect could refuse to follow, failing the request with no
// response when it can't, which reads as a lost connection. A redirect without a
// Location comes back from Go as it is, so its status decides.
type keepRedirects struct{ next http.RoundTripper }

func (t keepRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp.StatusCode/100 == 3 {
		resp.Header.Del("Location")
	}
	return resp, err
}

// Send makes one request. Cloudflare takes no idempotency key, so a redelivered
// job whose first answer was lost sends the email again, as with SES.
func (p *Provider) Send(ctx context.Context, msg emailspec.Message) error {
	params, err := p.params(msg)
	if err != nil {
		return emailspec.NewPermanentError(fmt.Errorf("cloudflare send email: %w", err))
	}
	// A middleware keeps the response: the SDK drops it when the deadline passes
	// after it came, and the status still decides. Given a []byte, the SDK hands
	// over the body as it came.
	var (
		resp *http.Response
		body []byte
	)
	keep := option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		r, sendErr := next(req)
		resp = r
		return r, sendErr
	})
	_, err = p.sending.Send(ctx, params, keep, option.WithResponseBodyInto(&body))
	if resp == nil {
		// No answer: a lost connection or a timeout.
		return p.redact(fmt.Errorf("cloudflare send email: %w", err))
	}
	// The SDK leaves the body open when the deadline passed before it read it.
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		var ans answer
		if err != nil || json.Unmarshal(body, &ans) != nil {
			// Cloudflare took the request, so a retry would likely send it twice.
			return emailspec.NewPermanentError(errors.New("cloudflare send email: unreadable answer"))
		}
		return accepted(ans, msg.To)
	}
	// The SDK reads only 4xx and 5xx as errors, so a redirect, refused rather
	// than followed, ends here too.
	refusal := p.redact(fmt.Errorf("cloudflare send email: HTTP %d%s", resp.StatusCode, describe(err)))
	if retryable(resp.StatusCode) {
		return refusal
	}
	return emailspec.NewPermanentError(refusal)
}

// params builds the request. The SDK's helper for setting a field lives in its
// root package, so each field's Value and Present are set here instead.
func (p *Provider) params(msg emailspec.Message) (email_sending.EmailSendingSendParams, error) {
	var params email_sending.EmailSendingSendParams
	from, err := mail.ParseAddress(msg.From)
	if err != nil {
		return params, fmt.Errorf("from address: %w", err)
	}
	params.AccountID.Value, params.AccountID.Present = p.accountID, true
	params.From.Value, params.From.Present = fromAddress(from), true
	params.To.Value, params.To.Present = shared.UnionString(msg.To), true
	params.Subject.Value, params.Subject.Present = msg.Subject, true
	if msg.HTMLBody != "" {
		params.HTML.Value, params.HTML.Present = msg.HTMLBody, true
	}
	if msg.TextBody != "" {
		params.Text.Value, params.Text.Present = msg.TextBody, true
	}
	if msg.ReplyTo != "" {
		replyTo, err := mail.ParseAddress(msg.ReplyTo)
		if err != nil {
			return params, fmt.Errorf("reply-to address: %w", err)
		}
		params.ReplyTo.Value, params.ReplyTo.Present = replyToAddress(replyTo), true
	}
	if headers := msg.UnsubscribeHeaders(); headers != nil {
		params.Headers.Value, params.Headers.Present = headers, true
	}
	return params, nil
}

// Cloudflare's string form of an address is documented as the address only, so
// a display name, which Resend and SES accept inside the string, goes as an
// object instead.
func fromAddress(addr *mail.Address) email_sending.EmailSendingSendParamsFromUnion {
	if addr.Name == "" {
		return shared.UnionString(addr.Address)
	}
	var named email_sending.EmailSendingSendParamsFromEmailSendingEmailAddressObject
	named.Address.Value, named.Address.Present = addr.Address, true
	named.Name.Value, named.Name.Present = addr.Name, true
	return named
}

func replyToAddress(addr *mail.Address) email_sending.EmailSendingSendParamsReplyToUnion {
	if addr.Name == "" {
		return shared.UnionString(addr.Address)
	}
	var named email_sending.EmailSendingSendParamsReplyToEmailSendingEmailAddressObject
	named.Address.Value, named.Address.Present = addr.Address, true
	named.Name.Value, named.Name.Present = addr.Name, true
	return named
}

// answer is Cloudflare's reply to a send, which the adapter decodes with
// json.Unmarshal. That refuses a field of the wrong type and any text after the
// reply, where the SDK's own types read such a field as missing, so a bounce
// list sent as text would count as no bounce, and its decoder stops at the end
// of the first value. The SDK doesn't read success either, which Cloudflare's
// schema makes true on every 2xx.
type answer struct {
	Success bool `json:"success"`
	Result  struct {
		MessageID            string   `json:"message_id"`
		Delivered            []string `json:"delivered"`
		Queued               []string `json:"queued"`
		PermanentBounces     []string `json:"permanent_bounces"`
		SuppressedRecipients []string `json:"suppressed_recipients"`
	} `json:"result"`
}

// accepted reads a 2xx answer, which means Cloudflare took the request, not
// that the email will arrive. pug sends one recipient per message, so a bounce
// or suppression of any address fails the send, while only the recipient's own
// address counts as delivered or queued.
func accepted(ans answer, to string) error {
	var reason string
	switch {
	case !ans.Success:
		reason = "answer reports a failure"
	case ans.Result.MessageID == "":
		reason = "answer has no message id"
	case len(ans.Result.PermanentBounces) > 0:
		reason = "recipient bounced permanently"
	case len(ans.Result.SuppressedRecipients) > 0:
		reason = "recipient is suppressed"
	case !listed(ans.Result.Delivered, to) && !listed(ans.Result.Queued, to):
		reason = "answer lists the recipient as neither delivered nor queued"
	default:
		return nil
	}
	return emailspec.NewPermanentError(errors.New("cloudflare send email: " + reason))
}

// listed reports whether addrs holds the recipient's address. Mail servers
// ignore an address's case, and Cloudflare may change it.
func listed(addrs []string, to string) bool {
	return slices.ContainsFunc(addrs, func(addr string) bool { return strings.EqualFold(addr, to) })
}

// describe lists Cloudflare's error codes and messages, or nothing for an answer
// that wasn't Cloudflare's, such as an edge error page.
func describe(err error) string {
	var apiErr *email_sending.Error
	if !errors.As(err, &apiErr) || len(apiErr.Errors) == 0 {
		return ""
	}
	parts := make([]string, len(apiErr.Errors))
	for i, e := range apiErr.Errors {
		parts[i] = fmt.Sprintf("%d %s", e.Code, e.Message)
	}
	return ": " + strings.Join(parts, "; ")
}

// redact replaces the API token in an error that quotes Go's or Cloudflare's
// text, since the email worker logs it. Neither has a reason to quote the
// token, so an error without it keeps what it wraps.
func (p *Provider) redact(err error) error {
	if !strings.Contains(err.Error(), p.token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), p.token, "[redacted]"))
}

// retryable reports whether a refused send can succeed later: 409 is setup
// still in progress, 429 a rate or daily limit.
func retryable(status int) bool {
	return status == http.StatusConflict || status == http.StatusTooManyRequests || status >= 500
}
