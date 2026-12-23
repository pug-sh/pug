package unsubscribe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const dashboardURL = "https://app.example.com"

// outbox is an email provider that keeps what it is given.
type outbox struct{ sent []coreemail.Message }

func (o *outbox) Send(_ context.Context, msg coreemail.Message) error {
	o.sent = append(o.sent, msg)
	return nil
}

type harness struct {
	pg           *pgxpool.Pool
	alerts       *corealerts.Service
	mux          *http.ServeMux
	org, project string
	now          time.Time
}

// newHarness serves the page for a project with one member for each name.
func newHarness(t *testing.T, project string, members ...string) *harness {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	h := &harness{
		pg: pg, alerts: corealerts.NewService(pg), mux: http.NewServeMux(),
		org: xid.New().String(), project: xid.New().String(),
		now: time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC),
	}
	Mount(h.mux, h.alerts, dashboardURL+"/")
	h.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", h.org)
	h.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, $3)", h.project, h.org, project)
	for _, name := range members {
		id := xid.New().String()
		h.exec(t, `insert into customers (id, display_name, email, email_verified_at, password_hash, picture_uri)
			values ($1, $2, $3, now(), '', '')`, id, name, name+"@example.com")
		h.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, 'ORG_ROLE_MEMBER')", h.org, id)
	}
	return h
}

func (h *harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// emails has the project's visitors fall away once more, a week after the last
// time, and returns what a pass sends about it.
func (h *harness) emails(t *testing.T) []coreemail.Message {
	t.Helper()
	h.now = h.now.AddDate(0, 0, 7)
	id, _, err := coreannotations.NewService(h.pg).WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID:  h.project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_GAP,
		GroupKey:   "project",
		EndedAfter: h.now.AddDate(0, 0, -1),
		Span:       coreannotations.Span{Start: h.now.AddDate(0, 0, -2), End: h.now},
		Text:       "Visitors fell",
		Details:    annotationsv1.TrafficGapDetails_builder{UsualDailyVisitorCount: proto.Int64(60)}.Build(),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(t, "update annotations set create_time = $2 where id = $1", id, h.now)
	var o outbox
	mailer, err := coreemail.NewService(coreemail.Config{DashboardBaseURL: dashboardURL, From: "alerts@example.com"}, &o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.alerts.Pass(t.Context(), mailer, corealerts.PassConfig{
		Enabled: true, APIBaseURL: "https://api.example.com", DashboardBaseURL: dashboardURL,
	}, h.now); err != nil {
		t.Fatal(err)
	}
	return o.sent
}

// recipients is who emails sends to now.
func (h *harness) recipients(t *testing.T) string {
	t.Helper()
	var to []string
	for _, msg := range h.emails(t) {
		to = append(to, strings.TrimSuffix(msg.To, "@example.com"))
	}
	slices.Sort(to)
	return strings.Join(to, " ")
}

// link is the address in an email's List-Unsubscribe header.
func link(t *testing.T, msg coreemail.Message) string {
	t.Helper()
	header := msg.UnsubscribeHeaders()["List-Unsubscribe"]
	url := strings.TrimSuffix(strings.TrimPrefix(header, "<"), ">")
	if header != "<"+url+">" || !strings.Contains(url, "/alerts/unsubscribe?token=") {
		t.Fatalf("List-Unsubscribe is %q", header)
	}
	return url
}

func (h *harness) do(method, url, body string) (*http.Response, string) {
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	res := rec.Result()
	page, _ := io.ReadAll(res.Body)
	return res, string(page)
}

// Mail scanners open every link in an email.
func TestOpeningChangesNothing(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann")
	url := link(t, h.emails(t)[0])
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		res, page := h.do(method, url, "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d", method, res.StatusCode)
		}
		if method == http.MethodGet && (!strings.Contains(page, "Acme Web") || !strings.Contains(page, `<form method="post">`)) {
			t.Fatalf("the page names no project or has no button:\n%s", page)
		}
		for header, want := range map[string]string{
			"Content-Type":            "text/html; charset=utf-8",
			"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'",
			"Cache-Control":           "no-store",
			"Referrer-Policy":         "no-referrer",
			"X-Robots-Tag":            "noindex",
		} {
			if got := res.Header.Get(header); got != want {
				t.Errorf("%s: %s = %q, want %q", method, header, got, want)
			}
		}
	}
	if got := h.recipients(t); got != "ann" {
		t.Fatalf("after opening the link, the next alert went to %q, want ann", got)
	}
}

