package endpoints

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
	"github.com/pug-sh/pug/internal/httpx"
)

func newProver(t *testing.T, secret string) Prover {
	t.Helper()
	p, err := NewProver([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProver(t *testing.T) {
	challenge := []byte("a challenge")
	proof := newProver(t, "secret").Prove(challenge)
	if len(proof) != 32 || !bytes.Equal(proof, newProver(t, "secret").Prove(challenge)) {
		t.Errorf("two servers with one secret disagree, or %x is no proof", proof)
	}
	if bytes.Equal(proof, newProver(t, "another").Prove(challenge)) || bytes.Equal(proof, newProver(t, "secret").Prove([]byte("b challenge"))) {
		t.Error("another secret or another challenge has the same proof")
	}
}

// site is a customer's site, whose address is host and path of its proxy.
type site struct {
	address string
	handler atomic.Pointer[http.HandlerFunc]
	conns   atomic.Int32
	calls   atomic.Int32
	server  *httptest.Server
}

func newSite(t *testing.T, handler http.HandlerFunc) *site {
	t.Helper()
	s := &site{}
	s.handler.Store(&handler)
	s.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		(*s.handler.Load())(w, r)
	}))
	s.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.conns.Add(1)
		}
	}
	s.server.StartTLS()
	t.Cleanup(s.server.Close)
	s.address = strings.TrimPrefix(s.server.URL, "https://") + "/data"
	return s
}

// newChecker is one of a server that runs no names.
func newChecker(t *testing.T, allowPrivate bool) Checker {
	t.Helper()
	c, err := NewChecker(newProver(t, "secret"), Config{AllowPrivate: allowPrivate})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// checker reaches the site, whose certificate only its own client trusts.
func (s *site) checker(t *testing.T) Checker {
	c := newChecker(t, true)
	c.client.Transport = s.server.Client().Transport
	return c
}

// pug answers as a pug with that secret at the other end of a proxy.
func pug(t *testing.T, secret string, passedOn bool, proxy string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var req endpointv1.CheckRequest
		if err != nil || proto.Unmarshal(body, &req) != nil || r.Method != http.MethodPost || r.URL.Path != "/data/public.endpoint.v1.EndpointService/Check" ||
			r.Header.Get("Content-Type") != "application/proto" || r.Header.Get("Connect-Protocol-Version") != "1" ||
			r.Header.Get("User-Agent") != httpx.UserAgent {
			http.Error(w, "not a call of pug's", http.StatusNotFound)
			return
		}
		answer := endpointv1.CheckResponse_builder{Proof: newProver(t, secret).Prove(req.GetChallenge()), VisitorPassedOn: proto.Bool(passedOn)}
		if proxy != "" {
			answer.Proxy = proto.String(proxy)
		}
		reply(w, answer.Build())
	}
}

func reply(w http.ResponseWriter, answer *endpointv1.CheckResponse) {
	b, _ := proto.Marshal(answer)
	w.Header().Set("Content-Type", "application/proto")
	_, _ = w.Write(b)
}

// altered gives site's answer another status and kind, as a proxy that meddles would.
func altered(site http.HandlerFunc, status int, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		answer := httptest.NewRecorder()
		site(answer, r)
		w.Header().Set("Content-Type", kind)
		w.WriteHeader(status)
		_, _ = w.Write(answer.Body.Bytes())
	}
}

