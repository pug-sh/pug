package alerts

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

func TestEmailSources(t *testing.T) {
	const minute = time.Minute
	ago := func(d time.Duration) time.Time { return start.Add(-d) }
	// surge is a note written 5 minutes ago, about a source that still sends
	// visitors, many for its project.
	surge := func(id string, visitors int64, changes ...func(*sourceNote)) sourceNote {
		n := sourceNote{
			id: id, projectID: "acme", visitors: visitors, big: true,
			end: start, created: ago(5 * minute),
		}
		for _, change := range changes {
			change(&n)
		}
		return n
	}
	ended := func(d time.Duration) func(*sourceNote) { return func(n *sourceNote) { n.end = ago(d) } }
	created := func(d time.Duration) func(*sourceNote) { return func(n *sourceNote) { n.created = ago(d) } }
	small := func(n *sourceNote) { n.big = false }
	automated := func(n *sourceNote) { n.automated = true }
	heard := func(id string, visitors int64, d time.Duration) heardSource {
		return heardSource{id: id, projectID: "acme", visitors: visitors, queued: ago(d)}
	}
	elsewhere := heard("b", 80, 60*minute)
	elsewhere.projectID = "another"

	for _, tc := range []struct {
		name  string
		notes []sourceNote
		heard []heardSource
		want  string // the ids to email about, in order
		held  int
	}{
		{"a surge", []sourceNote{surge("a", 27)}, nil, "a", 0},
		{"over an hour ago", []sourceNote{surge("a", 27, ended(60*minute))}, nil, "a", 0},
		{"over for longer", []sourceNote{surge("a", 27, ended(61*minute))}, nil, "", 0},
		{"small for its project", []sourceNote{surge("a", 27, small)}, nil, "", 0},
		{"mostly automated", []sourceNote{surge("a", 50, automated), surge("b", 30)}, nil, "b", 0},
		{"two in one pass", []sourceNote{surge("a", 30), surge("b", 50)}, nil, "b", 1},
		{"as big as one today", []sourceNote{surge("a", 30)}, []heardSource{heard("b", 30, 120*minute)}, "", 1},
		{"bigger than one today", []sourceNote{surge("a", 31)}, []heardSource{heard("b", 30, 120*minute)}, "a", 0},
		{"a third today", []sourceNote{surge("a", 500)}, []heardSource{heard("b", 30, 120*minute), heard("c", 50, 60*minute)}, "", 1},
		{"held since yesterday", []sourceNote{surge("a", 30, created(1410*minute))}, []heardSource{heard("b", 80, 1470*minute)}, "", 1},
		{"a day after another", []sourceNote{surge("a", 30)}, []heardSource{heard("b", 80, 1500*minute)}, "a", 0},
		{"another project's today", []sourceNote{surge("a", 30)}, []heardSource{elsewhere}, "a", 0},
		{"some have heard already", []sourceNote{surge("a", 30)}, []heardSource{heard("a", 30, 60*minute)}, "a", 0},
		{"some have heard, and of a bigger one", []sourceNote{surge("a", 30)}, []heardSource{heard("a", 30, 60*minute), heard("b", 80, 60*minute)}, "a", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ids []string
			held := emailSources(tc.notes, tc.heard, start, func(n sourceNote) bool {
				ids = append(ids, n.id)
				return true
			})
			if got := strings.Join(ids, " "); got != tc.want || held != tc.held {
				t.Errorf("emailed about %q, %d held back, want %q, %d", got, held, tc.want, tc.held)
			}
		})
	}
}

const (
	hackerNews = "news.ycombinator.com"
	reddit     = "reddit.com"
	lobsters   = "lobste.rs"
)

// The half hours of every surge's chart.
var fromSource, fromElsewhere = []int64{0, 0, 0, 0, 0, 0, 0, 1, 5, 6, 8, 9}, []int64{1, 2, 1, 2, 3, 0, 2, 2, 1, 2, 3, 2}

