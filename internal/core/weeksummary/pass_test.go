package weeksummary

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/core/alerts"
	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/trackinghealth"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

func TestDue(t *testing.T) {
	for _, tc := range []struct {
		zone string
		from time.Time
	}{
		{"Asia/Kolkata", on(3, 16, 2).Add(30 * time.Minute)},
		{"Asia/Kathmandu", on(3, 16, 2).Add(15 * time.Minute)},
		{"America/New_York", on(3, 16, 12)},
	} {
		loc, end := zone(t, tc.zone), tc.from.Add(30*time.Hour)
		for _, now := range []time.Time{tc.from, end.Add(-time.Minute)} {
			if week, ok := due(loc, now); !ok || !week.Equal(on(3, 9, 0)) {
				t.Errorf("%s at %v: due = %v, %t, want the week of March 9", tc.zone, now, week, ok)
			}
		}
		for _, now := range []time.Time{tc.from.Add(-time.Minute), end} {
			if week, ok := due(loc, now); ok {
				t.Errorf("%s at %v: due = %v, want none", tc.zone, now, week)
			}
		}
	}
}

// losses fails to say that pug kept the events of a span while err is set, or when it could take forever, and keeps which
// spans it was asked about.
type losses struct {
	err   error
	mu    sync.Mutex // Two passes can ask at once.
	asked []insights.TimeWindow
}

func (l *losses) LostEvents(ctx context.Context, from, to time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, insights.TimeWindow{From: from.UTC(), To: to.UTC()})
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("asked without a time limit")
	}
	return l.err
}

// job returns a Job over f, once Ada is in the org, and what tells it whether pug lost events.
func (f *fixture) job() (*Job, *losses) {
	f.t.Helper()
	f.exec("insert into org_members (org_id, customer_id, role) values ($1, $2, 'ORG_ROLE_VIEWER')", f.org, f.ada)
	l := &losses{}
	return NewJob(f.pg, f.Service, l), l
}

// wants turns the weekly email about p on for customer.
func (f *fixture) wants(customer string, p Project) {
	f.t.Helper()
	f.exec("insert into alert_subscriptions (customer_id, project_id, week_summary_subscribed) values ($1, $2, true)", customer, p.ID)
}

// busyWeek stores 200 visitors of p from referrer in the week of March 9, and 70 in each of the four weeks before it.
func (f *fixture) busyWeek(p Project, referrer string) {
	f.t.Helper()
	wednesday := on(3, 11, 12)
	f.visit(p, wednesday, 200, map[string]string{"$referrerDomain": referrer}, "page_view")
	for week := range 4 {
		f.visit(p, wednesday.AddDate(0, 0, -7*(week+1)), 70, nil, "page_view")
	}
	f.visit(p, wednesday.AddDate(0, 0, -7*4-3), 1, nil, "page_view") // The oldest of the four is a whole one.
	f.store()
}

