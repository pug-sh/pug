package storeverify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type providerTransport func(*http.Request) (*http.Response, error)

func (rt providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt(req)
}

func providerResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func assertProviderError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("verification error = %v, want %v", err, want)
	}
	if strings.Contains(err.Error(), "secret-marker") {
		t.Fatal("verification error contains provider-supplied content")
	}
}

func encodeJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestProviderCheckUsesCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()

	key := appleTestKey(t)
	verifier, err := NewApple("A1B2C3D4E5", key)
	if err != nil {
		t.Fatal(err)
	}
	verifier.client.Transport = providerTransport(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	_, err = verifier.Verify(ctx, "A1B2C3D4E5", "123")
	assertProviderError(t, err, ErrUnavailable)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("verification error = %v, want caller deadline exceeded", err)
	}
}