// with answers with a status and headers, given as name and value.
func with(status int, body string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestCall(t *testing.T) {
	const protobuf = "application/proto"
	for _, tc := range []struct {
		name    string
		site    http.HandlerFunc
		problem Problem
		proxy   string
	}{
		{"the right answer", pug(t, "secret", true, "cloudflare/1"), "", "cloudflare/1"},
		{"the right answer, and no word on the proxy", pug(t, "secret", true, ""), "", ""},
		{"no word on the visitor", pug(t, "secret", false, "cloudflare/1"), ProblemNoVisitor, "cloudflare/1"},
		// The proof doesn't cover the name, so a proxy can change it on the way. Postgres refuses this one.
		{"a proxy with a name of its own making", pug(t, "secret", true, "cloudflare/1\x00"), "", ""},
		{"another pug", pug(t, "another", true, "cloudflare/1"), ProblemOtherPug, ""},
		{"a proof of nothing", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, endpointv1.CheckResponse_builder{Proof: newProver(t, "secret").Prove(nil), VisitorPassedOn: proto.Bool(true)}.Build())
		}, ProblemOtherPug, ""},
		{"no proof", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, endpointv1.CheckResponse_builder{VisitorPassedOn: proto.Bool(true)}.Build())
		}, ProblemOtherAnswer, ""},
		{"the site's own page", with(200, "<h1>Shop</h1>", "Content-Type", "text/html; charset=utf-8"), ProblemOtherAnswer, ""},
		{"a page that calls itself protobuf", with(200, "<h1>Shop</h1>", "Content-Type", protobuf), ProblemOtherAnswer, ""},
		{"an empty answer", with(200, "", "Content-Type", protobuf), ProblemOtherAnswer, ""},
		{"the right answer, far too long", func(w http.ResponseWriter, r *http.Request) {
			answer := httptest.NewRecorder()
			pug(t, "secret", true, "")(answer, r)
			more, _ := proto.Marshal(endpointv1.CheckResponse_builder{At: proto.String(strings.Repeat("x", maxAnswerBytes))}.Build())
			w.Header().Set("Content-Type", protobuf)
			_, _ = w.Write(append(answer.Body.Bytes(), more...))
		}, ProblemOtherAnswer, ""},
		// The SDK would refuse either of these.
		{"the right answer with another status", altered(pug(t, "secret", true, ""), 203, protobuf), ProblemOtherAnswer, ""},
		{"the right answer as a page", altered(pug(t, "secret", true, ""), 200, "text/html"), ProblemOtherAnswer, ""},
		{"nothing there", with(404, "not found"), ProblemOtherAnswer, ""},
		{"nothing there, in protobuf", with(404, "", "Content-Type", protobuf), ProblemOtherAnswer, ""},
		{"no content", with(204, "", "Content-Type", protobuf), ProblemOtherAnswer, ""},
		{"asked to sign in", with(401, ""), ProblemRefused, ""},
		{"forbidden", with(403, "their words"), ProblemRefused, ""},
		{"too many calls", with(429, ""), ProblemRefused, ""},
		{"Cloudflare's bot protection", with(503, "<h1>Just a moment</h1>", "Cf-Mitigated", "challenge"), ProblemRefused, ""},
		{"an error of the site", with(500, ""), ProblemUnreachable, ""},
		{"a proxy that can't reach pug", with(502, "", "Content-Type", protobuf), ProblemUnreachable, ""},
		{"an answer cut off", with(200, "half", "Content-Type", protobuf, "Content-Length", "100"), ProblemUnreachable, ""},
		{"a connection cut off", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, ProblemUnreachable, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSite(t, tc.site)
			got, err := s.checker(t).call(t.Context(), s.address)
			if want := (outcome{problem: tc.problem, proxy: tc.proxy}); got != want || err != nil {
				t.Errorf("call = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}

// A wrong answer can set a cookie too.
func TestCallSeesCookies(t *testing.T) {
	const protobuf, cookie = "application/proto", "id=1"
	for name, answer := range map[string]http.HandlerFunc{
		"an error":                           with(503, "", "Set-Cookie", cookie),
		"a firewall":                         with(403, "", "Set-Cookie", cookie),
		"another page":                       with(200, "<h1>Shop</h1>", "Content-Type", "text/html", "Set-Cookie", cookie),
		"an answer cut off":                  with(200, "half", "Content-Type", protobuf, "Content-Length", "100", "Set-Cookie", cookie),
		"an answer without a proof":          with(200, "", "Content-Type", protobuf, "Set-Cookie", cookie),
		"another pug":                        sets(cookie, pug(t, "another", true, "")),
		"pug, without a word on the visitor": sets(cookie, pug(t, "secret", false, "")),
	} {
		s := newSite(t, answer)
		if got, err := s.checker(t).call(t.Context(), s.address); !got.setsCookie || got.problem == "" || err != nil {
			t.Errorf("%s: call = %+v, %v; want a problem, and that it sets a cookie", name, got, err)
		}
	}
}

// sets has answer set a cookie as well.
func sets(cookie string, answer http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", cookie)
		answer(w, r)
	}
}

// A redirect means that the proxy isn't at this address, even if it leads to one.
func TestCallFollowsNoRedirect(t *testing.T) {
	right := newSite(t, pug(t, "secret", true, "cloudflare/1"))
	elsewhere := newSite(t, with(307, "", "Location", "https://"+right.address+checkPath))
	if got, err := elsewhere.checker(t).call(t.Context(), elsewhere.address); got.problem != ProblemOtherAnswer || err != nil || right.calls.Load() != 0 {
		t.Errorf("call = %+v, %v, and %d calls at the other end; want other_answer and none", got, err, right.calls.Load())
	}
}

func TestCallGivesUp(t *testing.T) {
	leave := make(chan struct{})
	s := newSite(t, func(http.ResponseWriter, *http.Request) { <-leave })
	defer close(leave)
	c := s.checker(t)
	if c.client.Timeout != 10*time.Second {
		t.Errorf("a site has %s to answer, want 10 seconds", c.client.Timeout)
	}
	c.client.Timeout = 50 * time.Millisecond
	if got, err := c.call(t.Context(), s.address); got.problem != ProblemUnreachable || err != nil {
		t.Errorf("a site that takes too long: %+v, %v; want unreachable", got, err)
	}
	// Whoever asked is gone, which says nothing about the site.
	gone, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	c.client.Timeout = 0
	if _, err := c.call(gone, s.address); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("nobody waits any more: %v, want the context's error", err)
	}

	closed := newSite(t, pug(t, "secret", true, ""))
	closed.server.Close()
	if got, err := closed.checker(t).call(t.Context(), closed.address); got.problem != ProblemUnreachable || err != nil {
		t.Errorf("nobody there: %+v, %v; want unreachable", got, err)
	}
}

// An address is whatever somebody typed, so by default it can't lead into pug's own network.
func TestCallStaysOutOfPrivateNetworks(t *testing.T) {
	s := newSite(t, pug(t, "secret", true, ""))
	for allow, want := range map[bool]bool{false: false, true: true} {
		s.conns.Store(0)
		got, err := newChecker(t, allow).call(t.Context(), s.address)
		if got.problem != ProblemUnreachable || err != nil { // it doesn't trust the test's certificate
			t.Errorf("allowed %t: %+v, %v; want unreachable", allow, got, err)
		}
		if reached := s.conns.Load() > 0; reached != want {
			t.Errorf("allowed %t: reached the server: %t, want %t", allow, reached, want)
		}
	}
}

func TestCheck(t *testing.T) {
	s := newStore(t)
	shop := newSite(t, pug(t, "secret", true, "cloudflare/1"))
	s.checker = shop.checker(t)
	const id = "00000000000000000001"
	s.exec(t, "insert into endpoints (id, project_id, kind, address, created_by) values ($1, $2, 'proxy', $3, $4)", id, s.project, shop.address, s.customer)
	caller := s.customer
	check := func(answer http.HandlerFunc, wait string) Endpoint {
		t.Helper()
		shop.handler.Store(&answer)
		s.exec(t, "update endpoints set check_time = check_time - $1::interval", wait)
		calls := shop.calls.Load()
		e, err := s.Check(t.Context(), s.project, caller, id)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if want := wait != "4 seconds"; (shop.calls.Load() > calls) != want {
			t.Errorf("%s after the last call: called %t, want %t", wait, !want, want)
		}
		if listed := s.list(t, s.project)[0]; listed != e {
			t.Errorf("Check = %+v, but the list has %+v", e, listed)
		}
		return e
	}
	recent := func(at time.Time) bool { return time.Since(at).Abs() < time.Minute }

	first := check(pug(t, "secret", true, "cloudflare/1"), "0 seconds")
	if first.State(time.Now()) != Ready || first.Proxy != "cloudflare/1" || first.Problem != "" || !recent(first.AnswerTime) || !recent(first.CheckTime) {
		t.Fatalf("after the right answer: %+v, want it ready", first)
	}
	down := with(500, "")
	if e := check(down, "4 seconds"); e.Problem != "" || e.AnswerTime != first.AnswerTime {
		t.Errorf("4 seconds later: %+v, want what the last call found", e)
	}
	e := check(down, "2 seconds")
	failed := e.ProblemTime
	if e.Problem != ProblemUnreachable || e.ProblemCount != 1 || !recent(failed) || e.AnswerTime != first.AnswerTime || e.Proxy != "cloudflare/1" {
		t.Errorf("after a failure: %+v, want it counted, and the last answer kept", e)
	}
	check(down, "6 seconds")
	e = check(with(403, ""), "6 seconds")
	if e.Problem != ProblemRefused || e.ProblemCount != 3 || e.ProblemTime != failed {
		t.Errorf("after a third, of another kind: %+v, want the last problem, since the first", e)
	}
	if e = check(pug(t, "secret", true, ""), "6 seconds"); e.Problem != "" || e.ProblemCount != 0 || !e.ProblemTime.IsZero() || !e.AnswerTime.After(first.AnswerTime) || e.Proxy != "cloudflare/1" {
		t.Errorf("after a right answer again: %+v, want nothing left of the problem", e)
	}

	// Somebody asks again while a slow call runs. That one's answer is the newer, whichever comes back first.
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e := check(pug(t, "secret", true, "cloudflare/2"), "6 seconds"); e.Problem != "" || e.Proxy != "cloudflare/2" {
			t.Errorf("the second call = %+v, want the right answer", e)
		}
		pug(t, "secret", false, "cloudflare/1")(w, r)
	})
	if e := check(slow, "6 seconds"); e.Problem != "" || e.ProblemCount != 0 || e.Proxy != "cloudflare/2" {
		t.Errorf("after a slow call that another has overtaken: %+v, want what the other found", e)
	}

	calls := shop.calls.Load()
	s.exec(t, "update endpoints set check_time = null")
	if _, err := s.Check(t.Context(), s.other, caller, id); !errors.Is(err, ErrNotFound) || shop.calls.Load() != calls {
		t.Errorf("another project's: %v and %d calls, want ErrNotFound and none", err, shop.calls.Load()-calls)
	}
	deleting := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.Delete(t.Context(), s.project, id); err != nil {
			t.Error(err)
		}
		pug(t, "secret", true, "")(w, r)
	})
	shop.handler.Store(&deleting)
	if _, err := s.Check(t.Context(), s.project, caller, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted during the call: %v, want ErrNotFound", err)
	}
}