// wantWeeks checks each stored week as "project week quiet", in the order the projects were added.
func (f *fixture) wantWeeks(want ...string) {
	f.t.Helper()
	rows, err := f.pg.Query(f.t.Context(), "select project_id || ' ' || week || ' ' || quiet from week_summaries order by project_id, week")
	if err != nil {
		f.t.Fatalf("read the weeks: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || !slices.Equal(got, want) {
		f.t.Fatalf("weeks = %q, %v, want %q", got, err, want)
	}
}

func TestPassStoresEachWeekOnce(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	busy, quiet := f.project("Asia/Kolkata"), f.project("")
	f.wants(f.ada, busy)
	f.wants(f.ada, quiet)
	other := f.project("") // Ada chose another email about it
	f.exec("insert into alert_subscriptions (customer_id, project_id, subscribed) values ($1, $2, true)", f.ada, other.ID)
	left, bo, elsewhere := f.project(""), xid.New().String(), xid.New().String()
	f.exec("insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Bo', 'bo@example.com', '', '')", bo)
	f.exec("insert into orgs (id, display_name) values ($1, 'Elsewhere')", elsewhere)
	f.exec("insert into org_members (org_id, customer_id, role) values ($1, $2, 'ORG_ROLE_ADMIN')", elsewhere, bo)
	f.wants(bo, left) // Bo is in another org by now
	deleted := f.project("")
	f.wants(f.ada, deleted)
	f.exec("update projects set deletion_time = now() where id = $1", deleted.ID)

	f.busyWeek(busy, "news\x00.example")
	if _, err := f.notes.Create(t.Context(), busy.ID, f.ada, annotations.PersonNote{
		Text: "Card payments failed", Start: on(3, 11, 12), Category: commonannotationsv1.Category_CATEGORY_INCIDENT, ClientHost: "assistant.example",
	}); err != nil {
		t.Fatalf("create a note: %v", err)
	}

	var stored [2]int
	var passes sync.WaitGroup
	for i := range stored {
		passes.Go(func() {
			res, err := job.Pass(t.Context(), on(3, 16, 8))
			if err != nil {
				t.Errorf("Pass: %v", err)
			}
			stored[i] = res.Stored
		})
	}
	passes.Wait()
	if stored[0]+stored[1] != 2 {
		t.Errorf("two passes at once stored %v weeks, want 2 together", stored)
	}
	f.exec("update projects set reporting_timezone = 'America/New_York'")
	for _, now := range []time.Time{on(3, 16, 9), on(3, 16, 12)} { // at 12:00 it is 8:00 AM in New York
		if res, err := job.Pass(t.Context(), now); err != nil || res != (Result{}) {
			t.Errorf("a pass at %v = %+v, %v, want nothing due", now, res, err)
		}
	}
	f.wantWeeks(busy.ID+" 2026-03-09 false", quiet.ID+" 2026-03-09 true")

	var details []byte
	if err := f.pg.QueryRow(t.Context(), "select details from week_summaries where project_id = $1", busy.ID).Scan(&details); err != nil {
		t.Fatalf("read the week: %v", err)
	}
	var s findingsv1.WeekSummary
	if err := protojson.Unmarshal(details, &s); err != nil {
		t.Fatalf("decode the week: %v", err)
	}
	if n := s.GetWentWrong()[0]; n.GetText() != "Card payments failed" || n.HasAuthorDisplayName() || n.HasClientHost() {
		t.Errorf("the stored note = %v, want its text, and not who wrote it or from where", n)
	}
	if got := s.GetChanges()[0].GetValue(); got != "news.example" {
		t.Errorf("the source that moved = %q, want it without its NUL", got)
	}
}

func TestPassGoesOn(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	nowhere, broken, fine := f.project("Nowhere/Land"), f.project(""), f.project("")
	for _, p := range []Project{nowhere, broken, fine} {
		f.wants(f.ada, p)
	}
	f.goal(broken, "Click", "click")
	whole, now := f.findings, on(3, 16, 8)
	f.findings = failing{whole, "click", errors.New("too slow")}
	res, err := job.Pass(t.Context(), now)
	if want := (Result{Due: 2, Stored: 1, Quiet: 1, Failed: 2}); err == nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v and an error", res, err, want)
	}
	if says := err.Error(); !strings.Contains(says, nowhere.ID) || !strings.Contains(says, broken.ID) || strings.Contains(says, fine.ID) {
		t.Errorf("Pass: %v, want it to name %s and %s alone", err, nowhere.ID, broken.ID)
	}

	f.findings = whole
	if res, _ := job.Pass(t.Context(), now.Add(15*time.Minute)); res != (Result{Due: 1, Stored: 1, Quiet: 1, Failed: 1}) {
		t.Errorf("the next pass = %+v, want the week that failed", res)
	}
}

// withoutNames passes reads on to ClickHouse, but the one of what came under pug's own names fails.
type withoutNames struct{ chdriver.Conn }

func (c withoutNames) Query(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
	if strings.Contains(query, "own_counts") {
		return nil, errors.New("too slow")
	}
	return c.Conn.Query(ctx, query, args...)
}

// rename stores visits to p up to March 15, whose sign_up is called signup from the 12th on.
func (f *fixture) rename(p Project) {
	for n := -30; n < 7; n++ {
		kind := "sign_up"
		if n > 2 {
			kind = "signup"
		}
		f.visit(p, on(3, 9+n, 7), 10, nil, "page_view", kind)
	}
	f.store()
}

// An event that was only renamed must not be stored as one that stopped, unless the read that would tell never works.
func TestPassAsksAgainAboutARename(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	renamed, other := f.project("Asia/Kolkata"), f.project("Asia/Kolkata")
	f.wants(f.ada, renamed)
	f.wants(f.ada, other)
	f.rename(renamed)
	whole, unread := f.health, trackinghealth.NewService(&chdb.Conn{Conn: withoutNames{f.ch.Conn.Conn}}, nil)
	monday := on(3, 16, 2).Add(30 * time.Minute) // 8:00 AM in Kolkata
	ten := monday.Add(2 * time.Hour)

	f.health = unread
	// Whoever asks for the week gets no answer either.
	if got, err := f.Summarize(t.Context(), renamed, time.Time{}, monday); err == nil {
		t.Errorf("Summarize = %v, want an error", got)
	}
	res, err := job.Pass(t.Context(), monday)
	if want := (Result{Due: 2, Stored: 1, Quiet: 1, Failed: 1}); err == nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v and an error", res, err, want)
	}
	if says := err.Error(); !strings.Contains(says, renamed.ID) || strings.Contains(says, other.ID) {
		t.Errorf("Pass: %v, want it to name %s alone", err, renamed.ID)
	}
	if res, err := job.Pass(t.Context(), ten.Add(-time.Minute)); err == nil || res != (Result{Due: 1, Failed: 1}) {
		t.Errorf("a pass at 9:59 AM = %+v, %v, want the week to fail again", res, err)
	}
	f.wantWeeks(other.ID + " 2026-03-09 true")

	f.health = whole
	if res, err := job.Pass(t.Context(), ten.Add(-time.Minute)); err != nil || res != (Result{Due: 1, Stored: 1, Quiet: 1}) {
		t.Errorf("a pass that can tell = %+v, %v, want the week stored, and quiet", res, err)
	}
	f.exec("delete from week_summaries where project_id = $1", renamed.ID)
	f.health = unread
	if res, err := job.Pass(t.Context(), ten); err != nil || res != (Result{Due: 1, Stored: 1}) {
		t.Errorf("a pass at 10:00 AM = %+v, %v, want the week stored as it is", res, err)
	}
	f.wantWeeks(renamed.ID+" 2026-03-09 false", other.ID+" 2026-03-09 true")
}

