package alerts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// start is when a test's first pass runs.
var start = time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)

var enabled = PassConfig{
	Sends:            Kinds{TrafficGap: true, TrafficSource: true, WeekSummary: true},
	APIBaseURL:       "https://api.example.com",
	DashboardBaseURL: "https://app.example.com",
}

// mail is one send, with the alert of its kind.
type mail struct {
	to    string
	alert coreemail.TrafficGapAlert
	surge coreemail.TrafficSourceAlert
	week  coreemail.WeekSummary
	key   string
}

// fakeMailer keeps what it is asked to send, then answers with fail.
type fakeMailer struct {
	mails []mail
	fail  func(to string) error
}

func (m *fakeMailer) SendTrafficGap(ctx context.Context, to string, a coreemail.TrafficGapAlert, key string) error {
	return m.send(ctx, mail{to: to, alert: a, key: key})
}

func (m *fakeMailer) SendTrafficSource(ctx context.Context, to string, a coreemail.TrafficSourceAlert, key string) error {
	return m.send(ctx, mail{to: to, surge: a, key: key})
}

func (m *fakeMailer) SendWeekSummary(ctx context.Context, to string, a coreemail.WeekSummary, key string) error {
	return m.send(ctx, mail{to: to, week: a, key: key})
}

func (m *fakeMailer) send(ctx context.Context, sent mail) error {
	m.mails = append(m.mails, sent)
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("a provider that hangs would hold up the pass")
	}
	if m.fail == nil {
		return nil
	}
	return m.fail(sent.to)
}

func (m *fakeMailer) recipients() string {
	var to []string
	for _, sent := range m.mails {
		to = append(to, strings.TrimSuffix(sent.to, "@example.com"))
	}
	return strings.Join(to, " ")
}

// always fails every send with err.
func always(err error) func(string) error { return func(string) error { return err } }

func (f *fixture) pass(t *testing.T, m Mailer, after time.Duration) (Result, error) {
	t.Helper()
	return f.svc.Pass(t.Context(), m, enabled, start.Add(after))
}

// crash makes a pass that dies while it sends an email, so the try leaves no result.
func (f *fixture) crash(t *testing.T, m *fakeMailer, after time.Duration) {
	t.Helper()
	m.fail = func(string) error { panic("the job dies here") }
	defer func() {
		if recover() == nil {
			t.Errorf("the pass at %s didn't reach the mailer", after)
		}
	}()
	_, _ = f.pass(t, m, after)
}

// lastVisitor is when the last half hour with a visitor starts, in gapDetails.
var lastVisitor = start.Add(-40 * time.Hour)

// gapDetails is a gap note's: 3 visitors, then none, where 60 a day is usual.
func gapDetails(visitors int64) *annotationsv1.TrafficGapDetails {
	return annotationsv1.TrafficGapDetails_builder{
		UsualDailyVisitorCount:   proto.Int64(60),
		FirstWindowVisitorCount:  proto.Int64(3),
		SecondWindowVisitorCount: proto.Int64(0),
		VisitorCount:             proto.Int64(visitors),
		AverageDailyVisitors:     proto.Float64(float64(visitors) / 2),
		DailyVisitorCounts:       []int64{58, 61, 60, 3, 0},
		LastVisitorTime:          timestamppb.New(lastVisitor),
		LastRelease: commonreleasesv1.Release_builder{
			Hostname: proto.String("example.com"), ReleaseTime: timestamppb.New(lastVisitor.Add(-10 * time.Minute)),
		}.Build(),
	}.Build()
}

// gapNote writes a traffic gap note as the notes pass does, created at created.
func (f *fixture) gapNote(t *testing.T, project string, created time.Time) string {
	t.Helper()
	id, _, err := coreannotations.NewService(f.pg).WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID:  project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_GAP,
		GroupKey:   "project",
		EndedAfter: created.Add(-24 * time.Hour),
		Span:       coreannotations.Span{Start: created.Add(-48 * time.Hour), End: created},
		Text:       "Visitors fell",
		Details:    gapDetails(3),
		Emoji:      string(rune(0x26A0)),
		Category:   commonannotationsv1.Category_CATEGORY_DATA,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, "update annotations set create_time = $2 where id = $1", id, created)
	return id
}