func TestButtonUnsubscribes(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann")
	url := link(t, h.emails(t)[0])
	// A form with no fields posts an empty body. Pressing it twice is fine.
	for range 2 {
		res, page := h.do(http.MethodPost, url, "")
		if res.StatusCode != http.StatusOK || !strings.Contains(page, "Acme Web") {
			t.Fatalf("POST = %d:\n%s", res.StatusCode, page)
		}
		if want := `href="` + dashboardURL + "/p/" + h.project + `/settings/notifications"`; !strings.Contains(page, want) {
			t.Fatalf("the page doesn't link to the setting, %s:\n%s", want, page)
		}
	}
	if got := h.recipients(t); got != "" {
		t.Fatalf("after unsubscribing, the next alert went to %q", got)
	}
}

// The whole path of a mail app's own unsubscribe button (RFC 8058): the address
// comes from the email's header, and the request has no cookies and no Origin.
func TestUnsubscribeFromASentEmail(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann", "bob", "cat")
	sent := h.emails(t)
	if len(sent) != 3 {
		t.Fatalf("%d emails, want 3", len(sent))
	}
	i := slices.IndexFunc(sent, func(m coreemail.Message) bool { return m.To == "bob@example.com" })
	if post := sent[i].UnsubscribeHeaders()["List-Unsubscribe-Post"]; post != "List-Unsubscribe=One-Click" {
		t.Fatalf("List-Unsubscribe-Post is %q", post)
	}
	if res, _ := h.do(http.MethodPost, link(t, sent[i]), "List-Unsubscribe=One-Click"); res.StatusCode != http.StatusOK {
		t.Fatalf("POST = %d", res.StatusCode)
	}
	if got := h.recipients(t); got != "ann cat" {
		t.Fatalf("after bob unsubscribed, the next alert went to %q", got)
	}
}

func TestUnknownToken(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann")
	h.emails(t)
	for name, query := range map[string]string{
		"missing":   "",
		"empty":     "?token=",
		"unknown":   "?token=ABCDEFGHIJKLMNOPQRSTUVWXYZ",
		"with NUL":  "?token=A%00B",
		"not UTF-8": "?token=%ff",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			res, page := h.do(method, "https://api.example.com/alerts/unsubscribe"+query, "")
			if res.StatusCode != http.StatusNotFound || strings.Contains(page, "<form") {
				t.Errorf("%s token: %s = %d:\n%s", name, method, res.StatusCode, page)
			}
		}
	}
	if got := h.recipients(t); got != "ann" {
		t.Fatalf("the next alert went to %q, want ann", got)
	}
}

func TestOtherMethods(t *testing.T) {
	mux := http.NewServeMux()
	Mount(mux, nil, dashboardURL)
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodOptions} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/alerts/unsubscribe?token=x", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want %d", method, rec.Code, http.StatusMethodNotAllowed)
		}
	}
}

func TestProjectNameIsEscaped(t *testing.T) {
	h := newHarness(t, `<script>alert(1)</script>"&`, "ann")
	url := link(t, h.emails(t)[0])
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if _, page := h.do(method, url, ""); strings.Contains(page, "<script") || !strings.Contains(page, "&lt;script&gt;") {
			t.Errorf("%s: the project's name isn't escaped:\n%s", method, page)
		}
	}
}

// Without PUG_DASHBOARD_BASE_URL there is no setting to link to.
func TestNoDashboard(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann")
	url := link(t, h.emails(t)[0])
	h.mux = http.NewServeMux()
	Mount(h.mux, h.alerts, "")
	if res, page := h.do(http.MethodPost, url, ""); res.StatusCode != http.StatusOK || strings.Contains(page, "href=") {
		t.Fatalf("POST = %d:\n%s", res.StatusCode, page)
	}
}

// A mail app goes by the status, so a failure must not look like a success.
func TestFailureIsNotSuccess(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann")
	url := link(t, h.emails(t)[0])
	h.pg.Close()
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if res, page := h.do(method, url, ""); res.StatusCode != http.StatusInternalServerError || strings.Contains(page, "<form") {
			t.Errorf("%s = %d:\n%s", method, res.StatusCode, page)
		}
	}
}
