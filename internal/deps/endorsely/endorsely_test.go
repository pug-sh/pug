package endorsely

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Config{APISecret: "sec_test", OrgID: "org-uuid"})
	if err != nil {
		t.Fatal(err)
	}
	c.url = srv.URL
	return c
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func TestRawCentsTellsNoCommissionFromZero(t *testing.T) {
	for raw, want := range map[string]string{"": "none", "null": "none", "0": "0", "800": "800", `"7.6"`: "8"} {
		got := "none"
		if c := rawCents(json.RawMessage(raw)); c != nil {
			got = strconv.FormatInt(*c, 10)
		}
		if got != want {
			t.Errorf("rawCents(%q) = %s, want %s", raw, got, want)
		}
	}
}

func TestNewNeedsBothOrNeither(t *testing.T) {
	if c, err := New(Config{}); c != nil || err != nil {
		t.Fatalf("neither: got %v, %v; want the program off", c, err)
	}
	if _, err := New(Config{APISecret: "sec"}); err == nil {
		t.Fatal("secret alone: want an error")
	}
	if _, err := New(Config{OrgID: " org "}); err == nil {
		t.Fatal("org id alone: want an error")
	}
	if c, err := New(Config{APISecret: "sec", OrgID: "org"}); c == nil || err != nil {
		t.Fatalf("both: got %v, %v", c, err)
	}
}

func TestReferSendsTheRequestEndorselyDocuments(t *testing.T) {
	var got []map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer sec_test" {
			t.Errorf("Authorization = %q", auth)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		got = append(got, body)
		_, _ = w.Write([]byte(`{"success":true,"data":{"id":"conv_1","amount":4000,"commission":800,"status":"processed"}}`))
	})

	if _, err := c.Refer(t.Context(), Referral{ReferralID: "ref-1", CustomerID: "org_1"}); err != nil {
		t.Fatal(err)
	}
	conv, err := c.Refer(t.Context(), Referral{ReferralID: "ref-1", CustomerID: "org_1", AmountCents: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if conv.ID != "conv_1" || conv.CommissionCents == nil || *conv.CommissionCents != 800 {
		t.Fatalf("conversion = %+v", conv)
	}

	lead, payment := got[0], got[1]
	want := map[string]any{"referralId": "ref-1", "organizationId": "org-uuid", "customerId": "org_1", "status": "Signed Up"}
	if len(lead) != len(want) {
		t.Errorf("lead body = %v", lead)
	}
	for k, v := range want {
		if lead[k] != v {
			t.Errorf("lead %s = %v, want %v", k, lead[k], v)
		}
	}
	if payment["amount"] != float64(4000) || payment["status"] != nil {
		t.Errorf("payment body = %v", payment)
	}
}

func TestReferSortsEveryOutcome(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"recorded", 200, `{"success":true,"data":{"id":12,"commission":"7.6"}}`, "recorded"},
		{"unknown referral", 404, `{"success":false,"error":"Invalid referral ID provided"}`, "refused"},
		{"bad request", 400, `{"success":false,"error":"Missing referralId"}`, "refused"},
		{"wrong secret", 401, `{"success":false,"error":"Unauthorized"}`, "not recorded"},
		{"forbidden", 403, ``, "not recorded"},
		{"rate limited", 429, `Too Many Requests`, "rate limited"},
		{"server error", 500, `{"success":false,"error":"boom"}`, "unknown"},
		{"error page", 404, `<html>Not Found</html>`, "unknown"},
		{"error from a proxy", 400, `{"error":"Bad Request"}`, "unknown"},
		{"unconfirmed success", 200, `{"success":false}`, "unknown"},
		{"unreadable success", 200, `<html>`, "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				answer(tc.status, tc.body)(w, r)
			})
			conv, err := c.Refer(t.Context(), Referral{ReferralID: "ref-1", CustomerID: "org_1", AmountCents: 100})
			if n := hits.Load(); n != 1 {
				t.Errorf("%d requests, want exactly one", n)
			}
			if tc.want == "recorded" {
				if err != nil || conv.ID != "12" || *conv.CommissionCents != 8 {
					t.Fatalf("got %+v, %v", conv, err)
				}
				return
			}
			apiErr, ok := errors.AsType[*Error](err)
			if !ok || apiErr.Status != tc.status {
				t.Fatalf("err = %v, want an *Error with status %d", err, tc.status)
			}
			got := "unknown"
			switch {
			case errors.Is(err, ErrRefused):
				got = "refused"
			case errors.Is(err, ErrRateLimited) && errors.Is(err, ErrNotRecorded):
				got = "rate limited"
			case errors.Is(err, ErrNotRecorded):
				got = "not recorded"
			}
			if got != tc.want {
				t.Errorf("outcome of %v = %s, want %s", err, got, tc.want)
			}
		})
	}
}

func TestReferDoesNotFollowARedirect(t *testing.T) {
	var hits atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/moved" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/moved", http.StatusSeeOther)
	})
	_, err := c.Refer(t.Context(), Referral{ReferralID: "ref-1", AmountCents: 100})
	if n := hits.Load(); n != 1 || err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrNotRecorded) {
		t.Fatalf("%d requests, err = %v; want one request and an unknown outcome", n, err)
	}
}

func TestReferWithNoConnectionIsNotRecorded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	c, _ := New(Config{APISecret: "sec", OrgID: "org"})
	c.url = "http://" + addr
	_, err = c.Refer(t.Context(), Referral{ReferralID: "ref-1", AmountCents: 100})
	if !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("err = %v, want ErrNotRecorded", err)
	}
}

func TestReferThatTimesOutIsUnknown(t *testing.T) {
	release := make(chan struct{})
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	c.http = &http.Client{Timeout: 50 * time.Millisecond}

	_, err := c.Refer(t.Context(), Referral{ReferralID: "ref-1", AmountCents: 100})
	if err == nil || errors.Is(err, ErrNotRecorded) || errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want an unknown outcome", err)
	}
}

// Endorsely may have recorded a call it read. Not recorded would make the pass
// drop its claim and send the payment again.
func TestReferWhoseConnectionDropsAfterTheRequestIsUnknown(t *testing.T) {
	var hits atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
		_ = conn.Close()
	})
	_, err := c.Refer(t.Context(), Referral{ReferralID: "ref-1", AmountCents: 100})
	if n := hits.Load(); n != 1 || err == nil || errors.Is(err, ErrNotRecorded) || errors.Is(err, ErrRefused) {
		t.Fatalf("%d requests, err = %v; want one request and an unknown outcome", n, err)
	}
}
