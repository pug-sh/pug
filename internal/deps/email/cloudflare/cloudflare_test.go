package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	emailspec "github.com/pug-sh/pug/internal/core/email/spec"
)

const (
	testAccountID = "acct-123"
	testToken     = "tok-abc"
	testEndpoint  = "https://api.cloudflare.com/client/v4/accounts/acct-123/email/sending/send"
	okBody        = `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":["test@example.com"],"permanent_bounces":[],"queued":[],"suppressed_recipients":[]}}`
)

func TestNewRequiresAccountIDAndToken(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantVar string
	}{
		{"neither", Config{}, "PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID"},
		{"account only", Config{AccountID: "a"}, "PUG_CLOUDFLARE_EMAIL_API_TOKEN"},
		{"token only", Config{APIToken: "t"}, "PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID"},
		{"blank account", Config{AccountID: " ", APIToken: "t"}, "PUG_CLOUDFLARE_EMAIL_ACCOUNT_ID"},
		{"blank token", Config{AccountID: "a", APIToken: "\n"}, "PUG_CLOUDFLARE_EMAIL_API_TOKEN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if err == nil {
				t.Fatal("New succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.wantVar) {
				t.Fatalf("error %q does not name %s", err, tc.wantVar)
			}
		})
	}
}

func TestProviderSendBuildsRequest(t *testing.T) {
	var got *http.Request
	var body []byte
	provider := newTestProvider(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		got = req
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		return jsonResponse(http.StatusOK, okBody), nil
	}))

	msg := testMessage()
	msg.IdempotencyKey = "dispatch-1"
	if err := provider.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if got.Method != http.MethodPost {
		t.Fatalf("method = %s, want POST", got.Method)
	}
	if got.URL.String() != testEndpoint {
		t.Fatalf("url = %s, want %s", got.URL, testEndpoint)
	}
	if h := got.Header.Get("Authorization"); h != "Bearer tok-abc" {
		t.Fatalf("Authorization = %q", h)
	}
	if h := got.Header.Get("Content-Type"); h != "application/json" {
		t.Fatalf("Content-Type = %q", h)
	}
	// Cloudflare refuses a body without a length (10201 no_content_length).
	if got.ContentLength <= 0 || got.ContentLength != int64(len(body)) {
		t.Fatalf("ContentLength = %d for a %d-byte body", got.ContentLength, len(body))
	}
	want := map[string]any{
		"from":    "noreply@example.com",
		"to":      "test@example.com",
		"subject": "Subject",
		"html":    "<p>hi</p>",
		"text":    "hi",
	}
	if decoded := decodeBody(t, body); !reflect.DeepEqual(decoded, want) {
		t.Fatalf("body = %v, want %v", decoded, want)
	}
}

// A mail app shows its own unsubscribe button only for an email with both
// headers. A sign-in email has no unsubscribe link, so it must get neither.
func TestProviderSendUnsubscribeHeaders(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want any
	}{
		{"link", "https://api.example.com/u?token=t", map[string]any{
			"List-Unsubscribe":      "<https://api.example.com/u?token=t>",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		}},
		{"no link", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			provider := newTestProvider(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var err error
				if body, err = io.ReadAll(req.Body); err != nil {
					return nil, err
				}
				return jsonResponse(http.StatusOK, okBody), nil
			}))
			msg := testMessage()
			msg.UnsubscribeURL = tc.url
			if err := provider.Send(context.Background(), msg); err != nil {
				t.Fatalf("Send: %v", err)
			}
			got, present := decodeBody(t, body)["headers"]
			if present != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("headers = %v (present: %v), want %v", got, present, tc.want)
			}
		})
	}
}

// Secrets mounted from files often end in a newline, which would make every
// request carry an invalid header.
func TestProviderSendTrimsConfig(t *testing.T) {
	var got *http.Request
	provider, err := newProvider(Config{AccountID: " acct-123\n", APIToken: "tok-abc\n"}, &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			got = req
			return jsonResponse(http.StatusOK, okBody), nil
		}),
	})
	if err != nil {
		t.Fatalf("newProvider: %v", err)
	}
	if err := provider.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got.URL.String() != testEndpoint {
		t.Fatalf("url = %s, want %s", got.URL, testEndpoint)
	}
	if h := got.Header.Get("Authorization"); h != "Bearer tok-abc" {
		t.Fatalf("Authorization = %q", h)
	}
}