// A project that moves east skips hours in which its week is due. The furthest move there is, from the zone furthest
// behind to the one furthest ahead, must not lose a week that was put off.
func TestPassStoresAWeekPutOffBeforeAMove(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	p := f.project("Etc/GMT+12")
	f.wants(f.ada, p)
	f.rename(p)
	f.health = trackinghealth.NewService(&chdb.Conn{Conn: withoutNames{f.ch.Conn.Conn}}, nil)
	now := on(3, 16, 22).Add(-time.Minute) // 9:59 AM there, the last minute of the wait
	if res, err := job.Pass(t.Context(), now); err == nil || res != (Result{Due: 1, Failed: 1}) {
		t.Fatalf("the pass before the move = %+v, %v, want the week put off", res, err)
	}
	f.exec("update projects set reporting_timezone = 'Etc/GMT-14' where id = $1", p.ID)
	// It is Tuesday there, 12:14 PM.
	if res, err := job.Pass(t.Context(), now.Add(15*time.Minute)); err != nil || res != (Result{Due: 1, Stored: 1}) {
		t.Errorf("the next pass, after the move = %+v, %v, want the week stored", res, err)
	}
	f.wantWeeks(p.ID + " 2026-03-09 false")
}

// Pug lost events in the week, or can't tell, and nobody may get an email that calls its own loss theirs.
func TestPassHoldsAWeekBack(t *testing.T) {
	f := setup(t)
	job, lost := f.job()
	one, two, kolkata := f.project(""), f.project(""), f.project("Asia/Kolkata")
	for _, p := range []Project{one, two, kolkata} {
		f.wants(f.ada, p)
	}
	lost.err = errors.New("everyone fell on Wednesday")
	now := on(3, 16, 8)
	res, err := job.Pass(t.Context(), now)
	if want := (Result{Due: 3, Held: 3}); res != want || !errors.Is(err, lost.err) {
		t.Fatalf("Pass = %+v, %v, want %+v and why", res, err, want)
	}
	// One error for each span, and not for each project.
	if n := strings.Count(err.Error(), lost.err.Error()); n != 2 {
		t.Errorf("Pass gives the reason %d times, want once for each time zone's week: %v", n, err)
	}
	f.wantWeeks()
	early := 5*time.Hour + 30*time.Minute
	utc, ist := insights.TimeWindow{From: on(3, 9, 0), To: on(3, 16, 0)}, insights.TimeWindow{From: on(3, 9, 0).Add(-early), To: on(3, 16, 0).Add(-early)}
	if len(lost.asked) != 2 || !slices.Contains(lost.asked, utc) || !slices.Contains(lost.asked, ist) {
		t.Errorf("asked about %v, want %v and %v once each", lost.asked, utc, ist)
	}

	lost.err, lost.asked = nil, nil
	if res, err := job.Pass(t.Context(), now.Add(15*time.Minute)); err != nil || res != (Result{Due: 3, Stored: 3, Quiet: 3}) {
		t.Fatalf("the next pass = %+v, %v, want the three stored", res, err)
	}
	lost.asked = nil
	if _, err := job.Pass(t.Context(), now.Add(30*time.Minute)); err != nil || len(lost.asked) > 0 {
		t.Errorf("with every week stored, Pass asks about %v, %v, want nothing", lost.asked, err)
	}
}

// stopping ends the pass's time as it starts to count, for one project or, without its id, for any.
type stopping struct {
	explainer
	stop      context.CancelFunc
	projectID string
}

func (s stopping) Visitors(ctx context.Context, projectID string, span insights.TimeWindow) (*insightsv1.InsightQuerySpec, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("a project that hangs would use up the pass")
	}
	if s.projectID == "" || s.projectID == projectID {
		s.stop()
	}
	return s.explainer.Visitors(ctx, projectID, span)
}