// extendGapNote moves the note's end on, as a later notes pass does.
func (f *fixture) extendGapNote(t *testing.T, project string, end time.Time) {
	t.Helper()
	notes := coreannotations.NewService(f.pg)
	live, err := notes.LivePugNote(t.Context(), project, annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, "project", end.Add(-48*time.Hour))
	if err != nil || live == nil {
		t.Fatalf("live note: %v, %v", live, err)
	}
	if _, extended, err := notes.WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID:  project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_GAP,
		GroupKey:   "project",
		EndedAfter: end.Add(-48 * time.Hour),
		Live:       live,
		Span:       coreannotations.Span{Start: live.Span.Start, End: end},
		Text:       "Visitors still away",
		Details:    gapDetails(4),
	}); err != nil || !extended {
		t.Fatalf("extend note: %v, %v", extended, err)
	}
}

// wantEmails checks each stored email as "name state tries", by name.
func (f *fixture) wantEmails(t *testing.T, want ...string) {
	t.Helper()
	f.wantRows(t, `select c.display_name || ' ' || e.state || ' ' || e.attempt_count
		from alert_emails e join customers c on c.id = e.customer_id order by c.display_name`, want...)
}

// reason is the only stored email's error, "" for none.
func (f *fixture) reason(t *testing.T) string {
	t.Helper()
	var reason string
	if err := f.pg.QueryRow(t.Context(), "select coalesce(error, '') from alert_emails").Scan(&reason); err != nil {
		t.Fatal(err)
	}
	return reason
}

func TestPassEmailsEachPersonOnce(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", admin)
	f.person(t, "mel", member)
	f.person(t, "vic", viewer)
	f.gapNote(t, f.project, start.Add(-time.Minute))

	var m fakeMailer
	res, err := f.pass(t, &m, 0)
	if want := (Result{Notes: 1, Queued: 2, Sent: 2}); err != nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v", res, err, want)
	}
	if got := m.recipients(); got != "ann mel" {
		t.Fatalf("emailed %q", got)
	}
	if m.mails[0].key == m.mails[1].key || m.mails[0].alert.UnsubscribeURL == m.mails[1].alert.UnsubscribeURL {
		t.Fatalf("two people share a key or a link: %+v", m.mails)
	}
	f.wantEmails(t, "ann sent 1", "mel sent 1")

	// Extending the note is no news, and neither is another day of passes.
	f.extendGapNote(t, f.project, start.Add(time.Hour))
	for _, after := range []time.Duration{5 * time.Minute, 23 * time.Hour, 48 * time.Hour} {
		if _, err := f.pass(t, &m, after); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.mails) != 2 {
		t.Fatalf("later passes emailed again: %q", m.recipients())
	}
}

func TestPassSkips(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	notes := coreannotations.NewService(f.pg)

	dismissed := f.gapNote(t, f.project, start.Add(-time.Hour))
	if err := notes.Delete(t.Context(), f.project, dismissed, ""); err != nil {
		t.Fatal(err)
	}
	f.gapNote(t, f.newProject(t, "Old"), start.Add(-25*time.Hour))
	// Written a day after its gap ended, as a note about past data is.
	late := f.gapNote(t, f.newProject(t, "Late"), start.Add(-time.Hour))
	f.exec(t, "update annotations set start_time = start_time - interval '1 day', end_time = end_time - interval '1 day' where id = $1", late)
	deleted := f.newProject(t, "Deleted")
	f.gapNote(t, deleted, start.Add(-time.Hour))
	f.exec(t, "update projects set deletion_time = now() where id = $1", deleted)
	burst := f.newProject(t, "Burst")
	span := coreannotations.Span{Start: start.Add(-time.Hour), End: start}
	if _, _, err := notes.CreateBurstNote(t.Context(), burst, "k1", "Automated burst", span, span.Start, coreannotations.Live{},
		annotationsv1.BurstDetails_builder{NewVisitorCount: proto.Int64(60)}.Build()); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "update annotations set create_time = $2 where project_id = $1", burst, start.Add(-time.Hour))

	var m fakeMailer
	if res, err := f.pass(t, &m, 0); err != nil || res != (Result{}) {
		t.Fatalf("Pass = %+v, %v, want nothing", res, err)
	}

	// A note worth an email, and nobody who should get it.
	f.exec(t, "update customers set email_verified_at = null")
	for _, email := range []string{coreauth.DemoViewerEmail, coreauth.DemoUserEmail} {
		id := f.person(t, email, admin)
		f.exec(t, "update customers set email = $2 where id = $1", id, email)
	}
	f.gapNote(t, f.newProject(t, "Quiet"), start.Add(-time.Minute))
	if res, err := f.pass(t, &m, 0); err != nil || res != (Result{Notes: 1}) {
		t.Fatalf("Pass = %+v, %v, want one note and no email", res, err)
	}
	f.wantEmails(t)
}