func TestProviderSendNamedAddresses(t *testing.T) {
	cases := []struct {
		name        string
		from        string
		replyTo     string
		wantFrom    any
		wantReplyTo any
	}{
		{
			name:     "quoted name with a comma",
			from:     `"Pug, Inc." <noreply@pug.sh>`,
			wantFrom: map[string]any{"address": "noreply@pug.sh", "name": "Pug, Inc."},
		},
		{
			name:        "named reply-to",
			from:        "noreply@pug.sh",
			replyTo:     "Support <help@pug.sh>",
			wantFrom:    "noreply@pug.sh",
			wantReplyTo: map[string]any{"address": "help@pug.sh", "name": "Support"},
		},
		{
			name:        "bare reply-to",
			from:        "noreply@pug.sh",
			replyTo:     "help@pug.sh",
			wantFrom:    "noreply@pug.sh",
			wantReplyTo: "help@pug.sh",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			provider := newTestProvider(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var err error
				if body, err = io.ReadAll(req.Body); err != nil {
					return nil, err
				}
				return jsonResponse(http.StatusOK, okBody), nil
			}))
			msg := testMessage()
			msg.From = tc.from
			msg.ReplyTo = tc.replyTo
			if err := provider.Send(context.Background(), msg); err != nil {
				t.Fatalf("Send: %v", err)
			}
			decoded := decodeBody(t, body)
			if !reflect.DeepEqual(decoded["from"], tc.wantFrom) {
				t.Fatalf("from = %v, want %v", decoded["from"], tc.wantFrom)
			}
			replyTo, present := decoded["reply_to"]
			if tc.wantReplyTo == nil {
				if present {
					t.Fatalf("reply_to = %v, want it absent", replyTo)
				}
				return
			}
			if !reflect.DeepEqual(replyTo, tc.wantReplyTo) {
				t.Fatalf("reply_to = %v, want %v", replyTo, tc.wantReplyTo)
			}
		})
	}
}

// An address that doesn't parse is configuration, so no retry can fix it and
// nothing should reach Cloudflare.
func TestProviderSendInvalidAddressIsPermanent(t *testing.T) {
	cases := []struct {
		name    string
		from    string
		replyTo string
	}{
		{"from", "not an address", ""},
		{"reply-to", "noreply@pug.sh", "not an address"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				called = true
				return jsonResponse(http.StatusOK, okBody), nil
			}))
			msg := testMessage()
			msg.From = tc.from
			msg.ReplyTo = tc.replyTo
			err := provider.Send(context.Background(), msg)
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("err = %v, want a permanent error", err)
			}
			if called {
				t.Fatal("the request was sent")
			}
		})
	}
}

// The NATS email worker retries a plain error and dead-letters a permanent
// one, so each of Cloudflare's documented answers must land on the right side.
func TestProviderSendClassifiesStatuses(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		body          string
		wantPermanent bool
		wantInError   string
	}{
		{"invalid request", 400, envelope(10001, "email.sending.error.invalid_request_schema"), true, "10001 email.sending.error.invalid_request_schema"},
		{"suppressed recipient", 400, envelope(10205, "email.sending.error.email.recipient_suppressed"), true, "10205 email.sending.error.email.recipient_suppressed"},
		{"bad token", 401, envelope(10101, "email.sending.error.authentication.unauthorized"), true, "10101 email.sending.error.authentication.unauthorized"},
		{"sender not configured", 403, envelope(10204, "email.sending.error.email.sender_not_configured"), true, "10204 email.sending.error.email.sender_not_configured"},
		{"verified recipients only", 403, envelope(10208, "email.sending.error.email.recipient_plan_restricted"), true, "10208 email.sending.error.email.recipient_plan_restricted"},
		{"not found", 404, envelope(10000, "email.sending.error.not_found"), true, "10000 email.sending.error.not_found"},
		{"setup in progress", 409, envelope(10206, "email.sending.error.email.sending_not_ready"), false, "10206 email.sending.error.email.sending_not_ready"},
		{"throttled", 429, envelope(10004, "email.sending.error.throttled"), false, "10004 email.sending.error.throttled"},
		{"internal error", 500, envelope(10002, "email.sending.error.internal_server"), false, "10002 email.sending.error.internal_server"},
		{"auth upstream down", 503, envelope(10100, "email.sending.error.authentication.upstream"), false, "10100 email.sending.error.authentication.upstream"},
		{"edge error page", 502, "<html>bad gateway</html>", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(tc.status, tc.body), nil
			}))
			err := provider.Send(context.Background(), testMessage())
			if err == nil {
				t.Fatal("Send succeeded, want an error")
			}
			if got := emailspec.IsPermanentError(err); got != tc.wantPermanent {
				t.Fatalf("permanent = %v, want %v (err: %v)", got, tc.wantPermanent, err)
			}
			if want := fmt.Sprintf("HTTP %d", tc.status); !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not contain %q", err, want)
			}
			if !strings.Contains(err.Error(), tc.wantInError) {
				t.Fatalf("error %q does not contain %q", err, tc.wantInError)
			}
			if strings.Contains(err.Error(), "<html>") {
				t.Fatalf("error %q carries the response page", err)
			}
		})
	}
}

