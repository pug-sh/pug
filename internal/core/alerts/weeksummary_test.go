package alerts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

// monday is April 27 in Kolkata, where the week before start's begins.
var monday = time.Date(2026, 4, 26, 18, 30, 0, 0, time.UTC)

// week stores how the week that began on monday went for project, as a weekly pass at created does. note is the one that
// it copied, if any.
func (f *fixture) week(t *testing.T, project string, created time.Time, quiet bool, note ...string) string {
	t.Helper()
	b := findingsv1.WeekSummary_builder{
		TimeZone:  proto.String("Asia/Kolkata"),
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(monday), To: timestamppb.New(monday.AddDate(0, 0, 7))}.Build(),
		Quiet:     &quiet,
		Visitors: findingsv1.WeekVisitors_builder{
			VisitorCount: proto.Int64(540), UsualVisitorCount: proto.Float64(860), Usual: proto.Bool(false),
			DailyVisitorCounts: []int64{92, 88, 84, 80, 75, 62, 71}, UsualDailyVisitorCount: proto.Float64(130),
		}.Build(),
	}
	for _, id := range note {
		b.Worked = append(b.Worked, sharedannotationsv1.Annotation_builder{
			Id: &id, StartTime: timestamppb.New(monday.Add(34 * time.Hour)), EndTime: timestamppb.New(monday.Add(48 * time.Hour)),
			TrafficSource: sharedannotationsv1.TrafficSource_builder{
				ReferrerDomain: proto.String(hackerNews), VisitorCount: proto.Int64(27),
			}.Build(),
		}.Build())
	}
	details, err := protojson.Marshal(b.Build())
	if err != nil {
		t.Fatal(err)
	}
	id := xid.New().String()
	f.exec(t, "insert into week_summaries (id, project_id, week, quiet, details, create_time) values ($1, $2, '2026-04-27', $3, $4, $5)",
		id, project, quiet, details, created)
	return id
}

// queueWeeks runs the pass before the one at start. It queues the emails about the weeks, and the next one sends them.
func (f *fixture) queueWeeks(t *testing.T) {
	t.Helper()
	if res, err := f.pass(t, &fakeMailer{}, -5*time.Minute); err != nil || res.Queued == 0 || res.Sent != 0 {
		t.Fatalf("the pass before = %+v, %v, want emails queued and none sent", res, err)
	}
}

func TestPassEmailsAWeek(t *testing.T) {
	f := newFixture(t)
	ann, mel, vic := f.person(t, "ann", admin), f.person(t, "mel", member), f.person(t, "vic", viewer)
	f.choose(t, mel, WeekSummary, true)
	f.choose(t, vic, WeekSummary, true)
	f.week(t, f.project, start.Add(-10*time.Minute), false)
	quiet, old := f.newProject(t, "Quiet"), f.newProject(t, "Old")
	for _, project := range []string{quiet, old} {
		if err := f.svc.SetSubscribed(t.Context(), mel, project, WeekSummary, true); err != nil {
			t.Fatal(err)
		}
	}
	f.week(t, quiet, start.Add(-10*time.Minute), true)
	f.week(t, old, start.Add(-25*time.Hour), false)
	f.queueWeeks(t)

	var m fakeMailer
	res, err := f.pass(t, &m, 0)
	if want := (Result{Weeks: 1, Sent: 2}); err != nil || res != want || m.recipients() != "mel vic" {
		t.Fatalf("Pass = %+v, %v, to %q, want %+v to the two who turned it on", res, err, m.recipients(), want)
	}
	if m.mails[0].key == m.mails[1].key || m.mails[0].week.UnsubscribeURL == m.mails[1].week.UnsubscribeURL {
		t.Fatalf("two people share a key or a link: %+v", m.mails)
	}

	// Ann turns it on hours later, and the others don't get theirs again.
	f.choose(t, ann, WeekSummary, true)
	for _, want := range []Result{{Weeks: 1, Queued: 1}, {Weeks: 1, Sent: 1}} {
		if res, err := f.pass(t, &m, 4*time.Hour); err != nil || res != want {
			t.Fatalf("a later pass = %+v, %v, want %+v", res, err, want)
		}
	}
	if m.recipients() != "mel vic ann" {
		t.Fatalf("sent to %q, want ann's alone after the first two", m.recipients())
	}
	if res, err := f.pass(t, &m, 25*time.Hour); err != nil || res != (Result{}) {
		t.Fatalf("a day later: %+v, %v, want nothing", res, err)
	}
}