// Whoever entered a proxy needs no email once they saw in Settings that it works, whoever's call found that.
func TestCheckNotesWhoSawIt(t *testing.T) {
	s := newStore(t)
	shop := newSite(t, nil)
	s.checker = shop.checker(t)
	right, refused := pug(t, "secret", true, ""), with(403, "")
	const id, other = "00000000000000000001", "00000000000000000009"
	for _, tc := range []struct {
		name, before, by string
		answer           http.HandlerFunc
		told             string
		telling          bool
	}{
		{"it works", "told = ''", s.customer, right, "works", false},
		{"somebody else sees that it works", "told = ''", other, right, "", false},
		{"a call a moment ago found that it works", "answer_time = now(), check_time = now()", s.customer, refused, "works", false},
		{"events come, though the site refuses the call", "event_time = now()", s.customer, refused, "works", false},
		{"it has never worked", "told = ''", s.customer, refused, "", false},
		{"it has stopped", "answer_time = now() - interval '1 day', problem_time = now() - interval '1 hour', problem = 'refused', problem_count = 5", s.customer, refused, "", false},
		{"their email may not have gone out", "told = 'works', telling = true", s.customer, right, "works", false},
		{"people know that it had stopped", "told = 'stopped', stop_told_time = now()", s.customer, right, "stopped", false},
		{"only some know that it works again", "told = 'works', telling = true, stop_told_time = now()", s.customer, right, "works", true},
	} {
		s.exec(t, "delete from endpoints")
		s.exec(t, "insert into endpoints (id, project_id, kind, address, created_by) values ($1, $2, 'proxy', $3, $4)", id, s.project, shop.address, s.customer)
		s.exec(t, "update endpoints set "+tc.before)
		shop.handler.Store(&tc.answer)
		e, err := s.Check(t.Context(), s.project, tc.by, id)
		if err != nil || e.Told != tc.told || e.Telling != tc.telling {
			t.Errorf("%s: people heard %q, and only some of them: %t, %v; want %q and %t", tc.name, e.Told, e.Telling, err, tc.told, tc.telling)
		}
		if listed := s.list(t, s.project)[0]; listed != e {
			t.Errorf("%s: Check = %+v, but the list has %+v", tc.name, e, listed)
		}
	}
}