func TestPassRetriesThenGivesUp(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: always(errors.New("provider is down"))}

	tries := []time.Duration{0, 5, 35, 155, 515} // minutes
	for i, at := range tries {
		at *= time.Minute
		if i > 0 {
			// The pass before this one's turn finds nothing due.
			if res, err := f.pass(t, &m, at-time.Minute); err != nil || res != (Result{Notes: 1}) {
				t.Fatalf("a minute before try %d: %+v, %v", i+1, res, err)
			}
		}
		res, err := f.pass(t, &m, at)
		if err == nil {
			t.Fatalf("try %d: the pass succeeded", i+1)
		}
		last := i == len(tries)-1
		if last && res.Failed != 1 || !last && res.Retried != 1 {
			t.Fatalf("try %d: %+v", i+1, res)
		}
		if len(m.mails) != i+1 {
			t.Fatalf("try %d: %d sends", i+1, len(m.mails))
		}
		if diff := cmp.Diff(m.mails[0], m.mails[i], cmp.AllowUnexported(mail{})); diff != "" {
			t.Fatalf("try %d differs from the first (-first +this):\n%s", i+1, diff)
		}
		state := "pending"
		if last {
			state = "failed"
		}
		f.wantEmails(t, fmt.Sprintf("ann %s %d", state, i+1))
		if got := f.reason(t); got != "provider is down" {
			t.Fatalf("try %d: reason %q", i+1, got)
		}
		if i == 0 {
			f.extendGapNote(t, f.project, start.Add(30*time.Minute))
		}
	}
	if _, err := f.pass(t, &m, 10*time.Hour); err != nil || len(m.mails) != len(tries) {
		t.Fatalf("after giving up: %v, %d sends", err, len(m.mails))
	}
}

func TestPassRetrySucceeds(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: always(errors.New("rate limited"))}
	if _, err := f.pass(t, &m, 0); err == nil {
		t.Fatal("the first pass succeeded")
	}
	m.fail = nil
	// The CronJob can start a few seconds early.
	if res, err := f.pass(t, &m, 5*time.Minute-10*time.Second); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v", res, err)
	}
	f.wantEmails(t, "ann sent 2")
	if got := f.reason(t); got != "" {
		t.Fatalf("a sent email keeps the reason %q", got)
	}
}

func TestPassPermanentErrorIsFinal(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: always(coreemail.NewPermanentError(errors.New("ann@example.com is blocked")))}
	res, err := f.pass(t, &m, 0)
	if want := (Result{Notes: 1, Queued: 1, Failed: 1}); err != nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v", res, err, want)
	}
	if _, err := f.pass(t, &m, 5*time.Minute); err != nil || len(m.mails) != 1 {
		t.Fatalf("second pass: %v, %d sends", err, len(m.mails))
	}
	f.wantEmails(t, "ann failed 1")
	// The table holds ids, not addresses.
	if got := f.reason(t); got != "the recipient is blocked" {
		t.Fatalf("reason %q", got)
	}
}

// Postgres refuses a NUL, and text that isn't UTF-8. An email whose result isn't
// stored stays pending, so it would go to the provider again.
func TestPassStoresAnyReason(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: always(coreemail.NewPermanentError(errors.New("blocked\x00\xff")))}
	if _, err := f.pass(t, &m, 0); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	f.wantEmails(t, "ann failed 1")
	if got := f.reason(t); got != "blocked" {
		t.Errorf("stored reason = %q, want %q", got, "blocked")
	}
}