// Go would follow a redirect as a GET, whose answer says nothing about the send.
func TestProviderSendRefusesRedirects(t *testing.T) {
	cases := map[string]struct{ location, body string }{
		"empty body": {"https://elsewhere.example/", ""},
		// The SDK reads only 4xx and 5xx as errors, so a redirect whose body
		// looks like a sent email must still fail.
		"success-shaped body": {"https://elsewhere.example/", okBody},
		// Go parses a Location before deciding whether to follow it, and fails
		// the request with no response when it can't.
		"unparsable location": {"%zz", okBody},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				resp := jsonResponse(http.StatusFound, tc.body)
				resp.Header.Set("Location", tc.location)
				return resp, nil
			}))
			err := provider.Send(context.Background(), testMessage())
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("err = %v, want a permanent error", err)
			}
			if calls != 1 {
				t.Fatalf("transport called %d times, want 1", calls)
			}
		})
	}
}

// The email worker owns retries: NATS redelivers a job whose send failed with a
// plain error. A Send that retried on its own could email someone up to three
// times per delivery, with no idempotency key to dedupe them.
func TestProviderSendMakesOneRequest(t *testing.T) {
	cases := map[string]roundTripFunc{
		"server error": func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusServiceUnavailable, envelope(10100, "email.sending.error.authentication.upstream")), nil
		},
		"throttled": func(*http.Request) (*http.Response, error) {
			resp := jsonResponse(http.StatusTooManyRequests, envelope(10004, "email.sending.error.throttled"))
			resp.Header.Set("Retry-After", "0")
			return resp, nil
		},
		"setup in progress": func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusConflict, envelope(10206, "email.sending.error.email.sending_not_ready")), nil
		},
		"connection refused": func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		},
	}
	for name, transport := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			provider := newTestProvider(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return transport(req)
			}))
			if err := provider.Send(context.Background(), testMessage()); err == nil {
				t.Fatal("Send succeeded, want an error")
			}
			if calls != 1 {
				t.Fatalf("transport called %d times, want 1", calls)
			}
		})
	}
}

func TestProviderSendTransportErrorIsRetryable(t *testing.T) {
	provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused")
	}))
	err := provider.Send(context.Background(), testMessage())
	if err == nil {
		t.Fatal("Send succeeded, want an error")
	}
	if emailspec.IsPermanentError(err) {
		t.Fatalf("a connection failure must stay retryable, got %v", err)
	}
}

