package endpoint

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1/endpointv1connect"
)

func newProver(t *testing.T, secret string) coreendpoints.Prover {
	t.Helper()
	p, err := coreendpoints.NewProver([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheck(t *testing.T) {
	const cloudflare = "2a06:98c0:3600::103"
	challenge := []byte("sixteen bytes and more")
	answer := func(proof bool, passedOn bool, proxy, at string) *endpointv1.CheckResponse {
		want := &endpointv1.CheckResponse{}
		want.SetVisitorPassedOn(passedOn)
		if proof {
			want.SetProof(newProver(t, "secret").Prove(challenge))
		}
		if proxy != "" {
			want.SetProxy(proxy)
		}
		if at != "" {
			want.SetAt(at)
		}
		return want
	}
	for _, tc := range []struct {
		name         string
		allowPrivate bool
		challenge    []byte
		from         string // the connection's address, as Cloudflare says it
		forwarded    string // X-Forwarded-For
		visitor      string
		want         *endpointv1.CheckResponse
	}{
		{"through a proxy", false, challenge, cloudflare, "", "ip=203.0.113.7&by=cloudflare/1&at=WWW.example.com/data", answer(true, true, "cloudflare/1", "www.example.com/data")},
		{"through one that says only the address", false, challenge, cloudflare, "", "ip=203.0.113.7", answer(true, true, "", "")},
		{"a person who opens it in a browser", false, nil, cloudflare, "", "ip=203.0.113.7&by=cloudflare/1&at=www.example.com/data", answer(false, true, "cloudflare/1", "www.example.com/data")},
		{"no proxy in between", false, challenge, "203.0.113.7", "203.0.113.7", "", answer(true, false, "", "")},
		{"a proxy that says nothing", false, challenge, cloudflare, "", "", answer(true, false, "", "")},
		{"a proxy that says no address", false, challenge, cloudflare, "", "by=nginx/1", answer(true, false, "", "")},

		{"a proxy that passes X-Forwarded-For on too", false, challenge, "", "203.0.113.7", "ip=203.0.113.7", answer(true, true, "", "")},
		{"the same with pug behind a load balancer", false, challenge, "", "203.0.113.7, 198.51.100.4", "ip=203.0.113.7", answer(true, true, "", "")},
		{"a site behind Cloudflare, whose headers its proxy passes on", false, challenge, "203.0.113.7", "203.0.113.7, 203.0.113.7", "ip=203.0.113.7", answer(true, true, "", "")},
		{"a site whose own network adds nonsense and private addresses", false, challenge, "", "unknown, 10.0.0.5, 203.0.113.7", "ip=203.0.113.7", answer(true, true, "", "")},
		{"a proxy with the address that the call came from, which pug's own has where both run on one machine", false, challenge, "198.51.100.4", "", "ip=198.51.100.4", answer(true, true, "", "")},
		{"a proxy that names itself", false, challenge, "198.51.100.4", "203.0.113.7, 198.51.100.4", "ip=198.51.100.4&by=nginx/1", answer(true, false, "nginx/1", "")},
		{"a proxy that names itself, written another way", false, challenge, cloudflare, "203.0.113.7," + cloudflare, "ip=2A06:98C0:3600:0::0103", answer(true, false, "", "")},
		{"a proxy that names the CDN in front of its site", false, challenge, "198.51.100.4", "203.0.113.7, 192.0.2.9, 198.51.100.4", "ip=192.0.2.9", answer(true, false, "", "")},
		{"a proxy that names its load balancer", false, challenge, "198.51.100.4", "", "ip=10.0.0.5&by=nginx/1", answer(true, false, "nginx/1", "")},

		{"a visitor on an internal network", true, challenge, "", "10.0.0.7", "ip=10.0.0.7&by=nginx/1", answer(true, true, "nginx/1", "")},
		{"a proxy that names itself on one", true, challenge, "", "10.0.0.7, 10.0.0.5", "ip=10.0.0.5&by=nginx/1", answer(true, false, "nginx/1", "")},
		{"an address of this machine", false, challenge, "198.51.100.4", "", "ip=127.0.0.1", answer(true, false, "", "")},
		{"an address that a provider shares out", false, challenge, "198.51.100.4", "", "ip=100.64.0.7", answer(true, false, "", "")},
		{"a place that no proxy runs at", false, challenge, cloudflare, "", "ip=203.0.113.7&at=<script>", answer(true, true, "", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := connect.NewRequest(endpointv1.CheckRequest_builder{Challenge: tc.challenge}.Build())
			for name, value := range map[string]string{"CF-Connecting-IP": tc.from, "X-Forwarded-For": tc.forwarded, "X-Pug-Visitor": tc.visitor} {
				if value != "" {
					req.Header().Set(name, value)
				}
			}
			resp, err := NewServer(newProver(t, "secret"), tc.allowPrivate).Check(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(resp.Msg, tc.want) {
				t.Errorf("Check = %v, want %v", resp.Msg, tc.want)
			}
			if got := resp.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

// The address that the docs tell people to open. Here the visitor, the proxy and pug share one machine, and so one address.
func TestCheckInABrowser(t *testing.T) {
	path, handler := endpointv1connect.NewEndpointServiceHandler(NewServer(newProver(t, "secret"), true))
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewServer(mux)
	defer server.Close()
	for header, want := range map[string]string{
		"ip=203.0.113.7&by=cloudflare/1&at=www.example.com/data": `{"visitorPassedOn":true,"proxy":"cloudflare/1","at":"www.example.com/data"}`,
		"ip=127.0.0.1": `{"visitorPassedOn":true}`,
		"by=nginx/1":   `{"visitorPassedOn":false}`,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/public.endpoint.v1.EndpointService/Check?encoding=json&message=%7B%7D", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Pug-Visitor", header)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		// protojson puts in a space now and then, so that nobody counts on its bytes.
		if got := strings.ReplaceAll(string(body), " ", ""); err != nil || resp.StatusCode != http.StatusOK || got != want {
			t.Errorf("%s: %d %s, %v; want %s", header, resp.StatusCode, got, err, want)
		}
	}
}

func TestChallengeRules(t *testing.T) {
	for length, ok := range map[int]bool{15: false, 16: true, 64: true, 65: false} {
		req := endpointv1.CheckRequest_builder{Challenge: bytes.Repeat([]byte{0}, length)}.Build()
		if err := protovalidate.Validate(req); (err == nil) != ok {
			t.Errorf("%d bytes: %v, want ok %t", length, err, ok)
		}
	}
	if err := protovalidate.Validate(&endpointv1.CheckRequest{}); err != nil {
		t.Errorf("no challenge: %v, want none needed", err)
	}
}
