package ses

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	sesv2types "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	emailspec "github.com/pug-sh/pug/internal/core/email/spec"
)

func TestProviderSendBuildsSESRequest(t *testing.T) {
	fake := &fakeSender{
		output: &sesv2.SendEmailOutput{
			MessageId: stringPtr("message-123"),
		},
	}
	provider := &Provider{client: fake}

	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com",
		ReplyTo:  "support@example.com",
		To:       "user@example.com",
		Subject:  "Verify your email",
		HTMLBody: "<p>Hello</p>",
		TextBody: "Hello",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if fake.input == nil {
		t.Fatal("expected SendEmail input")
	}
	if got := *fake.input.FromEmailAddress; got != "noreply@example.com" {
		t.Fatalf("FromEmailAddress = %q", got)
	}
	if got := fake.input.Destination.ToAddresses; len(got) != 1 || got[0] != "user@example.com" {
		t.Fatalf("ToAddresses = %#v", got)
	}
	if got := fake.input.ReplyToAddresses; len(got) != 1 || got[0] != "support@example.com" {
		t.Fatalf("ReplyToAddresses = %#v", got)
	}
	if got := *fake.input.Content.Simple.Subject.Data; got != "Verify your email" {
		t.Fatalf("Subject.Data = %q", got)
	}
	if got := *fake.input.Content.Simple.Body.Html.Data; got != "<p>Hello</p>" {
		t.Fatalf("Body.Html.Data = %q", got)
	}
	if got := *fake.input.Content.Simple.Body.Text.Data; got != "Hello" {
		t.Fatalf("Body.Text.Data = %q", got)
	}
}

// A mail app shows its own unsubscribe button only for an email with both
// headers. A sign-in email has no unsubscribe link, so it must get neither.
func TestProviderSendUnsubscribeHeaders(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want []sesv2types.MessageHeader
	}{
		{"link", "https://api.example.com/u?token=t", []sesv2types.MessageHeader{
			{Name: stringPtr("List-Unsubscribe"), Value: stringPtr("<https://api.example.com/u?token=t>")},
			{Name: stringPtr("List-Unsubscribe-Post"), Value: stringPtr("List-Unsubscribe=One-Click")},
		}},
		{"no link", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSender{output: &sesv2.SendEmailOutput{MessageId: stringPtr("message-123")}}
			provider := &Provider{client: fake}
			err := provider.Send(context.Background(), emailspec.Message{
				From:           "noreply@example.com",
				To:             "user@example.com",
				Subject:        "Subject",
				HTMLBody:       "<p>Hello</p>",
				TextBody:       "Hello",
				UnsubscribeURL: tc.url,
			})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			if got := fake.input.Content.Simple.Headers; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Headers = %s, want %s", headerText(got), headerText(tc.want))
			}
		})
	}
}

// An invite's subject holds the org's name, which can have an accent. SES reads
// text as 7-bit ASCII unless told otherwise.
func TestProviderSendMarksTextAsUTF8(t *testing.T) {
	fake := &fakeSender{output: &sesv2.SendEmailOutput{MessageId: stringPtr("message-123")}}
	provider := &Provider{client: fake}
	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com",
		To:       "user@example.com",
		Subject:  "Join Caf\u00e9",
		HTMLBody: "<p>Join Caf\u00e9</p>",
		TextBody: "Join Caf\u00e9 on Pug",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	simple := fake.input.Content.Simple
	for _, part := range []struct {
		name string
		got  *sesv2types.Content
		want string
	}{
		{"subject", simple.Subject, "Join Caf\u00e9"},
		{"HTML body", simple.Body.Html, "<p>Join Caf\u00e9</p>"},
		{"text body", simple.Body.Text, "Join Caf\u00e9 on Pug"},
	} {
		if part.got.Charset == nil || *part.got.Charset != "UTF-8" {
			t.Errorf("%s: no UTF-8 charset", part.name)
		}
		if *part.got.Data != part.want {
			t.Errorf("%s = %q, want %q", part.name, *part.got.Data, part.want)
		}
	}
}

// Each attempt whose answer is lost is one more copy, since SES can't tell a
// repeat. So the client must leave trying again to whoever sends the email.
func TestProviderSendTriesOnce(t *testing.T) {
	cases := []struct {
		name   string
		answer http.HandlerFunc
	}{
		{"the answer is lost", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{"SES fails", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }},
		{"SES is busy", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				tc.answer(w, r)
			}))
			t.Cleanup(server.Close)
			t.Setenv("AWS_ENDPOINT_URL", server.URL)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

			provider, err := New(t.Context(), Config{Region: "us-east-1"})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = provider.Send(t.Context(), emailspec.Message{
				From:     "noreply@example.com",
				To:       "user@example.com",
				Subject:  "Subject",
				HTMLBody: "<p>Hello</p>",
				TextBody: "Hello",
			})
			if err == nil || emailspec.IsPermanentError(err) {
				t.Errorf("Send error = %v, want one that can be tried again", err)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("SES got %d requests, want 1", got)
			}
		})
	}
}

