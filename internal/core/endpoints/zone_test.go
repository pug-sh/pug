package endpoints

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v7/option"
)

// cloudflare is the part of Cloudflare's API that pug uses, for one zone.
type cloudflare struct {
	zone    *zone // pug's side of it
	mu      sync.Mutex
	names   []customName
	calls   []string          // each request, as "GET /zones/..." and the body
	refusal map[string]string // what it says to a method instead of doing it, as "409 1406"
	listAll bool              // whether it forgets to filter a list
	delay   map[string]func() // by method, what it waits for before it does anything
}

type customName struct {
	ID       string        `json:"id"`
	Hostname string        `json:"hostname"`
	Status   string        `json:"status"`
	SSL      customNameSSL `json:"ssl"`
}

type customNameSSL struct {
	Status string       `json:"status"`
	Errors []sslProblem `json:"validation_errors,omitempty"`
}

type sslProblem struct {
	Message string `json:"message"`
}

const zoneToken = "zone-token"

func newCloudflare(t *testing.T) *cloudflare {
	t.Helper()
	c := &cloudflare{}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	c.zone = newZone("zone-id", zoneToken, option.WithBaseURL(srv.URL))
	return c
}

func (c *cloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	delay := c.delay
	c.mu.Unlock()
	if delay[r.Method] != nil {
		delay[r.Method]()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	c.calls = append(c.calls, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+zoneToken {
		refuse(w, "403 10000") // as for a token that isn't right
		return
	}
	if answer := c.refusal[r.Method]; answer != "" {
		refuse(w, answer)
		return
	}
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/zones/zone-id/custom_hostnames"), "/")
	i := slices.IndexFunc(c.names, func(n customName) bool { return n.ID == id })
	switch {
	case r.Method == http.MethodGet:
		found := []customName{}
		for _, n := range c.names {
			if c.listAll || n.Hostname == r.URL.Query().Get("hostname.exact") {
				found = append(found, n)
			}
		}
		say(w, http.StatusOK, found)
	case r.Method == http.MethodPost:
		var n customName
		_ = json.Unmarshal(body, &n)
		n.ID, n.Status, n.SSL = fmt.Sprintf("id-%d", len(c.calls)), "pending", customNameSSL{Status: "initializing"}
		c.names = append(c.names, n)
		say(w, http.StatusCreated, n)
	case i < 0:
		refuse(w, "404 1436")
	case r.Method == http.MethodPatch:
		c.names[i].Status, c.names[i].SSL = "pending", customNameSSL{Status: "pending_validation"}
		say(w, http.StatusAccepted, c.names[i])
	case r.Method == http.MethodDelete:
		c.names = slices.Delete(c.names, i, i+1)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	}
}

func say(w http.ResponseWriter, status int, result any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "success": true, "errors": []any{}, "messages": []any{}})
}

func refuse(w http.ResponseWriter, answer string) {
	var status, code int
	_, _ = fmt.Sscan(answer, &status, &code)
	if strings.HasSuffix(answer, "page") {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<h1>Bad gateway</h1>")
		return
	}
	if status == http.StatusFound {
		w.Header().Set("Location", "/elsewhere")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"result": nil, "success": false, "errors": []any{map[string]any{"code": code, "message": "no"}}, "messages": []any{}})
}

// has gives Cloudflare a name in some state.
func (c *cloudflare) has(name, status, ssl string, problems ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names = slices.DeleteFunc(c.names, func(n customName) bool { return n.Hostname == name })
	n := customName{ID: "id-of-" + name, Hostname: name, Status: status, SSL: customNameSSL{Status: ssl}}
	for _, p := range problems {
		n.SSL.Errors = append(n.SSL.Errors, sslProblem{p})
	}
	c.names = append(c.names, n)
}

// answers reports whether calls to name reach pug.
func (c *cloudflare) answers(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.names, func(n customName) bool { return n.Hostname == name && n.Status == "active" && n.SSL.Status == "active" })
}

func (c *cloudflare) refuses(refusal map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refusal = refusal
}

// before has the calls with a method wait for delay.
func (c *cloudflare) before(method string, delay func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.delay = map[string]func(){method: delay}
}

// took returns the methods of the calls since the last time, and the names that it has now.
func (c *cloudflare) took() (methods string, names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	all := make([]string, len(c.calls))
	for i, call := range c.calls {
		all[i], _, _ = strings.Cut(call, " ")
	}
	c.calls = nil
	for _, n := range c.names {
		names = append(names, n.Hostname)
	}
	return strings.Join(all, " "), names
}

const (
	caaProblem = "CAA records block issuance. Please remove all CAA records or add records for this authority."
	dnsProblem = "The certificate authority could not reach the name."
)

