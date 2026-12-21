// Package cloudflare sends email through Cloudflare Email Sending's REST API.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strings"

	emailspec "github.com/pug-sh/pug/internal/core/email/spec"
	"github.com/pug-sh/pug/internal/httpx"
)

type Config struct {
	AccountID string `env:"PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID"`
	APIToken  string `env:"PUG_CLOUDFLARE_EMAIL_API_TOKEN"`
}

type Provider struct {
	endpoint string
	token    string
	http     *http.Client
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
	// A redirected POST is followed as a GET, whose answer says nothing about the send.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Provider{
		endpoint: "https://api.cloudflare.com/client/v4/accounts/" + url.PathEscape(accountID) + "/email/sending/send",
		token:    token,
		http:     hc,
	}, nil
}

// Send makes one request. Cloudflare takes no idempotency key, so a redelivered
// job whose first answer was lost sends the email again, as with SES.
func (p *Provider) Send(ctx context.Context, msg emailspec.Message) error {
	payload, err := encode(msg)
	if err != nil {
		return emailspec.NewPermanentError(fmt.Errorf("cloudflare send email: %w", err))
	}
	// A bytes.Reader gives the request a length; Cloudflare refuses one without.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return emailspec.NewPermanentError(fmt.Errorf("cloudflare send email: %w", err))
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare send email: %w", err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	var ans answer
	// Cloudflare's own answer, not an edge or proxy error page.
	decoded := readErr == nil && json.Unmarshal(raw, &ans) == nil
	if resp.StatusCode/100 == 2 {
		return accepted(decoded, ans)
	}
	err = fmt.Errorf("cloudflare send email: HTTP %d%s", resp.StatusCode, ans.describe())
	if retryable(resp.StatusCode) {
		return err
	}
	return emailspec.NewPermanentError(err)
}

// maxAnswerBytes bounds what is read of an answer; Cloudflare's are a few
// hundred bytes.
const maxAnswerBytes = 64 << 10

type answer struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result *struct {
		MessageID            string   `json:"message_id"`
		PermanentBounces     []string `json:"permanent_bounces"`
		SuppressedRecipients []string `json:"suppressed_recipients"`
	} `json:"result"`
}

// describe lists Cloudflare's error codes and messages, or nothing for an answer
// that wasn't Cloudflare's.
func (a answer) describe() string {
	if len(a.Errors) == 0 {
		return ""
	}
	parts := make([]string, len(a.Errors))
	for i, e := range a.Errors {
		parts[i] = fmt.Sprintf("%d %s", e.Code, e.Message)
	}
	return ": " + strings.Join(parts, "; ")
}

// accepted reads a 2xx answer, which means Cloudflare took the request, not
// that the email will arrive. pug sends one recipient per message, so any
// address in the bounce or suppression list is that recipient.
func accepted(decoded bool, ans answer) error {
	var reason string
	switch {
	case !decoded:
		reason = "unreadable answer"
	case !ans.Success:
		reason = "answer not successful" + ans.describe()
	case ans.Result == nil || ans.Result.MessageID == "":
		reason = "answer has no message id"
	case len(ans.Result.PermanentBounces) > 0:
		reason = "recipient bounced permanently"
	case len(ans.Result.SuppressedRecipients) > 0:
		reason = "recipient is suppressed"
	default:
		return nil
	}
	return emailspec.NewPermanentError(errors.New("cloudflare send email: " + reason))
}

// retryable reports whether a refused send can succeed later: 409 is setup
// still in progress, 429 a rate or daily limit.
func retryable(status int) bool {
	return status == http.StatusConflict || status == http.StatusTooManyRequests || status >= 500
}

type sendRequest struct {
	From    mailbox  `json:"from"`
	To      string   `json:"to"`
	Subject string   `json:"subject"`
	HTML    string   `json:"html,omitempty"`
	Text    string   `json:"text,omitempty"`
	ReplyTo *mailbox `json:"reply_to,omitempty"`
}

func encode(msg emailspec.Message) ([]byte, error) {
	from, err := parseMailbox(msg.From)
	if err != nil {
		return nil, fmt.Errorf("from address: %w", err)
	}
	body := sendRequest{From: from, To: msg.To, Subject: msg.Subject, HTML: msg.HTMLBody, Text: msg.TextBody}
	if msg.ReplyTo != "" {
		replyTo, err := parseMailbox(msg.ReplyTo)
		if err != nil {
			return nil, fmt.Errorf("reply-to address: %w", err)
		}
		body.ReplyTo = &replyTo
	}
	return json.Marshal(body)
}

// mailbox is an address as Cloudflare takes it. Its string form is documented as
// an address only, so a display name, which Resend and SES accept inside the
// string, goes as an object instead.
type mailbox mail.Address

func parseMailbox(s string) (mailbox, error) {
	addr, err := mail.ParseAddress(s)
	if err != nil {
		return mailbox{}, err
	}
	return mailbox(*addr), nil
}

func (m mailbox) MarshalJSON() ([]byte, error) {
	if m.Name == "" {
		return json.Marshal(m.Address)
	}
	return json.Marshal(struct {
		Address string `json:"address"`
		Name    string `json:"name"`
	}{m.Address, m.Name})
}
