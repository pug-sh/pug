package protocol

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1/protocolv1connect"
)

func TestJudge(t *testing.T) {
	_, _, answer := fixture(t)
	cases := []struct {
		requires map[string]int32
		outcome  string
		behind   []shortfall
	}{
		{nil, "ok", nil},
		{map[string]int32{"sdk.events.v1": 4, "shared.insights.v1": 2}, "ok", nil},
		{map[string]int32{"sdk.events.v1": 5}, "server_behind", []shortfall{{pkg: "sdk.events.v1", need: 5, serve: 4}}},
		{map[string]int32{"sdk.future.v1": 1}, "server_behind", []shortfall{{pkg: "sdk.future.v1", need: 1, missing: true}}},
		{map[string]int32{"shared.old.v1": 7}, "sdk_behind", nil},
		{map[string]int32{"sdk.recordings.v1": 1}, "disabled", nil},
		{map[string]int32{"shared.old.v1": 7, "sdk.events.v1": 9}, "server_behind", []shortfall{{pkg: "sdk.events.v1", need: 9, serve: 4}}},
	}
	for _, c := range cases {
		outcome, behind := judge(answer, c.requires)
		if outcome != c.outcome || !slices.Equal(behind, c.behind) {
			t.Errorf("judge(%v) = %s, %+v; want %s, %+v", c.requires, outcome, behind, c.outcome, c.behind)
		}
	}
}

// The counter's sdk attribute takes only the SDKs pug publishes, so a caller
// can't mint metric series with made-up names.
func TestSDKLabel(t *testing.T) {
	for _, sdk := range []string{"sdk-go", "sdk-node", "sdk-ruby", "sdk-rust", "sdk-browser", "sdk-crawlers", "sdk-android", "sdk-ios", "sdk-flutter", "sdk-react-native"} {
		if got := sdkLabel(sdk); got != sdk {
			t.Errorf("sdkLabel(%q) = %q, want itself", sdk, got)
		}
	}
	for _, sdk := range []string{"", "sdk-go2", "SDK-GO", strings.Repeat("x", 64)} {
		if got := sdkLabel(sdk); got != "other" {
			t.Errorf("sdkLabel(%q) = %q, want other", sdk, got)
		}
	}
}

func TestCheckCompatibilityWarnsOncePerHour(t *testing.T) {
	_, _, answer := fixture(t)
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s := NewServer(answer)
	req := protocolv1.CheckCompatibilityRequest_builder{Sdk: proto.String("sdk-browser"), SdkVersion: proto.String("0.2.0"), RequiredMinors: map[string]int32{"sdk.events.v1": 5}}.Build()
	for range 2 {
		res, err := s.CheckCompatibility(t.Context(), connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Header().Get("Cache-Control"); got != "public, max-age=300" {
			t.Errorf("Cache-Control = %q, want public, max-age=300", got)
		}
	}
	const want = "sdk-browser 0.2.0 needs sdk.events.v1 minor 5; this server serves minor 4. Those clients won't call it until the server is upgraded. https://compat.pugs.dev/#sdk-browser"
	if lines := strings.Split(strings.TrimSpace(buf.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Errorf("log:\n%s\nwant exactly one line containing %q", buf.String(), want)
	}
}

// CheckCompatibility is what an SDK calls first, from a browser on any site, and from SDK
// releases this server has never seen: a GET with a CORS origin, and a body
// with fields and packages this server doesn't know, both get the answer. Each
// names a package this server can't meet, so the log shows the JSON name
// required_minors arrives under actually reached the handler.
func TestCheckCompatibilityOverHTTP(t *testing.T) {
	_, _, answer := fixture(t)
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	path, handler := protocolv1connect.NewProtocolServiceHandler(NewServer(answer), connect.WithInterceptors(validate.NewInterceptor()))
	mux := http.NewServeMux()
	mux.Handle(path, pogrpc.WithSDKCORS(handler))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	msg := url.QueryEscape(`{"sdk":"sdk-browser","sdkVersion":"0.2.0","requiredMinors":{"sdk.events.v1":5}}`)
	get, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/public.protocol.v1.ProtocolService/CheckCompatibility?connect=v1&encoding=json&message="+msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Origin", "https://shop.example")
	res, err := srv.Client().Do(get)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET: status %d: %s", res.StatusCode, body)
	}
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("GET: Access-Control-Allow-Origin = %q, want *", got)
	}
	if got := res.Header.Get("Cache-Control"); got != "public, max-age=300" {
		t.Errorf("GET: Cache-Control = %q, want public, max-age=300", got)
	}
	got := &protocolv1.CheckCompatibilityResponse{}
	if err := protojson.Unmarshal(body, got); err != nil {
		t.Fatalf("GET: %v: %s", err, body)
	}
	if !proto.Equal(got, answer) {
		t.Errorf("GET: %v, want %v", got, answer)
	}

	post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/public.protocol.v1.ProtocolService/CheckCompatibility",
		strings.NewReader(`{"sdk":"sdk-go","futureField":true,"requiredMinors":{"sdk.future.v9":3}}`))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Content-Type", "application/json")
	res, err = srv.Client().Do(post)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("POST with an unknown field: status %d: %s", res.StatusCode, body)
	}
	for _, want := range []string{
		"sdk-browser 0.2.0 needs sdk.events.v1 minor 5; this server serves minor 4.",
		"sdk-go  needs sdk.future.v9 minor 3; this server doesn't serve it.",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log:\n%s\nwant a line containing %q", buf.String(), want)
		}
	}

	for name, opts := range map[string][]connect.ClientOption{"POST": nil, "GET": {connect.WithHTTPGet()}} {
		client := protocolv1connect.NewProtocolServiceClient(srv.Client(), srv.URL, opts...)
		res, err := client.CheckCompatibility(t.Context(), connect.NewRequest(&protocolv1.CheckCompatibilityRequest{}))
		if err != nil {
			t.Fatalf("client %s: %v", name, err)
		}
		if n := len(res.Msg.GetPackages()); n != 4 {
			t.Errorf("client %s: %d packages, want 4", name, n)
		}
	}
}