// surge has domain send the project visitors since began, as a notes pass at now
// writes it: in a new note, or in the one that domain has. The project has 50
// visitors on a usual day, and two goals, of which pug can't tell for one whether
// such visitors reach it.
func (f *fixture) surge(t *testing.T, domain string, visitors int64, began, now time.Time) string {
	t.Helper()
	notes := coreannotations.NewService(f.pg)
	key, endedAfter := "referrer:"+domain, now.Add(-24*time.Hour)
	live, err := notes.LivePugNote(t.Context(), f.project, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, key, endedAfter)
	if err != nil {
		t.Fatal(err)
	}
	id, extended, err := notes.WritePugNote(t.Context(), coreannotations.PugNoteWrite{
		ProjectID:  f.project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		GroupKey:   key,
		EndedAfter: endedAfter,
		Live:       live,
		Span:       coreannotations.Span{Start: began, End: now},
		Text:       "Visitors from " + domain,
		Details: annotationsv1.TrafficSourceDetails_builder{
			ReferrerDomain:     proto.String(domain),
			VisitorCount:       proto.Int64(visitors),
			DayCount:           proto.Int32(1),
			UsualDailyVisitors: proto.Float64(0.5),
			LandingPage: annotationsv1.TrafficSourcePage_builder{
				Path: proto.String("/launch"), PeakDayVisitorCount: proto.Int64(visitors - 4),
			}.Build(),
			Outcome: annotationsv1.TrafficSourceOutcome_builder{
				UsualVisitorCount: proto.Int64(28 * 50),
				Goals: []*annotationsv1.GoalOutcome{
					annotationsv1.GoalOutcome_builder{DisplayName: proto.String("Sign up"), VisitorCount: proto.Int64(3)}.Build(),
					annotationsv1.GoalOutcome_builder{DisplayName: proto.String("Buy")}.Build(),
				},
			}.Build(),
			Chart: annotationsv1.TrafficSourceChart_builder{
				StartTime:          timestamppb.New(now.Add(-6 * time.Hour)),
				ColumnDuration:     durationpb.New(30 * time.Minute),
				VisitorCounts:      fromSource,
				OtherVisitorCounts: fromElsewhere,
			}.Build(),
		}.Build(),
		Emoji:    string(rune(0x1F4C8)),
		Category: commonannotationsv1.Category_CATEGORY_TRAFFIC,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !extended {
		f.exec(t, "update annotations set create_time = $2 where id = $1", id, now)
	}
	return id
}

func TestPassEmailsASurge(t *testing.T) {
	f := newFixture(t)
	f.person(t, "mel", member)
	f.person(t, "vic", viewer)
	f.exec(t, "update projects set reporting_timezone = 'Asia/Kolkata' where id = $1", f.project)
	began, counted := start.Add(-150*time.Minute), start.Add(-time.Minute)
	note := f.surge(t, hackerNews, 27, began, counted)

	var m fakeMailer
	res, err := f.pass(t, &m, 0)
	if want := (Result{Notes: 1, Queued: 1, Sent: 1}); err != nil || res != want {
		t.Fatalf("Pass = %+v, %v, want %+v", res, err, want)
	}
	var token string
	if err := f.pg.QueryRow(t.Context(), "select unsubscribe_token from alert_emails").Scan(&token); err != nil {
		t.Fatal(err)
	}
	want := coreemail.TrafficSourceAlert{
		ProjectName:         "Acme Web",
		Domain:              hackerNews,
		VisitorCount:        27,
		Since:               began,
		AsOf:                counted,
		UsualDailyVisitors:  0.5,
		DayCount:            1,
		LandingPath:         "/launch",
		LandingVisitorCount: 23,
		Goals:               []coreemail.GoalCount{{Name: "Sign up", VisitorCount: 3}, {Name: "Buy"}},
		Chart:               coreemail.SourceChart{ColumnLength: 30 * time.Minute, Visitors: fromSource, Others: fromElsewhere},
		ChartURL: fmt.Sprintf("https://app.example.com/p/%s/overview?tf=%d&tt=%d&gr=2&note=%s",
			f.project, began.AddDate(0, 0, -1).UnixMilli(), counted.AddDate(0, 0, 1).UnixMilli(), note),
		UnsubscribeURL: "https://api.example.com/alerts/unsubscribe/traffic-source?token=" + token,
	}
	got := m.mails[0]
	if diff := cmp.Diff(want, got.surge); diff != "" || got.to != "mel@example.com" {
		t.Fatalf("sent to %s (-want +got):\n%s", got.to, diff)
	}
	for name, at := range map[string]time.Time{"the start": got.surge.Since, "the count": got.surge.AsOf} {
		if zone := at.Location().String(); zone != "Asia/Kolkata" {
			t.Errorf("the time of %s is in %s, not the project's zone", name, zone)
		}
	}

	// However many more come, it is no news again.
	for _, after := range []time.Duration{5 * time.Minute, 4 * time.Hour, 23 * time.Hour} {
		f.surge(t, hackerNews, 400, began, start.Add(after))
		if _, err := f.pass(t, &m, after); err != nil || len(m.mails) != 1 {
			t.Fatalf("after %s: %v, %d sends, want the first alone", after, err, len(m.mails))
		}
	}
}

// A note from before pug kept the chart doesn't say when pug counted its visitors,
// so its email goes by its own time.
func TestSourceAlertWithoutAChart(t *testing.T) {
	details, err := protojson.Marshal(annotationsv1.TrafficSourceDetails_builder{
		ReferrerDomain: proto.String(hackerNews),
		VisitorCount:   proto.Int64(27),
		DayCount:       proto.Int32(2),
		Outcome:        annotationsv1.TrafficSourceOutcome_builder{NextStepVisitorCount: proto.Int64(4)}.Build(),
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	began := start.Add(-20 * time.Hour)
	got, err := sourceAlert(t.Context(), dbread.GetPendingAlertEmailRow{
		ProjectName: "Acme Web", Details: details,
		StartTime: postgres.NewTimestamptz(began), CreateTime: postgres.NewTimestamptz(start),
	}, PassConfig{})
	if err != nil {
		t.Fatal(err)
	}
	want := coreemail.TrafficSourceAlert{
		ProjectName: "Acme Web", Domain: hackerNews, VisitorCount: 27, Since: began, AsOf: start, DayCount: 2, NextStepVisitorCount: 4,
		ChartURL: got.ChartURL, UnsubscribeURL: got.UnsubscribeURL,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// The notes pass changes a surge's note every 5 minutes, and Resend refuses a
// repeated key with other content for good.
func TestPassSurgeTriesSayTheSame(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	began := start.Add(-time.Hour)
	f.surge(t, hackerNews, 27, began, start.Add(-time.Minute))
	m := fakeMailer{fail: always(errors.New("provider is down"))}
	for i, minutes := range []time.Duration{0, 5, 35, 155} {
		at := minutes * time.Minute
		if i > 0 {
			f.surge(t, hackerNews, 60, began, start.Add(at))
		}
		if res, err := f.pass(t, &m, at); err == nil || res.Retried != 1 || len(m.mails) != i+1 {
			t.Fatalf("try %d: %+v, %v, %d sends", i+1, res, err, len(m.mails))
		}
		if diff := cmp.Diff(m.mails[0], m.mails[i], cmp.AllowUnexported(mail{})); diff != "" {
			t.Fatalf("try %d differs from the first (-first +this):\n%s", i+1, diff)
		}
	}
	// By the fifth, over 8 hours on, the surge may have ended.
	m.fail = nil
	if res, err := f.pass(t, &m, 515*time.Minute); err != nil || res.Canceled != 1 || len(m.mails) != 4 {
		t.Fatalf("Pass = %+v, %v, %d sends, want it canceled", res, err, len(m.mails))
	}
	f.wantEmails(t, "ann canceled 4")
	if got := f.reason(t); got != "no longer news" {
		t.Fatalf("reason %q", got)
	}
}

func TestPassSurgeLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grown int64 // what the first source has sent by the second one's note
		want  string
		held  int
	}{
		{"a bigger one is the second of two", 30, hackerNews + " " + reddit, 3},
		{"the first has outgrown it by then", 150, hackerNews + " " + lobsters, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.person(t, "ann", member)
			var m fakeMailer
			held := 0
			pass := func(after time.Duration) {
				t.Helper()
				res, err := f.pass(t, &m, after)
				if err != nil {
					t.Fatal(err)
				}
				held += res.Held
			}
			began := start.Add(-time.Hour)
			f.surge(t, hackerNews, 30, began, start)
			f.surge(t, "example.org", 20, began, start) // Held back twice, then over.
			pass(0)
			f.surge(t, hackerNews, tc.grown, began, start.Add(time.Hour))
			f.surge(t, reddit, 80, start, start.Add(time.Hour))
			pass(time.Hour)
			f.surge(t, reddit, 80, start, start.Add(2*time.Hour))
			f.surge(t, lobsters, 200, start.Add(time.Hour), start.Add(2*time.Hour))
			pass(2 * time.Hour)

			var domains []string
			for _, sent := range m.mails {
				domains = append(domains, sent.surge.Domain)
			}
			if got := strings.Join(domains, " "); got != tc.want || held != tc.held {
				t.Errorf("emailed about %q, %d held back, want %q, %d", got, held, tc.want, tc.held)
			}
		})
	}
}

// An email that nobody got doesn't hold back the next surge, though its own surge
// is bigger and still going on. One that people got does, though its note was
// dismissed, and still does a day later: the next one's email would come a day late.
func TestPassCountsWhatPeopleHeard(t *testing.T) {
	refused := always(coreemail.NewPermanentError(errors.New("blocked")))
	for _, tc := range []struct {
		name      string
		fail      func(string) error // for the first surge's email
		dismissed bool               // the first surge's note
		want      int                // emails about the next one, which is smaller
	}{
		{"refused for good", refused, false, 1},
		{"refused for good, and its note dismissed", refused, true, 1},
		{"sent, and its note dismissed", nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.person(t, "ann", member)
			m := fakeMailer{fail: tc.fail}
			first := f.surge(t, hackerNews, 80, start.Add(-time.Hour), start)
			if _, err := f.pass(t, &m, 0); err != nil || len(m.mails) != 1 {
				t.Fatalf("the first surge: %v, %d sends, want one", err, len(m.mails))
			}
			if tc.dismissed {
				if err := coreannotations.NewService(f.pg).Delete(t.Context(), f.project, first, ""); err != nil {
					t.Fatal(err)
				}
			}

			m = fakeMailer{}
			for _, after := range []time.Duration{30 * time.Minute, 24*time.Hour + 10*time.Minute} {
				f.surge(t, reddit, 30, start, start.Add(after))
				if _, err := f.pass(t, &m, after); err != nil || len(m.mails) != tc.want {
					t.Fatalf("after %s: %v, %d emails about the next surge, want %d", after, err, len(m.mails), tc.want)
				}
			}
		})
	}
}

// An email may have arrived when a try left no result. Whatever ends it later, its
// surge counts as one that people heard of, and holds back a smaller one that day.
func TestPassCountsWhatMayHaveArrived(t *testing.T) {
	down, blocked := errors.New("provider is down"), coreemail.NewPermanentError(errors.New("blocked"))
	const automated = "most of its visitors look automated"
	for _, tc := range []struct {
		name  string
		tries []error // how each of the first surge's failed, or nil for one that left no result
		want  []string
	}{
		{"no result", []error{nil}, []string{hackerNews + " sent 1 " + automated}},
		{"no result after a failure", []error{down, nil}, []string{hackerNews + " sent 2 " + automated}},
		{"a failure after no result", []error{nil, down}, []string{hackerNews + " sent 2 " + automated}},
		{"refused for good after no result", []error{nil, blocked}, []string{hackerNews + " sent 2 blocked"}},
		{"failures alone", []error{down, down}, []string{hackerNews + " canceled 2 " + automated, reddit + " sent 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.person(t, "ann", member)
			began := start.Add(-time.Hour)
			f.surge(t, hackerNews, 60, began, start)
			var m fakeMailer
			var after time.Duration
			for i, fail := range tc.tries {
				if fail == nil {
					f.crash(t, &m, after)
				} else {
					m.fail = always(fail)
					_, _ = f.pass(t, &m, after)
				}
				after += retryWaits[i]
			}

			// Its visitors look automated by now, and people have begun to come from elsewhere.
			f.burst(t, f.project, 60, began)
			f.surge(t, reddit, 30, start, start.Add(after))
			m.fail = nil
			for range 2 { // The first pass ends the one email, and the second can send the other.
				if _, err := f.pass(t, &m, after); err != nil {
					t.Fatal(err)
				}
				after += 5 * time.Minute
			}
			f.wantRows(t, `select concat_ws(' ', a.details->>'referrerDomain', e.state, e.attempt_count, e.error)
				from alert_emails e join annotations a on a.id = e.annotation_id order by e.create_time`, tc.want...)
		})
	}
}

func TestPassKindsAreApart(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.choose(t, f.person(t, "bob", member), TrafficSource, false)
	f.choose(t, f.person(t, "cat", member), TrafficGap, false)
	gap := f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: always(errors.New("provider is down"))}
	if _, err := f.pass(t, &m, 0); err == nil {
		t.Fatal("the first pass succeeded")
	}
	emails := func(want ...string) {
		t.Helper()
		f.wantRows(t, `select c.display_name || ' ' || a.origin || ' ' || e.state || ' ' || e.attempt_count
			from alert_emails e join customers c on c.id = e.customer_id join annotations a on a.id = e.annotation_id
			order by 1`, want...)
	}
	emails("ann ORIGIN_TRAFFIC_GAP pending 1", "bob ORIGIN_TRAFFIC_GAP pending 1")

	// The drop emails are due, but that kind is off now.
	f.surge(t, hackerNews, 27, start.Add(-time.Hour), start.Add(4*time.Minute))
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	m = fakeMailer{}
	onlySources := enabled
	onlySources.Sends = Kinds{TrafficSource: true}
	res, err := f.svc.Pass(t.Context(), &m, onlySources, start.Add(5*time.Minute))
	if want := (Result{Notes: 2, Queued: 2, Sent: 2}); err != nil || res != want || m.recipients() != "ann cat" {
		t.Fatalf("Pass = %+v, %v, to %q, want %+v to ann and cat", res, err, m.recipients(), want)
	}
	if got := logs.String(); !strings.Contains(got, `msg="alert would be emailed" annotation_id=`+gap) {
		t.Errorf("the log doesn't say that the drop would be emailed:\n%s", got)
	}
	emails("ann ORIGIN_TRAFFIC_GAP pending 1", "ann ORIGIN_TRAFFIC_SOURCE sent 1",
		"bob ORIGIN_TRAFFIC_GAP pending 1", "cat ORIGIN_TRAFFIC_SOURCE sent 1")

	if res, err := f.pass(t, &m, 10*time.Minute); err != nil || res.Sent != 2 || m.recipients() != "ann cat ann bob" {
		t.Fatalf("both on again: %+v, %v, to %q", res, err, m.recipients())
	}
}

// Emails about surges can take up a whole pass, so one about a gap goes first,
// though it was queued later.
func TestPassSendsGapsFirst(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.surge(t, hackerNews, 27, start.Add(-time.Hour), start)
	m := fakeMailer{fail: always(errors.New("provider is down"))}
	if res, err := f.pass(t, &m, 0); err == nil || res.Retried != 1 {
		t.Fatalf("the first pass: %+v, %v, want one to try again", res, err)
	}
	f.gapNote(t, f.project, start.Add(4*time.Minute))
	m = fakeMailer{}
	if res, err := f.pass(t, &m, 5*time.Minute); err != nil || res.Sent != 2 {
		t.Fatalf("Pass = %+v, %v, want two sent", res, err)
	}
	if first := m.mails[0]; first.surge.Domain != "" {
		t.Errorf("the email about %s went before the one about the gap", first.surge.Domain)
	}
}

// The notes pass may write a surge's note before it could count the project's
// usual visitors.
func TestPassWaitsForTheUsualDay(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	began := start.Add(-time.Hour)
	note := f.surge(t, hackerNews, 27, began, start)
	f.exec(t, "update annotations set details = details - 'outcome' where id = $1", note)
	var m fakeMailer
	if res, err := f.pass(t, &m, 0); err != nil || res != (Result{Notes: 1}) {
		t.Fatalf("Pass = %+v, %v, want no email yet", res, err)
	}
	f.surge(t, hackerNews, 27, began, start.Add(5*time.Minute))
	if res, err := f.pass(t, &m, 5*time.Minute); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
}

// The project's 1,400 usual visitors came over 28 days, or since it was created,
// but never in less than one.
func TestPassUsualDay(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name string
		age  time.Duration // the project's, as the surge began
		big  int64         // a fifth of its usual day
	}{
		{"a year old", 365 * day, 10},
		{"2 days old", 2 * day, 140},
		{"an hour old", time.Hour, 280},
		{"created since", -time.Hour, 280},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.person(t, "ann", member)
			began := start.Add(-2 * time.Hour)
			f.exec(t, "update projects set create_time = $2 where id = $1", f.project, began.Add(-tc.age))
			var m fakeMailer
			for i, visitors := range []int64{tc.big - 1, tc.big} {
				after := time.Duration(i) * 5 * time.Minute
				f.surge(t, hackerNews, visitors, began, start.Add(after))
				if res, err := f.pass(t, &m, after); err != nil || res.Sent != i {
					t.Fatalf("%d visitors: Pass = %+v, %v, want %d sent", visitors, res, err, i)
				}
			}
		})
	}
}

