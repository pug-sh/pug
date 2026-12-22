package resend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	emailspec "github.com/pug-sh/pug/internal/core/email/spec"
	resendsdk "github.com/resend/resend-go/v3"
)

func TestNewRequiresAPIKey(t *testing.T) {
	_, err := New(Config{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "API key is required") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestProviderSendWrapsClientErrorsAsPermanent(t *testing.T) {
	provider := newTestProvider(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusUnauthorized, `{"message":"invalid api key"}`), nil
	}))

	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com",
		To:       "test@example.com",
		Subject:  "Subject",
		TextBody: "body",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !emailspec.IsPermanentError(err) {
		t.Fatalf("expected permanent error, got %T: %v", err, err)
	}
}

// TestProviderSendEmptyResponseIsPermanent pins resend.go:53. A 200 with an
// empty id is anomalous, likely an API surface drift or a proxy stripping
// the body. Retrying won't help, so the worker must DLQ.
func TestProviderSendEmptyResponseIsPermanent(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty_id", `{"id":""}`},
		{"absent_id", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestProvider(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, tc.body), nil
			}))
			err := provider.Send(context.Background(), emailspec.Message{
				From:     "noreply@example.com",
				To:       "test@example.com",
				Subject:  "Subject",
				TextBody: "body",
			})
			if err == nil {
				t.Fatal("expected error on empty response id")
			}
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("expected permanent error so worker DLQs, got %v", err)
			}
		})
	}
}

// TestProviderSendSplitsIdempotencyConflicts pins the two 409 flavors apart. A
// replay with an identical payload returns the original 200, so a 409 never
// means "already sent": a concurrent send clears on retry, a payload mismatch
// never will, and an unrecognized code falls back to 4xx-is-permanent.
//
// wantMessage also pins that errorNameFromBody restores the body: consuming it
// would leave the SDK decoding nothing and reporting a bare "Conflict".
func TestProviderSendSplitsIdempotencyConflicts(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		permanent   bool
		wantMessage string
	}{
		{
			name:        "concurrent_is_retryable",
			body:        `{"name":"concurrent_idempotent_requests","message":"request in progress"}`,
			permanent:   false,
			wantMessage: "request in progress",
		},
		{
			name:        "payload_mismatch_is_permanent",
			body:        `{"name":"invalid_idempotent_request","message":"same key, different payload"}`,
			permanent:   true,
			wantMessage: "same key, different payload",
		},
		{
			name:        "unknown_code_is_permanent",
			body:        `{"message":"conflict"}`,
			permanent:   true,
			wantMessage: "conflict",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestProvider(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusConflict, tc.body), nil
			}))

			err := provider.Send(context.Background(), emailspec.Message{
				From:           "noreply@example.com",
				To:             "test@example.com",
				Subject:        "Subject",
				TextBody:       "body",
				IdempotencyKey: "dispatch-1",
			})
			if err == nil {
				t.Fatal("expected 409 to surface an error")
			}
			if got := emailspec.IsPermanentError(err); got != tc.permanent {
				t.Fatalf("permanent = %v, want %v (err: %v)", got, tc.permanent, err)
			}
			if !strings.Contains(err.Error(), tc.wantMessage) {
				t.Fatalf("error %q lost the provider message %q", err, tc.wantMessage)
			}
		})
	}
}

// TestProviderSendConflictBodyFallbacks pins the classifier's failure modes.
// errorNameFromBody can't tell "not a conflict I know" from "couldn't read the
// body", and both must land on the 4xx-is-permanent default rather than the
// retry branch: an unbounded retry on an unreadable body would just spin.
func TestProviderSendConflictBodyFallbacks(t *testing.T) {
	cases := []struct {
		name string
		body io.ReadCloser
	}{
		{"not_json", io.NopCloser(strings.NewReader("<html>gateway conflict</html>"))},
		{"unreadable", io.NopCloser(errReader{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestProvider(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				resp := jsonResponse(http.StatusConflict, "")
				resp.Body = tc.body
				return resp, nil
			}))

			err := provider.Send(context.Background(), emailspec.Message{
				From: "noreply@example.com", To: "test@example.com",
				Subject: "Subject", TextBody: "body", IdempotencyKey: "dispatch-1",
			})
			if err == nil {
				t.Fatal("expected 409 to surface an error")
			}
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("expected permanent error, got %v", err)
			}
		})
	}
}

// TestProviderSendSurvivesTransportError pins that a transport failure, where
// RoundTrip returns a nil response, classifies off a zero status instead of
// dereferencing nil. A panic here would take down the worker.
func TestProviderSendSurvivesTransportError(t *testing.T) {
	provider := newTestProvider(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused")
	}))

	err := provider.Send(context.Background(), emailspec.Message{
		From: "noreply@example.com", To: "test@example.com",
		Subject: "Subject", TextBody: "body", IdempotencyKey: "dispatch-1",
	})
	if err == nil {
		t.Fatal("expected transport error to surface")
	}
	if emailspec.IsPermanentError(err) {
		t.Fatalf("a connection failure must stay retryable, got %v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("body read failed") }

func TestProviderSendKeepsRateLimitsRetryable(t *testing.T) {
	provider := newTestProvider(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusTooManyRequests, `{"message":"rate limited"}`), nil
	}))

	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com",
		To:       "test@example.com",
		Subject:  "Subject",
		TextBody: "body",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if emailspec.IsPermanentError(err) {
		t.Fatalf("expected retryable error, got %T: %v", err, err)
	}
	if !errors.Is(err, resendsdk.ErrRateLimit) {
		t.Fatalf("expected rate limit error, got %v", err)
	}
}

// A mail app shows its own unsubscribe button only for an email with both
// headers. A sign-in email has no link, so it must get neither.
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
			var body map[string]any
			provider := newTestProvider(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				return jsonResponse(http.StatusOK, `{"id":"email-1"}`), nil
			}))
			err := provider.Send(context.Background(), emailspec.Message{
				From:           "noreply@example.com",
				To:             "test@example.com",
				Subject:        "Subject",
				TextBody:       "body",
				UnsubscribeURL: tc.url,
			})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			got, present := body["headers"]
			if present != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("headers = %v (present: %v), want %v", got, present, tc.want)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func newTestProvider(t *testing.T, transport http.RoundTripper) *Provider {
	t.Helper()

	httpClient := &http.Client{Transport: transport}
	client := newClient(newObservedHTTPClient(httpClient), "test-api-key")
	baseURL, err := url.Parse("https://api.test/")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	client.BaseURL = baseURL

	return &Provider{
		client: client,
	}
}

func jsonResponse(statusCode int, body string) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header: http.Header{
			"Content-Type": []string{"application/json"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}