func TestPassCutShort(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	one, other := f.project(""), f.project("")
	f.wants(f.ada, one)
	f.wants(f.ada, other)
	ctx, stop := context.WithCancel(t.Context())
	f.findings = stopping{explainer: f.findings, stop: stop}
	res, err := job.Pass(ctx, on(3, 16, 8))
	if want := (Result{Due: 1, Failed: 1}); !errors.Is(err, context.Canceled) || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v", res, err, want)
	}
	if says := err.Error(); !strings.Contains(says, "cut short") || strings.Contains(says, one.ID) == strings.Contains(says, other.ID) {
		t.Errorf("Pass: %v, want one error for all that is left", err)
	}
}

// A project that uses up every pass that gets to it doesn't keep another from its week.
func TestPassReachesEveryProject(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	slow, fine := f.project(""), f.project("")
	f.wants(f.ada, slow)
	f.wants(f.ada, fine)
	whole := f.findings
	for range 40 { // The order is random, and one time in 2^40 the slow one is first in all of them.
		ctx, stop := context.WithCancel(t.Context())
		f.findings = stopping{whole, stop, slow.ID}
		res, _ := job.Pass(ctx, on(3, 16, 8))
		stop()
		if res.Stored > 0 {
			f.wantWeeks(fine.ID + " 2026-03-09 true")
			return
		}
	}
	t.Error("no pass got to the project behind the slow one")
}

func TestPassEmptiesOldWeeks(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	p, now := f.project(""), on(3, 16, 8)
	old, recent := xid.New().String(), xid.New().String()
	const insert = `insert into week_summaries (id, project_id, week, quiet, details, create_time) values ($1, $2, $3, false, '{"quiet": false}', $4)`
	f.exec(insert, old, p.ID, on(3, 2, 0), now.AddDate(0, 0, -8))
	f.exec(insert, recent, p.ID, on(3, 9, 0), now.AddDate(0, 0, -6))
	f.exec(`insert into alert_emails (id, week_summary_id, customer_id, unsubscribe_token, state, next_attempt_time, create_time, sent_time)
		values ($1, $2, $3, 'token', 'sent', $4, $4, $4)`, xid.New().String(), old, f.ada, now.AddDate(0, 0, -8))

	if res, err := job.Pass(t.Context(), now); err != nil || res != (Result{}) {
		t.Fatalf("Pass = %+v, %v, want nothing due", res, err)
	}
	for id, want := range map[string]string{old: "{}", recent: `{"quiet": false}`} {
		var details string
		if err := f.pg.QueryRow(t.Context(), "select details::text from week_summaries where id = $1", id).Scan(&details); err != nil || details != want {
			t.Errorf("a week's details = %s, %v, want %s", details, err, want)
		}
	}
	want := alerts.Alert{Kind: alerts.WeekSummary, ProjectID: p.ID, ProjectName: p.ID}
	if got, err := alerts.NewService(f.pg).AlertByToken(t.Context(), "token"); err != nil || got != want {
		t.Errorf("the old email's unsubscribe link = %+v, %v, want %+v", got, err, want)
	}
}

// mailbox keeps who is sent a weekly email, and its headline.
type mailbox struct {
	alerts.Mailer // Nil, since no other kind is sent.
	got           []string
}

func (m *mailbox) SendWeekSummary(_ context.Context, to string, a email.WeekSummary, _ string) error {
	m.got = append(m.got, to+": "+a.Headline)
	return nil
}

func TestWeekFromEventsToEmail(t *testing.T) {
	f := setup(t)
	job, _ := f.job()
	emails := alerts.NewService(f.pg)
	p := f.project("Asia/Kolkata")
	f.wants(f.ada, p)
	f.exec("update customers set email_verified_at = now() where id = $1", f.ada)
	f.busyWeek(p, "news.example")

	var m mailbox
	cfg := alerts.PassConfig{
		Sends: alerts.Kinds{WeekSummary: true}, APIBaseURL: "https://api.example.com", DashboardBaseURL: "https://app.example.com",
	}
	monday := on(3, 16, 2).Add(30 * time.Minute) // 8:00 AM in Kolkata
	for _, now := range []time.Time{monday, monday.Add(15 * time.Minute)} {
		if _, err := job.Pass(t.Context(), now); err != nil {
			t.Fatalf("work out the week: %v", err)
		}
		if _, err := emails.Pass(t.Context(), &m, cfg, now); err != nil {
			t.Fatalf("send it: %v", err)
		}
	}
	if want := []string{"ada@example.com: " + p.ID + " had 200 visitors last week, more than usual"}; !slices.Equal(m.got, want) {
		t.Errorf("emails = %q, want %q", m.got, want)
	}
}