// burst is pug's note that 60 visitors, referred of whom came with a referrer, look automated. They came soon after began.
func (f *fixture) burst(t *testing.T, project string, referred int64, began time.Time) string {
	t.Helper()
	span := coreannotations.Span{Start: began.Add(10 * time.Minute), End: began.Add(12 * time.Minute)}
	id, _, err := coreannotations.NewService(f.pg).CreateBurstNote(t.Context(), project, "setup", "Likely automated", span, span.Start,
		coreannotations.Live{EndedAfter: span.Start}, annotationsv1.BurstDetails_builder{
			NewVisitorCount: proto.Int64(60), ReferredVisitorCount: &referred,
		}.Build())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Pug notes a burst of likely automated visitors apart from the source they came from.
func TestPassLeavesOutAnAutomatedSurge(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	began := start.Add(-2 * time.Hour)
	f.burst(t, f.newProject(t, "Another"), 60, began)
	robots := f.burst(t, f.project, 30, began)
	var m fakeMailer
	f.surge(t, hackerNews, 60, began, start)
	f.surge(t, reddit, 20, began.Add(time.Hour), start) // of people, who came after the robots
	if res, err := f.pass(t, &m, 0); err != nil || res != (Result{Notes: 2, Queued: 1, Sent: 1}) || m.mails[0].surge.Domain != reddit {
		t.Fatalf("Pass = %+v, %v, want one email, and none about the surge that is half robots", res, err)
	}
	// Ann says that they are people.
	f.exec(t, "update annotations set delete_time = now() where id = $1", robots)
	if res, err := f.pass(t, &m, 5*time.Minute); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
}

// Pug may note the burst only while the email waits for another try. The surge is then judged as it is by now, and an email
// that still goes says what it said before.
func TestPassJudgesAWaitingSurgeAgain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		visitors int64 // from the source by the second try, 60 of them robots
		want     Result
		email    string
	}{
		{"half robots by now", 120, Result{Notes: 1, Canceled: 1}, "ann canceled 1"},
		{"mostly people by now", 121, Result{Notes: 1, Sent: 1}, "ann sent 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.person(t, "ann", member)
			began := start.Add(-time.Hour)
			f.surge(t, hackerNews, 27, began, start)
			m := fakeMailer{fail: always(errors.New("provider is down"))}
			if res, err := f.pass(t, &m, 0); err == nil || res.Retried != 1 {
				t.Fatalf("the first pass: %+v, %v, want one to try again", res, err)
			}
			first := m.mails[0]

			f.surge(t, hackerNews, tc.visitors, began, start.Add(5*time.Minute))
			f.burst(t, f.newProject(t, "Another"), 60, began)
			f.burst(t, f.project, 60, began)
			m = fakeMailer{}
			if res, err := f.pass(t, &m, 5*time.Minute); err != nil || res != tc.want {
				t.Fatalf("Pass = %+v, %v, want %+v", res, err, tc.want)
			}
			f.wantEmails(t, tc.email)
			for _, sent := range m.mails {
				if diff := cmp.Diff(first, sent, cmp.AllowUnexported(mail{})); diff != "" {
					t.Errorf("the second try says something else (-first +second):\n%s", diff)
				}
			}
			if got := f.reason(t); tc.want.Canceled > 0 && got != "most of its visitors look automated" {
				t.Errorf("reason %q", got)
			}
		})
	}
}