// Someone may dismiss a note that the week is about, or change the project's zone, while an email waits for its next try.
func TestPassWeekTriesSayTheSame(t *testing.T) {
	f := newFixture(t)
	f.choose(t, f.person(t, "vic", viewer), WeekSummary, true)
	note := f.surge(t, hackerNews, 27, start.AddDate(0, 0, -6), start.AddDate(0, 0, -5))
	f.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", f.project)
	f.week(t, f.project, start.Add(-10*time.Minute), false, note)
	f.queueWeeks(t)
	m := fakeMailer{fail: always(errors.New("provider is down"))}
	if res, err := f.pass(t, &m, 0); err == nil || res.Retried != 1 {
		t.Fatalf("the first pass = %+v, %v, want one to try again", res, err)
	}
	if err := coreannotations.NewService(f.pg).Delete(t.Context(), f.project, note, ""); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "update projects set reporting_timezone = 'America/New_York' where id = $1", f.project)
	m.fail = nil
	if res, err := f.pass(t, &m, 4*time.Hour); err != nil || res.Sent != 1 { // too late for a surge, but not for a week
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
	if diff := cmp.Diff(m.mails[0], m.mails[1], cmp.AllowUnexported(mail{})); diff != "" {
		t.Fatalf("the second try differs from the first (-first +second):\n%s", diff)
	}

	var token string
	if err := f.pg.QueryRow(t.Context(), "select unsubscribe_token from alert_emails").Scan(&token); err != nil {
		t.Fatal(err)
	}
	got := m.mails[1]
	if want := "Monday, Apr 27 to Sunday, May 3."; got.to != "vic@example.com" || !strings.HasPrefix(got.week.Lead, want) {
		t.Errorf("sent to %s: %q, want it to begin with %q", got.to, got.week.Lead, want)
	}
	if want := fmt.Sprintf("https://app.example.com/p/%s/overview?tf=%d&tt=%d&gr=3", f.project,
		monday.UnixMilli(), monday.AddDate(0, 0, 7).UnixMilli()-1); got.week.ChartURL != want {
		t.Errorf("chart = %s, want %s", got.week.ChartURL, want)
	}
	if want := "https://api.example.com/alerts/unsubscribe/week-summary?token=" + token; got.week.UnsubscribeURL != want {
		t.Errorf("unsubscribe link = %s, want %s", got.week.UnsubscribeURL, want)
	}
}

func TestPassWeekUnwanted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, f *fixture, vic string)
		after  time.Duration
	}{
		{"turned off", func(t *testing.T, f *fixture, vic string) { f.choose(t, vic, WeekSummary, false) }, 5 * time.Minute},
		{"left the org", func(t *testing.T, f *fixture, vic string) { f.leave(t, vic) }, 5 * time.Minute},
		{"an address no longer verified", func(t *testing.T, f *fixture, vic string) {
			f.exec(t, "update customers set email_verified_at = null where id = $1", vic)
		}, 5 * time.Minute},
		{"a day old", func(*testing.T, *fixture, string) {}, 25 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			vic := f.person(t, "vic", viewer)
			f.choose(t, vic, WeekSummary, true)
			f.week(t, f.project, start.Add(-10*time.Minute), false)
			f.queueWeeks(t)
			m := fakeMailer{fail: always(errors.New("provider is down"))}
			if _, err := f.pass(t, &m, 0); err == nil {
				t.Fatal("the first pass succeeded")
			}
			tc.change(t, f, vic)
			m.fail = nil
			if res, err := f.pass(t, &m, tc.after); err != nil || res.Canceled != 1 || len(m.mails) != 1 {
				t.Fatalf("Pass = %+v, %v, %d sends, want it canceled", res, err, len(m.mails))
			}
			f.wantEmails(t, "vic canceled 1")
		})
	}
}

// A Monday has many weekly emails, and they can wait. One is also none of the two emails a day about surges.
func TestPassSendsWeeksLast(t *testing.T) {
	f := newFixture(t)
	f.choose(t, f.person(t, "ann", member), WeekSummary, true)
	f.week(t, f.project, start.Add(-10*time.Minute), false)
	f.queueWeeks(t)
	f.surge(t, hackerNews, 27, start.Add(-time.Hour), start)
	m := fakeMailer{fail: always(errors.New("provider is down"))}
	if res, err := f.pass(t, &m, 0); err == nil || res.Retried != 2 {
		t.Fatalf("the first pass = %+v, %v, want two to try again", res, err)
	}
	f.surge(t, reddit, 80, start, start.Add(4*time.Minute))
	f.gapNote(t, f.project, start.Add(4*time.Minute))
	m = fakeMailer{}
	if res, err := f.pass(t, &m, 5*time.Minute); err != nil || res.Sent != 4 {
		t.Fatalf("Pass = %+v, %v, want four sent", res, err)
	}
	var about []string
	for _, sent := range m.mails {
		switch {
		case sent.week.Headline != "":
			about = append(about, "the week")
		case sent.surge.Domain != "":
			about = append(about, sent.surge.Domain)
		default:
			about = append(about, "the fall")
		}
	}
	if got, want := strings.Join(about, ", "), "the fall, "+hackerNews+", "+reddit+", the week"; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
}

// A Monday has many weeks, and an alert can't wait until their emails are queued.
func TestPassQueuesWeeksLast(t *testing.T) {
	f := newFixture(t)
	f.choose(t, f.person(t, "ann", member), WeekSummary, true)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	stuck := f.week(t, f.project, start.Add(-10*time.Minute), false)
	left := f.week(t, f.newProject(t, "Later"), start.Add(-5*time.Minute), false)
	holder, err := f.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	// No email about the week can be stored until this lets go of it.
	if _, err := holder.Exec(t.Context(), "select from week_summaries where id = $1 for update", stuck); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	m := fakeMailer{fail: func(string) error { time.AfterFunc(50*time.Millisecond, cancel); return nil }}
	res, err := f.svc.Pass(ctx, &m, enabled, start)
	if want := (Result{Notes: 1, Weeks: 2, Queued: 1, Sent: 1}); !errors.Is(err, context.Canceled) || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v and %v", res, err, want, context.Canceled)
	}
	if says := err.Error(); !strings.Contains(says, stuck) || !strings.Contains(says, "cut short") || strings.Contains(says, left) {
		t.Errorf("Pass: %v, want the week it was at, and one error for all that is left", err)
	}
	f.wantEmails(t, "ann sent 1")
}