// captureHandler keeps the messages logged through it.
type captureHandler struct {
	mu       sync.Mutex
	messages []string
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, r.Message)
	return nil
}
func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *captureHandler) logged() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.messages)
}

// captureLog sends the default logger to a captureHandler until the test ends.
func captureLog(t *testing.T) *captureHandler {
	t.Helper()
	h := &captureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// check calls CheckCompatibility the way an SDK does.
func check(t *testing.T, s *server, sdk, version string, required map[string]int32) {
	t.Helper()
	req := protocolv1.CheckCompatibilityRequest_builder{Sdk: proto.String(sdk), SdkVersion: proto.String(version), RequiredMinors: required}.Build()
	if _, err := s.CheckCompatibility(t.Context(), connect.NewRequest(req)); err != nil {
		t.Fatal(err)
	}
}

// madeUp names n packages no server has, distinct for each seed.
func madeUp(seed, n int) map[string]int32 {
	m := make(map[string]int32, n)
	for i := range n {
		m[fmt.Sprintf("sdk.madeup%d.v%d", seed, i+1)] = 1
	}
	return m
}

// CheckCompatibility takes no key, so anyone can call it with made-up SDKs and
// packages, as many as validation allows. They must not keep a published SDK's
// warning out of the log: here four calls of 64 made-up packages each, three
// from a made-up SDK and the last claiming to be sdk-browser itself.
func TestCheckCompatibilityWarnsDespiteMadeUpNames(t *testing.T) {
	_, _, answer := fixture(t)
	log := captureLog(t)
	s := NewServer(answer)
	for i := range 3 {
		check(t, s, "sdk-madeup", "1.0.0", madeUp(i, 64))
	}
	check(t, s, "sdk-browser", "9.9.9", madeUp(3, 64))

	check(t, s, "sdk-browser", "0.3.0", map[string]int32{"sdk.events.v1": 5})
	const want = "sdk-browser 0.3.0 needs sdk.events.v1 minor 5; this server serves minor 4."
	if !slices.ContainsFunc(log.logged(), func(m string) bool { return strings.HasPrefix(m, want) }) {
		t.Errorf("no warning starting %q among the %d logged after the made-up calls", want, len(log.logged()))
	}
}

// A warning ends with a link for the operator to follow: the compatibility
// page's section for an SDK pug publishes, and the page itself for any other
// name, so what a caller sends never becomes part of the link.
func TestCheckCompatibilityWarningLink(t *testing.T) {
	_, _, answer := fixture(t)
	log := captureLog(t)
	s := NewServer(answer)
	check(t, s, "sdk-browser", "0.3.0", map[string]int32{"sdk.events.v1": 5})
	check(t, s, "x https://example.com/upgrade", "1.0.0", map[string]int32{"sdk.events.v1": 5})

	got := log.logged()
	want := []string{"https://compat.pugs.dev/#sdk-browser", "https://compat.pugs.dev/"}
	if len(got) != len(want) {
		t.Fatalf("logged %d warnings, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i, link := range want {
		if !strings.HasSuffix(got[i], "until the server is upgraded. "+link) {
			t.Errorf("warning %d = %q, want it to end with the link %s", i, got[i], link)
		}
	}
}

// Each limiter key pairs an SDK pug publishes, or "other", with a package this
// server serves, or with "" for every package it doesn't, so made-up names
// can't grow it: 1000 made-up SDKs, each needing a made-up package and
// sdk.events.v1 above the fixture's minor 4, fill exactly two keys.
func TestCheckCompatibilityLimiterStaysBounded(t *testing.T) {
	_, _, answer := fixture(t)
	captureLog(t)
	s := NewServer(answer)
	for i := range 1000 {
		required := madeUp(i, 1)
		required["sdk.events.v1"] = int32(5 + i)
		check(t, s, fmt.Sprintf("sdk-madeup%d", i), fmt.Sprintf("0.0.%d", i), required)
	}
	if n := len(s.limiter.last); n != 2 {
		t.Errorf("the limiter holds %d keys after 1000 made-up SDKs, want 2", n)
	}
}