func TestPassStopsWhenNoLongerWanted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, f *fixture, ann, note string, first mail)
		after  time.Duration
	}{
		{"unsubscribed", func(t *testing.T, f *fixture, _, _ string, first mail) {
			link, err := url.Parse(first.alert.UnsubscribeURL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.Unsubscribe(t.Context(), link.Query().Get("token"), false); err != nil {
				t.Fatal(err)
			}
		}, 5 * time.Minute},
		{"left the org", func(t *testing.T, f *fixture, ann, _ string, _ mail) { f.leave(t, ann) }, 5 * time.Minute},
		{"note dismissed", func(t *testing.T, f *fixture, _, note string, _ mail) {
			if err := coreannotations.NewService(f.pg).Delete(t.Context(), f.project, note, ""); err != nil {
				t.Fatal(err)
			}
		}, 5 * time.Minute},
		{"project deleted", func(t *testing.T, f *fixture, _, _ string, _ mail) {
			f.exec(t, "update projects set deletion_time = now() where id = $1", f.project)
		}, 5 * time.Minute},
		{"a day old", func(*testing.T, *fixture, string, string, mail) {}, 25 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ann := f.person(t, "ann", member)
			note := f.gapNote(t, f.project, start.Add(-time.Minute))
			m := fakeMailer{fail: always(errors.New("provider is down"))}
			if _, err := f.pass(t, &m, 0); err == nil {
				t.Fatal("the first pass succeeded")
			}
			tc.change(t, f, ann, note, m.mails[0])
			m.fail = nil
			res, err := f.pass(t, &m, tc.after)
			if err != nil || res.Canceled != 1 || res.Sent != 0 {
				t.Fatalf("Pass = %+v, %v, want one canceled", res, err)
			}
			if len(m.mails) != 1 {
				t.Fatalf("%d sends, want the first alone", len(m.mails))
			}
			f.wantEmails(t, "ann canceled 1")
			if got := f.reason(t); got == "" || got == "provider is down" {
				t.Fatalf("reason %q doesn't say why it was canceled", got)
			}
		})
	}
}

// A crash between the provider taking an email and pug storing that must not
// send it on every pass.
func TestPassCountsTryBeforeSending(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	var m fakeMailer
	for i, at := range []time.Duration{0, 5, 35, 155, 515} {
		f.crash(t, &m, at*time.Minute)
		f.wantEmails(t, fmt.Sprintf("ann pending %d", i+1))
	}
	res, err := f.pass(t, &m, 520*time.Minute)
	if err == nil || res.Failed != 1 {
		t.Fatalf("Pass = %+v, %v, want one given up on and an error", res, err)
	}
	if len(m.mails) != 5 {
		t.Fatalf("%d sends, want 5", len(m.mails))
	}
	f.wantEmails(t, "ann failed 5")
}

// The emails queued before a failure go out in the same pass, so they count.
func TestPassCountsWhatItQueued(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	bob := f.person(t, "bob", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	f.exec(t, fmt.Sprintf("alter table alert_emails add check (customer_id <> '%s')", bob))

	var m fakeMailer
	res, err := f.pass(t, &m, 0)
	if want := (Result{Notes: 1, Queued: 1, Sent: 1}); err == nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v and an error", res, err, want)
	}
	f.wantEmails(t, "ann sent 1")
}

func TestPassFailureDoesNotStopOthers(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"ann", "bob", "cat"} {
		f.person(t, name, member)
	}
	f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: func(to string) error {
		if to == "bob@example.com" {
			return errors.New("timed out")
		}
		return nil
	}}
	res, err := f.pass(t, &m, 0)
	if want := (Result{Notes: 1, Queued: 3, Sent: 2, Retried: 1}); err == nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v and an error", res, err, want)
	}
	if got := m.recipients(); got != "ann bob cat" {
		t.Fatalf("tried %q", got)
	}
	f.wantEmails(t, "ann sent 1", "bob pending 1", "cat sent 1")
}

// An email the provider took must be stored as sent even when the pass runs out
// of time during it, and the ones after it must keep their tries.
func TestPassCutShort(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"ann", "bob", "cat"} {
		f.person(t, name, member)
	}
	f.gapNote(t, f.project, start.Add(-time.Minute))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := fakeMailer{fail: func(string) error { cancel(); return nil }}
	res, err := f.svc.Pass(ctx, &m, enabled, start)
	if want := (Result{Notes: 1, Queued: 3, Sent: 1}); !errors.Is(err, context.Canceled) || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v and %v", res, err, want, context.Canceled)
	}
	if n := strings.Count(err.Error(), context.Canceled.Error()); n != 1 {
		t.Fatalf("the pass says %d times that it ran out of time: %v", n, err)
	}
	f.wantEmails(t, "ann sent 1", "bob pending 0", "cat pending 0")
}

