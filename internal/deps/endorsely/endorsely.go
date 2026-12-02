// Package endorsely reports affiliate conversions to Endorsely's refer API.
package endorsely

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pug-sh/pug/internal/httpx"
)

const (
	referURL = "https://app.endorsely.com/api/public/refer"
	timeout  = 10 * time.Second
	// Endorsely's status for a free sign-up, which it lists as a lead.
	leadStatus = "Signed Up"
)

type Config struct {
	APISecret string `env:"PUG_ENDORSELY_API_SECRET"`
	OrgID     string `env:"PUG_ENDORSELY_ORG_ID"`
}

var (
	// ErrRefused is an answer that Endorsely will not record the call, now or later.
	ErrRefused = errors.New("endorsely: refused")
	// ErrNotRecorded is a call Endorsely did not record and may record if sent again.
	ErrNotRecorded = errors.New("endorsely: not recorded")
	// ErrRateLimited is a 429, which matches ErrNotRecorded too.
	ErrRateLimited = fmt.Errorf("%w: rate limited", ErrNotRecorded)
)

// Error is a call that did not confirm a conversion. It matches ErrRefused or
// ErrNotRecorded when nothing was recorded, and neither when Endorsely may have
// recorded it.
type Error struct {
	// Status is Endorsely's HTTP status, 0 when no answer was read.
	Status  int
	Message string
	outcome error
	cause   error
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return "endorsely: " + e.Message
	}
	return fmt.Sprintf("endorsely: status %d: %s", e.Status, e.Message)
}

func (e *Error) Unwrap() []error {
	var errs []error
	for _, err := range []error{e.outcome, e.cause} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

type Client struct {
	secret string
	orgID  string
	url    string
	http   *http.Client
}

// New returns nil when neither variable is set, which is the program off.
func New(cfg Config) (*Client, error) {
	secret, orgID := strings.TrimSpace(cfg.APISecret), strings.TrimSpace(cfg.OrgID)
	if (secret == "") != (orgID == "") {
		return nil, errors.New("set both PUG_ENDORSELY_API_SECRET and PUG_ENDORSELY_ORG_ID, or neither")
	}
	if secret == "" {
		return nil, nil
	}
	hc := httpx.NewClient(timeout)
	// A redirected POST is followed as a GET, whose answer says nothing about the POST.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{secret: secret, orgID: orgID, url: referURL, http: hc}, nil
}

// Referral is one conversion: a lead when AmountCents is 0, and otherwise a
// payment of AmountCents.
type Referral struct {
	ReferralID  string
	CustomerID  string
	AmountCents int64
}

// Conversion is what Endorsely recorded. CommissionCents is nil when the answer
// carried none.
type Conversion struct {
	ID              string
	CommissionCents *int64
}

// Refer makes one call and never retries it: Endorsely adds up repeated calls, so
// a retry after an unread answer could pay a commission twice.
func (c *Client) Refer(ctx context.Context, r Referral) (Conversion, error) {
	body := map[string]any{
		"referralId":     r.ReferralID,
		"organizationId": c.orgID,
		"customerId":     r.CustomerID,
	}
	if r.AmountCents == 0 {
		body["status"] = leadStatus
	} else {
		body["amount"] = r.AmountCents
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Conversion{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return Conversion{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		e := &Error{Message: err.Error(), cause: err}
		if neverSent(err) {
			e.outcome = ErrNotRecorded
		}
		return Conversion{}, e
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	var res struct {
		Success *bool  `json:"success"`
		Error   string `json:"error"`
		Data    struct {
			ID         json.RawMessage `json:"id"`
			Commission json.RawMessage `json:"commission"`
		} `json:"data"`
	}
	// Endorsely's own answer, not a proxy's or a framework's error page.
	answered := readErr == nil && json.Unmarshal(raw, &res) == nil && res.Success != nil
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if !answered || !*res.Success {
			return Conversion{}, &Error{Status: resp.StatusCode, Message: "answer did not confirm the conversion: " + snippet(string(raw))}
		}
		return Conversion{ID: rawString(res.Data.ID), CommissionCents: rawCents(res.Data.Commission)}, nil
	}

	msg := res.Error
	if msg == "" {
		msg = string(raw)
	}
	e := &Error{Status: resp.StatusCode, Message: snippet(msg)}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		e.outcome = ErrRateLimited
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden,
		resp.StatusCode == http.StatusRequestTimeout:
		e.outcome = ErrNotRecorded
	case resp.StatusCode >= 400 && resp.StatusCode < 500 && answered && !*res.Success:
		e.outcome = ErrRefused
	}
	return Conversion{}, e
}

// neverSent reports a failure before any byte of the request left: no connection
// was made, so Endorsely cannot have recorded it.
func neverSent(err error) bool {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}

func rawString(m json.RawMessage) string {
	var s string
	if json.Unmarshal(m, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(m))
}

func rawCents(m json.RawMessage) *int64 {
	// Unmarshal takes null into a float64 without an error, leaving it 0.
	if string(m) == "null" {
		return nil
	}
	var f float64
	if json.Unmarshal(m, &f) != nil {
		var s string
		if json.Unmarshal(m, &s) != nil {
			return nil
		}
		var err error
		if f, err = strconv.ParseFloat(s, 64); err != nil {
			return nil
		}
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	cents := int64(math.Round(f))
	return &cents
}

// snippet is stored in Postgres, which refuses NUL and invalid UTF-8 in text.
func snippet(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\x00", ""))
	if len(s) > 200 {
		s = s[:200]
	}
	if s = strings.ToValidUTF8(s, ""); s == "" {
		return "(empty body)"
	}
	return s
}