func TestSetUp(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status, ssl string // what Cloudflare has, if anything
		problems    []string
		recordRight bool
		problem     Problem
		methods     string
	}{
		{name: "a new name", problem: ProblemCertificate, methods: "GET POST"},
		{name: "on its way", status: "pending", ssl: "pending_validation", recordRight: true, problem: ProblemCertificate, methods: "GET"},
		{name: "on its way, with a problem that may pass", status: "pending", ssl: "pending_validation", problems: []string{dnsProblem}, recordRight: true, problem: ProblemCertificate, methods: "GET"},
		{name: "without its certificate", status: "active", ssl: "pending_deployment", recordRight: true, problem: ProblemCertificate, methods: "GET"},
		{name: "not looked at yet", status: "pending", ssl: "active", recordRight: true, problem: ProblemCertificate, methods: "GET"},
		{name: "done", status: "active", ssl: "active", recordRight: true, methods: "GET"},
		{name: "done, and changing", status: "active_redeploying", ssl: "active", recordRight: true, methods: "GET"},
		{name: "done, with an old problem", status: "active", ssl: "active", problems: []string{caaProblem}, recordRight: true, methods: "GET"},
		{name: "forbidden by CAA records", status: "pending", ssl: "pending_validation", problems: []string{dnsProblem, caaProblem}, recordRight: true, problem: ProblemCAA, methods: "GET"},
		// Cloudflare has given up on these. It looks again only when asked to, which makes sense once the record is right.
		{name: "moved away", status: "moved", ssl: "active", problem: ProblemOtherTarget, methods: "GET"},
		{name: "moved away and back", status: "moved", ssl: "active", recordRight: true, problem: ProblemCertificate, methods: "GET PATCH"},
		{name: "moved away for a week and back", status: "deleted", ssl: "deleted", recordRight: true, problem: ProblemCertificate, methods: "GET PATCH"},
		{name: "expired", status: "active", ssl: "expired", recordRight: true, problem: ProblemCertificate, methods: "GET PATCH"},
		{name: "waited too long", status: "pending", ssl: "validation_timed_out", problem: ProblemCertificate, methods: "GET"},
		{name: "waited too long, and the record is there", status: "pending", ssl: "validation_timed_out", recordRight: true, problem: ProblemCertificate, methods: "GET PATCH"},
		{name: "forbidden by CAA records for too long", status: "pending", ssl: "validation_timed_out", problems: []string{caaProblem}, recordRight: true, problem: ProblemCAA, methods: "GET PATCH"},
		{name: "held by its zone", status: "blocked", ssl: "pending_validation", problem: ProblemNameRefused, methods: "GET"},
		{name: "held by its zone, and the record is there", status: "blocked", ssl: "pending_validation", recordRight: true, problem: ProblemNameRefused, methods: "GET PATCH"},
	} {
		c := newCloudflare(t)
		if tc.status != "" {
			c.has(theName, tc.status, tc.ssl, tc.problems...)
		}
		problem, err := c.zone.setUp(t.Context(), theName, tc.recordRight)
		methods, names := c.took()
		if problem != tc.problem || err != nil || methods != tc.methods {
			t.Errorf("%s: %q, %v after %s; want %q after %s", tc.name, problem, err, methods, tc.problem, tc.methods)
		}
		if !slices.Equal(names, []string{theName}) {
			t.Errorf("%s: Cloudflare has %v", tc.name, names)
		}
	}
}