func TestPassDisabledOnlyLogs(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", admin)
	f.person(t, "mel", member)
	f.choose(t, f.person(t, "vic", viewer), WeekSummary, true)
	gap := f.gapNote(t, f.project, start.Add(-time.Minute))
	surge := f.surge(t, hackerNews, 27, start.Add(-time.Hour), start)
	smaller := f.surge(t, reddit, 20, start.Add(-time.Hour), start)
	week := f.week(t, f.project, start.Add(-time.Minute), false)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	res, err := f.svc.Pass(t.Context(), nil, PassConfig{DashboardBaseURL: enabled.DashboardBaseURL}, start)
	if err != nil || res != (Result{Notes: 3, Weeks: 1, Held: 1}) {
		t.Fatalf("Pass = %+v, %v", res, err)
	}
	f.wantEmails(t)
	if got := logs.String(); strings.Contains(got, smaller) {
		t.Errorf("the log says that people would be emailed about a surge that is held back:\n%s", got)
	}
	for subject, people := range map[string]int{"annotation_id=" + gap: 2, "annotation_id=" + surge: 2, "week_summary_id=" + week: 1} {
		if got := logs.String(); !strings.Contains(got, fmt.Sprintf("%s project_id=%s people=%d\n", subject, f.project, people)) {
			t.Errorf("the log doesn't say that %d would be emailed about %s:\n%s", people, subject, got)
		}
	}
}

func TestPassAlert(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", f.project)
	note := f.gapNote(t, f.project, start.Add(-time.Minute))
	var m fakeMailer
	if _, err := f.pass(t, &m, 0); err != nil {
		t.Fatal(err)
	}
	var token string
	if err := f.pg.QueryRow(t.Context(), "select unsubscribe_token from alert_emails").Scan(&token); err != nil {
		t.Fatal(err)
	}
	if len(token) < 26 {
		t.Fatalf("token %q can be guessed", token)
	}
	want := coreemail.TrafficGapAlert{
		ProjectName:             "Acme Web",
		UsualDailyVisitorCount:  60,
		FirstWindowVisitorCount: 3,
		DailyVisitorCounts:      []int64{58, 61, 60, 3, 0},
		FirstDay:                start.Add(-time.Minute).AddDate(0, 0, -5),
		LastVisitorTime:         lastVisitor,
		ReleaseName:             "example.com",
		ReleaseTime:             lastVisitor.Add(-10 * time.Minute),
		ChartURL: fmt.Sprintf("https://app.example.com/p/%s/overview?tf=%d&tt=%d&gr=3&note=%s",
			f.project, start.AddDate(0, 0, -30).UnixMilli(), start.UnixMilli(), note),
		UnsubscribeURL: "https://api.example.com/alerts/unsubscribe?token=" + token,
	}
	got := m.mails[0]
	if diff := cmp.Diff(want, got.alert); diff != "" || got.to != "ann@example.com" {
		t.Fatalf("sent to %s (-want +got):\n%s", got.to, diff)
	}
	for name, at := range map[string]time.Time{
		"the first day": got.alert.FirstDay, "the last visitor": got.alert.LastVisitorTime, "the version": got.alert.ReleaseTime,
	} {
		if zone := at.Location().String(); zone != "Asia/Kolkata" {
			t.Errorf("%s is in %s, not the project's zone", name, zone)
		}
	}
}

// A note from before pug kept the days still gets its email.
func TestPassAlertWithoutDays(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	note := f.gapNote(t, f.project, start.Add(-time.Minute))
	f.exec(t, "update annotations set details = details - 'dailyVisitorCounts' - 'lastVisitorTime' - 'lastRelease' where id = $1", note)
	var m fakeMailer
	if res, err := f.pass(t, &m, 0); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
	if a := m.mails[0].alert; len(a.DailyVisitorCounts) != 0 || !a.LastVisitorTime.IsZero() {
		t.Errorf("days %v and last visitor %s, want neither", a.DailyVisitorCounts, a.LastVisitorTime)
	} else if a.ReleaseName != "" || !a.ReleaseTime.IsZero() {
		t.Errorf("version %q at %s, want none", a.ReleaseName, a.ReleaseTime)
	}
}

func TestPassAlertNamesAnAppsVersion(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	note := f.gapNote(t, f.project, start.Add(-time.Minute))
	f.exec(t, `update annotations set details = jsonb_set(details, '{lastRelease}',
		'{"platform": "ios", "version": "2.4.0", "releaseTime": "2026-12-19T09:30:00Z"}') where id = $1`, note)
	var m fakeMailer
	if res, err := f.pass(t, &m, 0); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
	if got := m.mails[0].alert.ReleaseName; got != "2.4.0 on iOS" {
		t.Errorf("version = %q, want 2.4.0 on iOS", got)
	}
}

func TestPassAlertInUnknownZone(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.exec(t, "update projects set reporting_timezone = 'Mars/Olympus' where id = $1", f.project)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	var m fakeMailer
	if res, err := f.pass(t, &m, 0); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
	if got := m.mails[0].alert.LastVisitorTime; !got.Equal(lastVisitor) || got.Location() != time.UTC {
		t.Errorf("last visitor = %s, want %s", got, lastVisitor)
	}
}
