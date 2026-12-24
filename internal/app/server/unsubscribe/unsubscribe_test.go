package unsubscribe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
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

const (
	dashboardURL = "https://app.example.com"
	urlencoded   = "application/x-www-form-urlencoded"
)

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
	members      map[string]string // the id of each name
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
		org: xid.New().String(), project: xid.New().String(), members: map[string]string{},
		now: time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC),
	}
	Mount(h.mux, h.alerts, dashboardURL+"/")
	h.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", h.org)
	h.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, $3)", h.project, h.org, project)
	for _, name := range members {
		id := xid.New().String()
		h.members[name] = id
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
		Sends: corealerts.Kinds{TrafficGap: true}, APIBaseURL: "https://api.example.com", DashboardBaseURL: dashboardURL,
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
	contentType := ""
	if body != "" {
		contentType = urlencoded
	}
	return h.send(method, url, contentType, body)
}

func (h *harness) send(method, url, contentType, body string) (*http.Response, string) {
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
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

// emailTo stores an email of a kind to a member, which is all its link needs, and
// returns the link's token.
func (h *harness) emailTo(t *testing.T, name string, kind corealerts.Kind) string {
	t.Helper()
	subject, column, token := xid.New().String(), "annotation_id", xid.New().String()
	if kind == corealerts.WeekSummary {
		column = "week_summary_id"
		h.exec(t, `insert into week_summaries (id, project_id, week, quiet, details, create_time)
			values ($1, $2, date '2026-03-09' + 7 * (select count(*) from week_summaries)::int, false, '{}', now())`, subject, h.project)
	} else {
		h.exec(t, `insert into annotations (id, project_id, start_time, end_time, text, origin, details, group_key)
			values ($1, $2, now() - interval '2 days', now(), 'A note', $3, '{}', 'a group')`, subject, h.project, string(kind))
	}
	h.exec(t, `insert into alert_emails (id, `+column+`, customer_id, unsubscribe_token, state, next_attempt_time, create_time, sent_time)
		values ($1, $2, $3, $4, 'sent', now(), now(), now())`, xid.New().String(), subject, h.members[name], token)
	return token
}

func TestUnsubscribeStopsOneKindOrAll(t *testing.T) {
	h := newHarness(t, "Acme Web", "ann")
	var form bytes.Buffer
	parts := multipart.NewWriter(&form)
	if err := errors.Join(parts.WriteField("List-Unsubscribe", "One-Click"), parts.Close()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []struct {
		kind  corealerts.Kind
		path  string           // which emails already sent link to
		when  string           // what the page says the kind is about
		other corealerts.Kinds // what is left once it is off
	}{
		{corealerts.TrafficGap, "/alerts/unsubscribe", "when visitors to Acme Web fall far below usual.",
			corealerts.Kinds{TrafficSource: true, WeekSummary: true}},
		{corealerts.TrafficSource, "/alerts/unsubscribe/traffic-source", "when a source sends Acme Web far more visitors than usual.",
			corealerts.Kinds{TrafficGap: true, WeekSummary: true}},
		{corealerts.WeekSummary, "/alerts/unsubscribe/week-summary", "when something stood out on Acme Web the week before.",
			corealerts.Kinds{TrafficGap: true, TrafficSource: true}},
	} {
		for _, tc := range []struct {
			name, contentType, body string
			all                     bool
		}{
			{"the first button", "", "", false},
			{"a mail app", urlencoded, "List-Unsubscribe=One-Click", false},
			{"a mail app, multipart", parts.FormDataContentType(), form.String(), false},
			{"a body that can't be read", urlencoded, "%zz", false},
			{"the second button", urlencoded, "all=1", true},
		} {
			t.Run(string(kind.kind)+", "+tc.name, func(t *testing.T) {
				h.exec(t, "delete from alert_subscriptions")
				h.exec(t, "insert into alert_subscriptions (customer_id, project_id, week_summary_subscribed) values ($1, $2, true)",
					h.members["ann"], h.project)
				url := "https://api.example.com" + kind.path + "?token=" + h.emailTo(t, "ann", kind.kind)
				if _, page := h.do(http.MethodGet, url, ""); !strings.Contains(page, kind.when) || !strings.Contains(page, `<button name="all" value="1"`) {
					t.Fatalf("the page doesn't say what it stops, or can't stop every email:\n%s", page)
				}
				want, says := kind.other, kind.when
				if tc.all {
					want, says = corealerts.Kinds{}, "You will get no more emails about Acme Web."
				}
				res, page := h.send(http.MethodPost, url, tc.contentType, tc.body)
				if res.StatusCode != http.StatusOK || !strings.Contains(page, says) {
					t.Fatalf("POST = %d, want a page saying %q:\n%s", res.StatusCode, says, page)
				}
				got, err := h.alerts.Subscribed(t.Context(), h.members["ann"], h.project)
				if err != nil || got != want {
					t.Fatalf("Subscribed = %+v, %v, want %+v", got, err, want)
				}
			})
		}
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