// A project's name reaches the subject, and a line break in one could add a
// header. The service strips them too.
func TestProviderSendStripsLineBreaks(t *testing.T) {
	fake := &fakeSender{output: &sesv2.SendEmailOutput{MessageId: stringPtr("message-123")}}
	provider := &Provider{client: fake}
	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com\r\n",
		ReplyTo:  "support@example.com\n",
		To:       "user@example.com\r",
		Subject:  "Visitors to A\r\nBcc: x fell",
		HTMLBody: "<p>Hello</p>",
		TextBody: "Hello",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	for _, field := range []struct{ name, got, want string }{
		{"subject", *fake.input.Content.Simple.Subject.Data, "Visitors to ABcc: x fell"},
		{"from", *fake.input.FromEmailAddress, "noreply@example.com"},
		{"to", fake.input.Destination.ToAddresses[0], "user@example.com"},
		{"reply to", fake.input.ReplyToAddresses[0], "support@example.com"},
	} {
		if field.got != field.want {
			t.Errorf("%s = %q, want %q", field.name, field.got, field.want)
		}
	}
}

// SES returning a 200 with an absent or empty MessageId is anomalous; treating it
// as transient would cause the worker to retry on a class of broken responses
// that the next attempt won't fix.
func TestProviderSendEmptyMessageIDIsPermanent(t *testing.T) {
	cases := []struct {
		name   string
		output *sesv2.SendEmailOutput
	}{
		{"nil_message_id", &sesv2.SendEmailOutput{MessageId: nil}},
		{"empty_string_message_id", &sesv2.SendEmailOutput{MessageId: stringPtr("")}},
		{"nil_output", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := &Provider{client: &fakeSender{output: tc.output}}
			err := provider.Send(context.Background(), emailspec.Message{
				From: "noreply@example.com", To: "user@example.com",
				Subject: "x", HTMLBody: "<p>x</p>", TextBody: "x",
			})
			if err == nil {
				t.Fatal("expected error on empty response")
			}
			if !emailspec.IsPermanentError(err) {
				t.Fatalf("expected permanent error so worker DLQs, got %v", err)
			}
		})
	}
}

func TestProviderSendWrapsPermanentErrors(t *testing.T) {
	provider := &Provider{
		client: &fakeSender{
			err: &sesv2types.MessageRejected{Message: stringPtr("rejected")},
		},
	}

	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com",
		To:       "user@example.com",
		Subject:  "Verify your email",
		HTMLBody: "<p>Hello</p>",
		TextBody: "Hello",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !emailspec.IsPermanentError(err) {
		t.Fatalf("expected permanent error, got %T: %v", err, err)
	}
}

func TestProviderSendKeepsTransientErrorsRetryable(t *testing.T) {
	provider := &Provider{
		client: &fakeSender{
			err: errors.New("timeout"),
		},
	}

	err := provider.Send(context.Background(), emailspec.Message{
		From:     "noreply@example.com",
		To:       "user@example.com",
		Subject:  "Verify your email",
		HTMLBody: "<p>Hello</p>",
		TextBody: "Hello",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if emailspec.IsPermanentError(err) {
		t.Fatalf("expected retryable error, got %T: %v", err, err)
	}
}

func TestNewLoadsAWSConfig(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")

	provider, err := New(context.Background(), Config{Region: "us-east-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if provider == nil || provider.client == nil {
		t.Fatal("expected provider client")
	}
}

type fakeSender struct {
	input  *sesv2.SendEmailInput
	output *sesv2.SendEmailOutput
	err    error
}

func (f *fakeSender) SendEmail(_ context.Context, input *sesv2.SendEmailInput, _ ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error) {
	f.input = input
	return f.output, f.err
}

func stringPtr(v string) *string {
	return &v
}

// headerText prints headers by value, since %v shows their pointers.
func headerText(headers []sesv2types.MessageHeader) string {
	if headers == nil {
		return "nil"
	}
	var b strings.Builder
	for _, h := range headers {
		fmt.Fprintf(&b, "[%s: %s]", *h.Name, *h.Value)
	}
	return b.String()
}