func TestProviderSendAcceptedOutcomes(t *testing.T) {
	cases := map[string]string{
		"delivered": okBody,
		"queued":    `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":[],"permanent_bounces":[],"queued":["test@example.com"],"suppressed_recipients":[]}}`,
		// Mail servers ignore an address's case, and Cloudflare may change it.
		"delivered in another case": `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":["Test@Example.com"],"permanent_bounces":[],"queued":[],"suppressed_recipients":[]}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, body), nil
			}))
			if err := provider.Send(context.Background(), testMessage()); err != nil {
				t.Fatalf("Send: %v", err)
			}
		})
	}
}

// A 200 means Cloudflare took the request, not that the email will arrive. pug
// sends one recipient per message, so any address in the bounce or suppression
// list is that recipient, whatever its case.
func TestProviderSendRejectedSuccessBodies(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty message id", `{"success":true,"errors":[],"messages":[],"result":{"message_id":"","delivered":["test@example.com"],"permanent_bounces":[],"queued":[],"suppressed_recipients":[]}}`},
		{"no result", `{"success":true,"errors":[],"messages":[],"result":null}`},
		{"not successful", envelope(10002, "email.sending.error.internal_server")},
		// Cloudflare documents a failure only with an error status, but the SDK
		// doesn't read success at all.
		{"not successful with a message id", `{"success":false,"errors":[{"code":10002,"message":"email.sending.error.internal_server"}],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":["test@example.com"],"permanent_bounces":[],"queued":[],"suppressed_recipients":[]}}`},
		{"not json", "not json"},
		// The SDK's decoder stops at the end of the first JSON value.
		{"text after the answer", okBody + " not json"},
		{"bounced", bouncedBody},
		{"suppressed", `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":[],"permanent_bounces":[],"queued":[],"suppressed_recipients":["test@example.com"]}}`},
		// Cloudflare documents a status for each recipient.
		{"recipient in no list", `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":[],"permanent_bounces":[],"queued":[],"suppressed_recipients":[]}}`},
		{"another address delivered", `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":["other@example.com"],"permanent_bounces":[],"queued":[],"suppressed_recipients":[]}}`},
		// The SDK's own types read a field of the wrong type as missing, which
		// would hide the bounce.
		{"bounce list not a list", `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":["test@example.com"],"permanent_bounces":"test@example.com","queued":[],"suppressed_recipients":[]}}`},
		{"suppression list not a list", `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":["test@example.com"],"permanent_bounces":[],"queued":[],"suppressed_recipients":"test@example.com"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, tc.body), nil
			}))
			err := provider.Send(context.Background(), testMessage())
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("err = %v, want a permanent error", err)
			}
		})
	}
}

// The worker's deadline can pass after Cloudflare answers and before the SDK
// looks at the answer, and the SDK then returns the deadline's error alone.
func TestProviderSendKeepsAnswerPastDeadline(t *testing.T) {
	cases := map[string]*http.Response{
		"refused": jsonResponse(http.StatusBadRequest, envelope(10001, "email.sending.error.invalid_request_schema")),
		// Cloudflare took the request, so a retry would likely send it twice.
		"accepted": jsonResponse(http.StatusOK, okBody),
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider := newTestProvider(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				cancel()
				return resp, nil
			}))
			err := provider.Send(ctx, testMessage())
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("err = %v, want a permanent error", err)
			}
		})
	}
}

func TestProviderSendErrorsOmitToken(t *testing.T) {
	cases := map[string]roundTripFunc{
		"refused": func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, envelope(10101, "email.sending.error.authentication.unauthorized")), nil
		},
		"server error": func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusInternalServerError, envelope(10002, "email.sending.error.internal_server")), nil
		},
		"transport": func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		},
		// Neither Go nor Cloudflare has a reason to quote the token, but the
		// adapter copies their text into its errors.
		"transport error quoting the token": func(*http.Request) (*http.Response, error) {
			return nil, errors.New("proxy refused Bearer " + testToken)
		},
		"refusal quoting the token": func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusBadRequest, envelope(10001, "bad token "+testToken)), nil
		},
		"bounced": func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, bouncedBody), nil
		},
	}
	for name, transport := range cases {
		t.Run(name, func(t *testing.T) {
			err := newTestProvider(t, transport).Send(context.Background(), testMessage())
			if err == nil {
				t.Fatal("Send succeeded, want an error")
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("error %q carries the API token", err)
			}
		})
	}
}

// bouncedBody lists the recipient under another case, as a mail server may.
const bouncedBody = `{"success":true,"errors":[],"messages":[],"result":{"message_id":"<m1@example.com>","delivered":[],"permanent_bounces":["Test@Example.com"],"queued":[],"suppressed_recipients":[]}}`

func envelope(code int, message string) string {
	return fmt.Sprintf(`{"success":false,"errors":[{"code":%d,"message":%q}],"messages":[],"result":null}`, code, message)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func newTestProvider(t *testing.T, transport http.RoundTripper) *Provider {
	t.Helper()
	provider, err := newProvider(Config{AccountID: testAccountID, APIToken: testToken}, &http.Client{Transport: transport})
	if err != nil {
		t.Fatalf("newProvider: %v", err)
	}
	return provider
}

func testMessage() emailspec.Message {
	return emailspec.Message{
		From:     "noreply@example.com",
		To:       "test@example.com",
		Subject:  "Subject",
		HTMLBody: "<p>hi</p>",
		TextBody: "hi",
	}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	return decoded
}