// A burst that can't be read holds back the waiting emails of its own project, and of no other.
func TestPassUnreadableBurst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		own   bool // whether the burst is of the surge's project
		sent  int
		email string
	}{
		{"of another project", false, 1, "ann sent 2"},
		{"of the surge's project", true, 0, "ann pending 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.person(t, "ann", member)
			began := start.Add(-time.Hour)
			f.surge(t, hackerNews, 27, began, start)
			m := fakeMailer{fail: always(errors.New("provider is down"))}
			if res, err := f.pass(t, &m, 0); err == nil || res.Retried != 1 {
				t.Fatalf("the first pass: %+v, %v, want one to try again", res, err)
			}

			project := f.project
			if !tc.own {
				project = f.newProject(t, "Another")
			}
			broken := f.burst(t, project, 60, began)
			f.exec(t, `update annotations set burst = '{"newVisitorCount": "many"}' where id = $1`, broken)
			m = fakeMailer{}
			res, err := f.pass(t, &m, 5*time.Minute)
			if err == nil || !strings.Contains(err.Error(), broken) || res != (Result{Notes: 1, Sent: tc.sent}) {
				t.Errorf("Pass = %+v, %v, want %d sent, and an error that names the burst", res, err, tc.sent)
			}
			f.wantEmails(t, tc.email)
		})
	}
}

