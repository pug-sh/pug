package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
)

// The answer is signed with the server's secret, and an internal network's address counts as a visitor's only when it is
// allowed to.
func TestNewEndpointCheck(t *testing.T) {
	secret, challenge := []byte("a secret"), []byte("a challenge of the check")
	prover, err := coreendpoints.NewProver(secret)
	if err != nil {
		t.Fatal(err)
	}
	for setting, allowed := range map[string]bool{"": false, "true": true} {
		t.Setenv("PUG_PROXY_ALLOW_PRIVATE", setting)
		_, answers, err := newEndpointCheck(t.Context(), secret)
		if err != nil {
			t.Fatal(err)
		}
		req := connect.NewRequest(endpointv1.CheckRequest_builder{Challenge: challenge}.Build())
		req.Header().Set("CF-Connecting-IP", "198.51.100.4")
		req.Header().Set("X-Pug-Visitor", "ip=10.0.0.5")
		resp, err := answers.Check(t.Context(), req)
		if err != nil || !bytes.Equal(resp.Msg.GetProof(), prover.Prove(challenge)) || resp.Msg.GetVisitorPassedOn() != allowed {
			t.Errorf("PUG_PROXY_ALLOW_PRIVATE=%q: %v, %v; want proof, and the visitor %t", setting, resp, err, allowed)
		}
	}
	t.Setenv("PUG_PROXY_ALLOW_PRIVATE", "perhaps")
	if _, _, err := newEndpointCheck(t.Context(), secret); err == nil {
		t.Error("PUG_PROXY_ALLOW_PRIVATE=perhaps: want a startup error")
	}
}

// Names on customers' domains take three settings, and the one for the SDK's files, which a site loads by its name too. Without
// the three the server starts as it always did, and with only some of the four it doesn't, since nobody could tell later why no
// name works.
func TestNewEndpointCheckWithNames(t *testing.T) {
	all := map[string]string{
		"PUG_NAMES_DOMAIN": "names.example.net", "PUG_NAMES_CLOUDFLARE_ZONE_ID": "zone", "PUG_NAMES_CLOUDFLARE_API_TOKEN": "token",
		"PUG_SDK_CDN_URL": "https://cdn.example.com",
	}
	// start starts with all settings but one. It reports whether names can be entered then.
	start := func(t *testing.T, missing string) (bool, error) {
		for name, value := range all {
			if name != missing {
				t.Setenv(name, value)
			}
		}
		checker, _, err := newEndpointCheck(t.Context(), []byte("a secret"))
		return coreendpoints.NewService(nil, nil, nil, checker).RunsNames(), err
	}
	checker, _, err := newEndpointCheck(t.Context(), []byte("a secret"))
	if err != nil || coreendpoints.NewService(nil, nil, nil, checker).RunsNames() {
		t.Errorf("without the settings: %v, or names can be entered; want neither", err)
	}
	for missing := range all {
		t.Run(missing, func(t *testing.T) {
			if _, err := start(t, missing); err == nil || !strings.Contains(err.Error(), missing) {
				t.Errorf("without %s: %v, want an error that names it", missing, err)
			}
		})
	}
	if runs, err := start(t, ""); err != nil || !runs {
		t.Errorf("with all of them: %v, and names can be entered: %t; want that they can", err, runs)
	}
}

// theAPI answers whatever reaches it.
var theAPI = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the API") })

func TestSDKCallsThroughProxies(t *testing.T) {
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer cdn.Close()
	forSDKs := []string{
		"sdk.events.v1.EventsService", "sdk.profiles.v1.ProfilesSDKService", "sdk.recordings.v1.RecordingsService",
		"public.endpoint.v1.EndpointService", "public.protocol.v1.ProtocolService",
	}
	for _, setting := range []string{"", cdn.URL} {
		t.Setenv("PUG_SDK_CDN_URL", setting)
		h, err := forProxies(t.Context(), theAPI, cdn.Client())
		if err != nil {
			t.Fatal(err)
		}
		passes := map[string]bool{
			"/v0.1.16/main.js": setting != "",
			"/d/a":             true,
			"/":                false, "/healthz": false, "/mcp": false, "/unsubscribe": false,
			"/public.auth.v1.AuthService/sdk.events.v1.EventsService": false,
		}
		served := pogrpc.ServedServiceNames()
		for _, name := range forSDKs {
			if !slices.Contains(served, name) {
				t.Errorf("no service %s", name)
			}
		}
		for _, name := range served {
			passes["/"+name+"/Call"] = slices.Contains(forSDKs, name)
		}
		for path, passes := range passes {
			for header, want := range map[string]bool{"": true, "ip=203.0.113.7": passes, "nonsense": passes} {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				if header != "" {
					r.Header.Set("X-Pug-Visitor", header)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if got := w.Code; got != http.StatusOK && got != http.StatusNotFound || (got == http.StatusOK) != want {
					t.Errorf("PUG_SDK_CDN_URL=%q: %s with the header %q = %d, want an answer: %t", setting, path, header, got, want)
				}
			}
		}
	}
}

func TestSDKFiles(t *testing.T) {
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "from "+r.URL.Path) }))
	defer cdn.Close()
	for setting, want := range map[string]string{
		"":              "the API",
		cdn.URL:         "from /v0.1.16/pug.min.js",
		cdn.URL + "/x/": "from /x/v0.1.16/pug.min.js",
	} {
		t.Setenv("PUG_SDK_CDN_URL", setting)
		h, err := forProxies(t.Context(), theAPI, cdn.Client())
		if err != nil {
			t.Fatalf("%q: %v", setting, err)
		}
		for path, want := range map[string]string{"/v0.1.16/main.js": want, "/healthz": "the API"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if got := w.Body.String(); got != want {
				t.Errorf("PUG_SDK_CDN_URL=%q: %s = %q, want %q", setting, path, got, want)
			}
		}
	}
	for _, setting := range []string{
		"cdn.example.com", "https://", "http://cdn.example.com", "ftp://cdn.example.com", "https://cdn.example.com/?x=1", "https://cdn.example.com/#x",
		"https://cdn example", "https://acme:hunter2@cdn.example.com", "https://hunter2@cdn.example.com", "https://acme:hunter2@cdn example",
	} {
		t.Setenv("PUG_SDK_CDN_URL", setting)
		// A password may be in it, and the error goes into the log.
		if _, err := forProxies(t.Context(), theAPI, cdn.Client()); err == nil || !strings.Contains(err.Error(), "PUG_SDK_CDN_URL") || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("PUG_SDK_CDN_URL=%q: %v, want a startup error that names it, without its value", setting, err)
		}
	}
}