// What pug asks for decides about the certificate, and Cloudflare takes much without a word.
func TestZoneRequests(t *testing.T) {
	c := newCloudflare(t)
	if _, err := c.zone.setUp(t.Context(), theName, true); err != nil {
		t.Fatal(err)
	}
	c.has(theName, "moved", "active")
	if _, err := c.zone.setUp(t.Context(), theName, true); err != nil {
		t.Fatal(err)
	}
	if err := c.zone.remove(t.Context(), theName); err != nil {
		t.Fatal(err)
	}
	const (
		all  = "/zones/zone-id/custom_hostnames"
		find = "GET " + all + "?hostname.exact=" + theName
		ssl  = `"ssl":{"method":"http","settings":{"min_tls_version":"1.2"},"type":"dv"}`
	)
	want := []string{
		find, "POST " + all + ` {"hostname":"` + theName + `",` + ssl + "}",
		find, "PATCH " + all + "/id-of-" + theName + " {" + ssl + "}",
		find, "DELETE " + all + "/id-of-" + theName,
	}
	if !slices.Equal(c.calls, want) {
		t.Errorf("the calls were\n%s\nwant\n%s", strings.Join(c.calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestSetUpRefused(t *testing.T) {
	for _, tc := range []struct {
		method, answer string
		problem        Problem
		says           string // in the error, if there has to be one
	}{
		// What Cloudflare doesn't take for a name, and why it says so.
		{"POST", "400 1407", ProblemNameRefused, ""},
		{"POST", "400 1408", ProblemNameRefused, ""},
		{"POST", "400 1409", ProblemNameRefused, ""},
		{"POST", "400 1410", ProblemNameRefused, ""},
		{"POST", "400 1411", ProblemNameRefused, ""},
		{"POST", "409 1406", ProblemCertificate, ""}, // another check was faster
		// The rest is pug's to fix, or passes.
		{"POST", "400 1434", "", "1434"},
		{"POST", "403 1404", "", "1404"},
		{"POST", "409 1439", "", "1439"},
		{"POST", "429 971", "", "HTTP 429"},
		{"POST", "500 1000", "", "HTTP 500"},
		{"POST", "302 0", "", "HTTP 302"},
		{"GET", "403 10000", "", "10000"},
		{"GET", "400 1407", "", "1407"},
		{"GET", "502 page", "", "HTTP 502"},
		{"GET", "200 page", "", "HTTP 200"},
		{"GET", "302 0", "", "HTTP 302"},
		{"PATCH", "500 1000", "", "HTTP 500"},
		{"PATCH", "404 1436", "", "1436"},
	} {
		c := newCloudflare(t)
		if tc.method == "PATCH" {
			c.has(theName, "moved", "active")
		}
		c.refuses(map[string]string{tc.method: tc.answer})
		problem, err := c.zone.setUp(t.Context(), theName, true)
		if problem != tc.problem || (err != nil) != (tc.says != "") || err != nil && !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s answers %s: %q, %v; want %q and an error that says %q", tc.method, tc.answer, problem, err, tc.problem, tc.says)
		}
	}
}

func TestRemove(t *testing.T) {
	c := newCloudflare(t)
	c.has("stats.example.com", "active", "active")
	if err := c.zone.remove(t.Context(), theName); err != nil {
		t.Errorf("a name that Cloudflare doesn't have: %v", err)
	}
	if methods, _ := c.took(); methods != "GET" {
		t.Errorf("the calls were %s, want GET", methods)
	}
	c.has(theName, "active", "active")
	c.refuses(map[string]string{"DELETE": "500 1000"})
	if err := c.zone.remove(t.Context(), theName); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("Cloudflare fails: %v, want its error", err)
	}
	c.refuses(map[string]string{"DELETE": "404 1436"})
	if err := c.zone.remove(t.Context(), theName); err != nil {
		t.Errorf("gone in the meantime: %v", err)
	}
	c.refuses(nil)
	c.took()
	if err := c.zone.remove(t.Context(), theName); err != nil {
		t.Errorf("remove: %v", err)
	}
	if methods, names := c.took(); methods != "GET DELETE" || !slices.Equal(names, []string{"stats.example.com"}) {
		t.Errorf("%s left %v, want the other name", methods, names)
	}
}

// Other customers' names are in the same zone. Whatever a list has, only the very name counts.
func TestZoneLeavesOtherNames(t *testing.T) {
	c := newCloudflare(t)
	c.listAll = true
	c.has("stats.example.com", "moved", "active")
	c.has("other."+theName, "active", "active")
	if err := c.zone.remove(t.Context(), theName); err != nil {
		t.Errorf("remove: %v", err)
	}
	if problem, err := c.zone.setUp(t.Context(), theName, true); problem != ProblemCertificate || err != nil {
		t.Errorf("set up: %q, %v; want %q", problem, err, ProblemCertificate)
	}
	if methods, names := c.took(); methods != "GET GET POST" || !slices.Equal(names, []string{"stats.example.com", "other." + theName, theName}) {
		t.Errorf("after %s Cloudflare has %v", methods, names)
	}
}

// What goes wrong between pug and Cloudflare gets logged, and the token is as good as the whole zone.
func TestZoneKeepsItsToken(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":1,"message":"can't read %s"}]}`, r.Header.Get("Authorization"))
	}))
	z := newZone("zone-id", zoneToken, option.WithBaseURL(echo.URL))
	_, err := z.setUp(t.Context(), theName, true)
	if err == nil || strings.Contains(err.Error(), zoneToken) || !strings.Contains(err.Error(), "can't read") {
		t.Errorf("the error is %v, want Cloudflare's words without the token", err)
	}
	echo.Close()
	if _, err := z.setUp(t.Context(), theName, true); err == nil || strings.Contains(err.Error(), zoneToken) {
		t.Errorf("nobody answers: %v, want an error without the token", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := z.setUp(gone, theName, true); !errors.Is(err, context.Canceled) {
		t.Errorf("nobody waits any more: %v, want the context's error", err)
	}
}