func TestPassUnreadableSurgeStopsNoOther(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	broken := f.surge(t, hackerNews, 50, start.Add(-time.Hour), start)
	f.exec(t, `update annotations set details = '{"visitorCount": "many"}' where id = $1`, broken)
	f.surge(t, reddit, 27, start.Add(-time.Hour), start)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	var m fakeMailer
	res, err := f.pass(t, &m, 0)
	if err == nil || !strings.Contains(err.Error(), broken) || res.Sent != 2 {
		t.Fatalf("Pass = %+v, %v, want the other two sent and an error naming the note", res, err)
	}
}

// An email that a release before this one queued has no copy of its note.
func TestPassSendsWhatAnOlderReleaseQueued(t *testing.T) {
	f := newFixture(t)
	f.person(t, "ann", member)
	f.gapNote(t, f.project, start.Add(-time.Minute))
	m := fakeMailer{fail: always(errors.New("provider is down"))}
	if _, err := f.pass(t, &m, 0); err == nil {
		t.Fatal("the first pass succeeded")
	}
	f.exec(t, "update alert_emails set details = null")
	m.fail = nil
	if res, err := f.pass(t, &m, 5*time.Minute); err != nil || res.Sent != 1 {
		t.Fatalf("Pass = %+v, %v, want one sent", res, err)
	}
	if diff := cmp.Diff(m.mails[0], m.mails[1], cmp.AllowUnexported(mail{})); diff != "" {
		t.Fatalf("it says something else (-before +after):\n%s", diff)
	}
}
