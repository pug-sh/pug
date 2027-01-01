package endpoints

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
)

// guard is a Watcher over a store, with a pug at its own address and a queue that takes some more emails.
type guard struct {
	*store
	own                 *site
	takes               int // how many emails the queue takes before it fails
	ends                int // after how many the pass's own time is over, 0 for never
	jobs                []*emailworkerv1.EmailJob
	checkTime, dropTime time.Duration
}

func newGuard(t *testing.T) *guard {
	t.Helper()
	g := guardOf(t, newStore(t))
	g.checker = g.own.checker(t)
	return g
}

// guardOf has an admin and Sam, a member who enters the proxies and the names.
func guardOf(t *testing.T, s *store) *guard {
	t.Helper()
	g := &guard{store: s, own: newSite(t, pug(t, "secret", false, "")), takes: 1000, checkTime: checksLast, dropTime: dropsLast}
	g.exec(t, "update customers set email_verified_at = now() where id = $1", g.customer)
	g.join(t, g.customer, "MEMBER")
	g.person(t, "ada@example.com", "ADMIN")
	return g
}

func (g *guard) join(t *testing.T, customer, role string) {
	t.Helper()
	g.exec(t, "insert into org_members (org_id, customer_id, role) select org_id, $2, $3 from projects where id = $1", g.project, customer, "ORG_ROLE_"+role)
}

func (g *guard) person(t *testing.T, email, role string) {
	t.Helper()
	id := xid.New().String()
	g.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri, email_verified_at) values ($1, '', $2, '', '', now())", id, email)
	g.join(t, id, role)
}

// addOrg adds an org, beside the one that a store has with its two projects.
func (g *guard) addOrg(t *testing.T) string {
	t.Helper()
	id := xid.New().String()
	g.exec(t, "insert into orgs (id, display_name) values ($1, 'Another')", id)
	return id
}

func (g *guard) addProject(t *testing.T, org string) string {
	t.Helper()
	id := xid.New().String()
	g.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, $3)", id, org, "Project "+id) // an org has each name once
	return id
}

// enter puts Sam's proxy at address into the list, however pug would find that address.
func (g *guard) enter(t *testing.T, project, address string) string {
	t.Helper()
	id := xid.New().String()
	g.exec(t, "insert into endpoints (id, project_id, kind, address, created_by) values ($1, $2, 'proxy', $3, $4)", id, project, address, g.customer)
	return id
}

// worked makes the last call to every proxy a right one, of which people have heard, five minutes ago.
func (g *guard) worked(t *testing.T) {
	t.Helper()
	g.exec(t, `update endpoints set problem = '', problem_time = null, problem_count = 0, told = 'works',
		answer_time = now() - interval '5 minutes', check_time = now() - interval '5 minutes', event_time = now() - interval '5 minutes'`)
}

// later lets time pass for all that pug knows about its proxies.
func (g *guard) later(t *testing.T, d time.Duration) {
	t.Helper()
	g.exec(t, `update endpoints set check_time = check_time - d, problem_time = problem_time - d, answer_time = answer_time - d,
		event_time = event_time - d, stop_told_time = stop_told_time - d from make_interval(secs => $1) d`, d.Seconds())
	g.exec(t, "update edge_names set next_ask_time = next_ask_time - make_interval(secs => $1)", d.Seconds())
}

func (g *guard) pass(t *testing.T) (PassResult, error) {
	t.Helper()
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if err != nil {
		t.Fatal(err)
	}
	g.checker.own.Transport = g.own.server.Client().Transport
	ctx, end := context.WithCancel(t.Context())
	defer end()
	w := NewWatcher(g.pg, g.checker, "https://"+g.own.address+"/", func(_ context.Context, job *emailworkerv1.EmailJob) error {
		if g.takes == 0 {
			return errors.New("the queue is gone")
		}
		if err := protovalidate.Validate(job); err != nil {
			t.Errorf("a job that the worker refuses: %v", err)
		}
		g.takes--
		g.jobs = append(g.jobs, job)
		if len(g.jobs) == g.ends {
			end()
		}
		return nil
	})
	w.checkTime, w.dropTime = g.checkTime, g.dropTime
	return w.Pass(ctx, due, time.Now())
}

// wantPass runs a pass five minutes after the last one, without an error, and wants these emails from it.
func (g *guard) wantPass(t *testing.T, what string, want ...string) {
	t.Helper()
	g.later(t, 5*time.Minute)
	g.jobs = nil
	res, err := g.pass(t)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got := g.emails(); !slices.Equal(got, want) || res.Emails != len(want) {
		t.Errorf("%s: %d emails, %v; want %v", what, res.Emails, got, want)
	}
}

func (g *guard) emails() []string {
	out := make([]string, len(g.jobs))
	for i, job := range g.jobs {
		n := job.GetEndpointNews()
		out[i] = strings.TrimPrefix(n.GetNews().String(), "ENDPOINT_NEWS_") + " to " + n.GetEmail()
	}
	slices.Sort(out)
	return out
}

func (g *guard) one(t *testing.T, id string) Endpoint {
	t.Helper()
	for _, project := range []string{g.project, g.other} {
		for _, e := range g.list(t, project) {
			if e.ID == id {
				return e
			}
		}
	}
	t.Fatalf("no endpoint %s", id)
	return Endpoint{}
}

func (s *site) answers(h http.HandlerFunc) { s.handler.Store(&h) }

func TestPassTellsPeople(t *testing.T) {
	g := newGuard(t)
	g.exec(t, "update projects set reporting_timezone = 'Europe/Berlin' where id = $1", g.project)
	right, down := pug(t, "secret", true, "cloudflare/1"), with(502, "")
	shop := newSite(t, down)
	id := g.enter(t, g.project, shop.address)

	g.wantPass(t, "nobody there yet")
	g.wantPass(t, "still nobody")
	shop.answers(right)
	g.wantPass(t, "it is there", "READY to sam@example.com")
	job := g.jobs[0]
	want := emailworkerv1.EmailJob_builder{
		DispatchId: proto.String(id + "-ready-" + g.customer),
		EndpointNews: emailworkerv1.EndpointNewsPayload_builder{
			Email: proto.String("sam@example.com"), ProjectId: proto.String(g.project), ProjectName: proto.String("Shop"), TimeZone: proto.String("Europe/Berlin"),
			Address: proto.String(shop.address), News: emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY.Enum(), HasEvents: proto.Bool(false),
			NewsTime: job.GetEndpointNews().GetNewsTime(),
		}.Build(),
	}.Build()
	if !proto.Equal(job, want) || time.Since(job.GetEndpointNews().GetNewsTime().AsTime()).Abs() > time.Minute {
		t.Errorf("queued %v, want %v, as news of now", job, want)
	}
	if e := g.one(t, id); e.Proxy != "cloudflare/1" {
		t.Errorf("proxy = %q, want cloudflare/1", e.Proxy)
	}
	g.wantPass(t, "it is still there")

	g.exec(t, "update endpoints set event_time = now()")
	g.wantPass(t, "an event came through")
	shop.answers(down)
	g.wantPass(t, "the first failure")
	g.wantPass(t, "the second")
	g.wantPass(t, "the third", "STOPPED to ada@example.com")
	stopped := g.jobs[0].GetEndpointNews()
	if since := g.one(t, id).ProblemTime; stopped.GetProblem() != "unreachable" || !stopped.GetStopTime().AsTime().Equal(since) ||
		time.Since(since) < 10*time.Minute || g.jobs[0].GetDispatchId() == "" {
		t.Errorf("queued %v, want it unreachable since %s", g.jobs[0], since)
	}
	g.wantPass(t, "the fourth")
	shop.answers(right)
	g.wantPass(t, "it works again", "WORKS_AGAIN to ada@example.com")
	if again := g.jobs[0].GetEndpointNews(); time.Since(again.GetStopTime().AsTime()) < 9*time.Minute || time.Since(again.GetStopTime().AsTime()) > 12*time.Minute || again.HasProblem() {
		t.Errorf("queued %v, want when they heard that it had stopped, two passes ago", again)
	}

	// It goes on like that all day.
	shop.answers(down)
	for _, what := range []string{"down again", "down for the second time", "down for the third time"} {
		g.wantPass(t, what)
	}
	if e := g.one(t, id); e.State(time.Now()) != Broken {
		t.Errorf("state = %d, want it broken", e.State(time.Now()))
	}
	shop.answers(right)
	g.wantPass(t, "up again, of which nobody waits to hear")
}

// Each of these people is told or left out for a reason of their own.
func TestPassRecipients(t *testing.T) {
	g := newGuard(t)
	shop := newSite(t, pug(t, "secret", true, ""))
	id := g.enter(t, g.project, shop.address)
	g.person(t, "zoe@example.com", "ADMIN")
	g.person(t, "vic@example.com", "VIEWER")
	g.person(t, "mia@example.com", "MEMBER")
	g.person(t, "new@example.com", "ADMIN")
	g.exec(t, "update customers set email_verified_at = null where email = 'new@example.com'")
	g.person(t, coreauth.DemoViewerEmail, "ADMIN")
	g.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri, email_verified_at) values ('00000000000000000009', '', 'else@example.com', '', '', now())")
	g.wantPass(t, "it is ready", "READY to sam@example.com")

	g.worked(t)
	shop.answers(with(502, ""))
	g.wantPass(t, "down")
	g.wantPass(t, "down for the second time")
	g.wantPass(t, "down for the third time", "STOPPED to ada@example.com", "STOPPED to zoe@example.com")

	// Whoever entered it has left, so nobody waits to hear that it is ready. It stays said once they are back.
	g.exec(t, "update endpoints set told = '', problem = '', problem_time = null, problem_count = 0")
	g.exec(t, "delete from org_members where customer_id = $1", g.customer)
	shop.answers(pug(t, "secret", true, ""))
	g.wantPass(t, "ready, and Sam has left")
	if e := g.one(t, id); e.Told != toldWorks {
		t.Errorf("told = %q, want works", e.Told)
	}
}

// A queue that fails after some of the emails gets all of them again, by the same keys.
func TestPassGoesOnWhereTheQueueFailed(t *testing.T) {
	g := newGuard(t)
	for i := range 4 {
		g.person(t, fmt.Sprintf("admin%d@example.com", i), "ADMIN")
	}
	shop, blog := newSite(t, with(502, "")), newSite(t, pug(t, "secret", true, ""))
	g.enter(t, g.project, shop.address)
	id := g.enter(t, g.other, blog.address)
	g.worked(t)
	g.wantPass(t, "down")
	g.wantPass(t, "down for the second time")

	g.later(t, 5*time.Minute)
	g.takes = 2
	blog.answers(func(w http.ResponseWriter, r *http.Request) { // the last to answer, so its turn comes after the queue has failed
		time.Sleep(100 * time.Millisecond)
		pug(t, "secret", true, "")(w, r)
	})
	res, err := g.pass(t)
	if err == nil || !strings.Contains(err.Error(), "the queue is gone") || res.Emails != 2 || res.Right != 1 || res.Wrong != 1 {
		t.Fatalf("Pass = %+v, %v; want 2 emails and the queue's error", res, err)
	}
	if e := g.one(t, id); time.Since(e.AnswerTime) > time.Minute {
		t.Errorf("the other proxy's last answer was at %s, want just now", e.AnswerTime)
	}
	first := g.jobs
	g.takes = 1000
	g.wantPass(t, "the queue is back", "STOPPED to ada@example.com", "STOPPED to admin0@example.com", "STOPPED to admin1@example.com",
		"STOPPED to admin2@example.com", "STOPPED to admin3@example.com")
	for i, job := range first {
		// What time passed between the two is later's doing, and moved the time in the key.
		if again := g.jobs[i]; again.GetEndpointNews().GetEmail() != job.GetEndpointNews().GetEmail() {
			t.Errorf("the second time, %s comes instead of %s", again.GetEndpointNews().GetEmail(), job.GetEndpointNews().GetEmail())
		}
	}
	g.wantPass(t, "everybody knows")
}

// A pass that is cut short leaves people who heard of a proxy and people who didn't. Whatever becomes of it, the later ones
// have to tell both.
func TestPassCutShort(t *testing.T) {
	for name, cut := range map[string]struct{ takes, ends int }{
		"the queue fails after the first of two emails": {1, 0},
		"it couldn't note that everybody heard of it":   {1000, 2},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGuard(t)
			g.person(t, "zoe@example.com", "ADMIN")
			right, down := pug(t, "secret", true, ""), with(502, "")
			shop := newSite(t, down)
			g.enter(t, g.project, shop.address)
			g.worked(t)
			cutShort := func(what, first string) {
				t.Helper()
				g.later(t, 5*time.Minute)
				g.jobs, g.takes, g.ends = nil, cut.takes, cut.ends
				if _, err := g.pass(t); err == nil || len(g.jobs) == 0 || g.emails()[0] != first {
					t.Fatalf("%s: %v, and the emails %v; want an error after %s", what, err, g.emails(), first)
				}
				g.takes, g.ends = 1000, 0
			}

			g.wantPass(t, "the first failure")
			g.wantPass(t, "the second")
			cutShort("it stopped", "STOPPED to ada@example.com")
			shop.answers(right)
			g.wantPass(t, "it works before both know that it had stopped", "WORKS_AGAIN to ada@example.com", "WORKS_AGAIN to zoe@example.com")
			g.wantPass(t, "both know")

			shop.answers(down)
			g.later(t, 24*time.Hour)
			g.exec(t, "update endpoints set event_time = now(), answer_time = now()")
			g.wantPass(t, "the first failure on the next day")
			g.wantPass(t, "the second on that day")
			cutShort("it stopped on that day", "STOPPED to ada@example.com")
			g.wantPass(t, "it is still down", "STOPPED to ada@example.com", "STOPPED to zoe@example.com")
			g.wantPass(t, "both know that it is")

			shop.answers(right)
			cutShort("it works again", "WORKS_AGAIN to ada@example.com")
			shop.answers(down)
			for _, what := range []string{"down before both know that it works", "down for the second time", "down for the third, within a day"} {
				g.wantPass(t, what)
			}
			g.later(t, 24*time.Hour)
			g.wantPass(t, "it stays down", "STOPPED to ada@example.com", "STOPPED to zoe@example.com")
		})
	}

	t.Run("the only email", func(t *testing.T) {
		g := newGuard(t)
		shop := newSite(t, pug(t, "secret", true, ""))
		g.enter(t, g.project, shop.address)
		g.takes = 0
		if res, err := g.pass(t); err == nil || res.Emails != 0 {
			t.Fatalf("Pass = %+v, %v; want no email and the queue's error", res, err)
		}
		g.takes = 1000
		g.wantPass(t, "the queue is back", "READY to sam@example.com")
		g.wantPass(t, "Sam knows")
	})
}

// The server and this job disagree about the secret, so every proxy would seem to lead to another pug.
func TestPassWithAnotherSecret(t *testing.T) {
	g := newGuard(t)
	shop := newSite(t, pug(t, "another", true, ""))
	g.own.answers(pug(t, "another", false, ""))
	id := g.enter(t, g.project, shop.address)
	g.worked(t)
	res, err := g.pass(t)
	if err == nil || !strings.Contains(err.Error(), "PUG_JWT_SECRET_KEY") || res != (PassResult{Due: 1}) || shop.calls.Load() != 0 || len(g.jobs) != 0 {
		t.Errorf("Pass = %+v, %v, %d calls and the emails %v; want an error before any call", res, err, shop.calls.Load(), g.emails())
	}
	if e := g.one(t, id); e.Problem != "" {
		t.Errorf("problem = %q, want none", e.Problem)
	}
}

// Whatever is wrong with pug itself is wrong at every proxy too.
func TestPassWhilePugIsDown(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"nobody answers": with(503, ""), "an older server": with(404, "404 page not found"), "a firewall": with(403, ""),
	} {
		t.Run(name, func(t *testing.T) {
			g := newGuard(t)
			g.own.answers(answer)
			shop, blog := newSite(t, answer), newSite(t, pug(t, "secret", true, ""))
			broken, right := g.enter(t, g.project, shop.address), g.enter(t, g.project, blog.address)
			// Of one that never worked, nobody has to know. The other's good news waits.
			if res, err := g.pass(t); err != nil || res != (PassResult{Due: 2, Right: 1, Unsure: 1}) || g.one(t, right).AnswerTime.IsZero() {
				t.Errorf("Pass = %+v, %v; want the right answer noted, nobody told, and no error", res, err)
			}
			if e := g.one(t, broken); e.Problem != "" || e.CheckTime.IsZero() {
				t.Errorf("%+v, want a call without a word on the problem", e)
			}
			g.own.answers(pug(t, "secret", false, ""))
			g.wantPass(t, "pug is back", "READY to sam@example.com")
			g.own.answers(answer)
			g.exec(t, "update endpoints set told = 'stopped', stop_told_time = now() - interval '1 hour' where id = $1", right)
			g.wantPass(t, "another works again while pug is down")
			g.own.answers(pug(t, "secret", false, ""))
			g.wantPass(t, "pug is back again", "WORKS_AGAIN to ada@example.com")
			g.own.answers(answer)
			g.worked(t)
			for range 4 {
				g.jobs = nil
				res, err := g.pass(t)
				if err == nil || !strings.Contains(err.Error(), "nobody is told") || res != (PassResult{Due: 2, Right: 1, Unsure: 1}) {
					t.Errorf("Pass = %+v, %v; want nobody told, and an error for us", res, err)
				}
				g.later(t, 5*time.Minute)
			}
			if e := g.one(t, broken); e.Problem != "" || time.Since(g.one(t, right).AnswerTime) > 6*time.Minute {
				t.Errorf("%+v, want no word on the problem", e)
			}

			// It failed three times in five minutes, which isn't long enough. Nor is it only because time goes by.
			g.exec(t, "update endpoints set problem = 'unreachable', problem_time = now() - interval '5 minutes', problem_count = 3 where id = $1", broken)
			g.later(t, 5*time.Minute)
			g.jobs = nil
			if res, err := g.pass(t); err != nil || res != (PassResult{Due: 2, Right: 1, Unsure: 1}) || len(g.jobs) != 0 {
				t.Errorf("Pass = %+v, %v, with the emails %v; want nobody told", res, err, g.emails())
			}
		})
	}
}

// When many fail at once, it is pug's fault, whatever its own address says. One site that is down isn't many.
func TestPassWhenManyFail(t *testing.T) {
	for _, tc := range []struct {
		name            string
		failing, worked int // orgs
		each            int // projects in each, with a proxy in every one
		ours            bool
	}{
		{"three of six orgs", 3, 6, 1, true},
		{"three of seven", 3, 7, 1, false},
		{"two of two", 2, 2, 1, false},
		{"one org's three projects", 1, 1, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuard(t)
			down, up := newSite(t, with(502, "")), newSite(t, nil)
			up.answers(func(w http.ResponseWriter, r *http.Request) {
				r.URL.Path = "/data" + r.URL.Path[strings.Index(r.URL.Path[1:], "/")+1:]
				pug(t, "secret", true, "")(w, r)
			})
			for i := range tc.worked {
				org, s := g.addOrg(t), up
				if i < tc.failing {
					s = down
				}
				for j := range tc.each {
					g.enter(t, g.addProject(t, org), fmt.Sprintf("%s%d-%d", s.address, i, j))
				}
			}
			g.worked(t)
			// One that has failed for longer says nothing about today.
			g.exec(t, "insert into endpoints (id, project_id, kind, address, problem, problem_time, problem_count) values ($1, $2, 'proxy', $3, 'unreachable', now(), 9)",
				xid.New().String(), g.project, down.address)
			// And one is new and works, of which Sam has yet to hear.
			g.enter(t, g.project, up.address+"-new")
			res, err := g.pass(t)
			want := PassResult{Due: tc.worked*tc.each + 2, Right: (tc.worked-tc.failing)*tc.each + 1, Wrong: tc.failing*tc.each + 1, Emails: 1}
			if tc.ours {
				want.Wrong, want.Unsure, want.Emails = 0, want.Wrong, 0
			}
			if res != want || (err != nil) != tc.ours {
				t.Errorf("Pass = %+v, %v; want %+v, and an error: %t", res, err, want, tc.ours)
			}
		})
	}
}

func TestFailingOrgs(t *testing.T) {
	worked, failedBefore, never := Endpoint{AnswerTime: time.Unix(1, 0)}, Endpoint{AnswerTime: time.Unix(1, 0), Problem: ProblemUnreachable}, Endpoint{}
	name := worked
	name.Target = theTarget
	fails, otherAnswer := outcome{problem: ProblemUnreachable}, outcome{problem: ProblemOtherAnswer}
	found := []finding{
		{orgID: "first of two fails", projectID: "p1", before: worked, outcome: fails}, {orgID: "first of two fails", projectID: "p2", before: worked},
		{orgID: "second of two fails", projectID: "p3", before: worked}, {orgID: "second of two fails", projectID: "p4", before: worked, outcome: otherAnswer},
		{orgID: "works", projectID: "p5", before: worked}, {orgID: "works", projectID: "p5", before: name, outcome: fails},
		{orgID: "failed before", projectID: "p6", before: failedBefore, outcome: fails},
		{orgID: "never worked", projectID: "p7", before: never, outcome: fails},
	}
	if failing, all := failingOrgs(found, false); failing != 2 || all != 3 {
		t.Errorf("proxies of %d of %d orgs fail, want 2 of the 3 where one worked", failing, all)
	}
	if failing, all := failingOrgs(found, true); failing != 1 || all != 1 {
		t.Errorf("names of %d of %d orgs fail, want those of the only one that has any", failing, all)
	}
}

func TestPassCallsSeveralAtOnce(t *testing.T) {
	g := newGuard(t)
	var now, most atomic.Int32
	slow := newSite(t, func(w http.ResponseWriter, _ *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusBadGateway)
	})
	for i := range 40 {
		g.enter(t, g.project, fmt.Sprintf("%s%d", slow.address, i))
	}
	if res, err := g.pass(t); err != nil || res.Wrong != 40 || most.Load() < 2 || most.Load() > checksAtOnce {
		t.Errorf("Pass = %+v, %v, %d calls at once; want 40 and at most %d", res, err, most.Load(), checksAtOnce)
	}

	// Without the time for all, the next pass begins with the others.
	leave := make(chan struct{})
	slow.answers(func(http.ResponseWriter, *http.Request) { <-leave })
	defer close(leave)
	g.later(t, 5*time.Minute)
	g.checkTime = 300 * time.Millisecond
	before := slow.calls.Load()
	res, err := g.pass(t)
	if called := slow.calls.Load() - before; err != nil || res != (PassResult{Due: 40}) || called == 0 || called > checksAtOnce {
		t.Errorf("Pass = %+v, %v after %d calls; want it to end in time, without an error", res, err, called)
	}
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if n := len(due.Endpoints); err != nil || n < 40-checksAtOnce || n == 40 {
		t.Errorf("%d are due, %v; want those that had no call", n, err)
	}
}

func TestPassSkipsWhatIsGone(t *testing.T) {
	g := newGuard(t)
	shop := newSite(t, nil)
	id := g.enter(t, g.project, shop.address)
	shop.answers(func(w http.ResponseWriter, r *http.Request) {
		if err := g.Delete(t.Context(), g.project, id); err != nil {
			t.Error(err)
		}
		pug(t, "secret", true, "")(w, r)
	})
	g.wantPass(t, "deleted during the call")

	blog := newSite(t, pug(t, "secret", true, ""))
	g.enter(t, g.project, blog.address)
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if err != nil || len(due.Endpoints) != 1 {
		t.Fatalf("due are %+v, %v; want one proxy", due, err)
	}
	// Somebody asks for a call in Settings before the pass gets to it.
	g.exec(t, "update endpoints set check_time = now()")
	w := NewWatcher(g.pg, blog.checker(t), "", nil)
	if res, err := w.Pass(t.Context(), due, time.Now()); err != nil || res != (PassResult{Due: 1}) || blog.calls.Load() != 0 {
		t.Errorf("Pass = %+v, %v, and %d calls; want none", res, err, blog.calls.Load())
	}

	// And somebody asks while the pass's own call runs, which fails. Theirs is the newer, and found it right.
	blog.answers(func(w http.ResponseWriter, _ *http.Request) {
		g.exec(t, "update endpoints set check_time = now(), answer_time = now()")
		w.WriteHeader(http.StatusBadGateway)
	})
	g.wantPass(t, "overtaken")
	if e := g.list(t, g.project)[0]; e.Problem != "" {
		t.Errorf("%+v, want what the newer call found", e)
	}
}

func TestListDue(t *testing.T) {
	g := newGuard(t)
	gone := g.addProject(t, g.addOrg(t))
	g.exec(t, "update projects set deletion_time = now() where id = $1", gone)
	want := make([]string, 5)
	// place is where it comes in the list, or -1. They are entered in another order than that.
	add := func(place int, project, checked, failing string) {
		t.Helper()
		id := g.enter(t, project, "www.example.com/"+xid.New().String())
		g.exec(t, "update endpoints set check_time = now() - nullif($2, '')::interval, problem_time = now() - nullif($3, '')::interval where id = $1", id, checked, failing)
		if place >= 0 {
			want[place] = id
		}
	}
	add(4, g.project, "4 minutes 5 seconds", "")
	add(2, g.project, "59 minutes 5 seconds", "29 days")
	add(0, g.project, "", "")
	add(3, g.other, "5 minutes", "23 hours")
	add(1, g.project, "24 hours 5 seconds", "31 days")
	add(-1, g.project, "23 hours 59 minutes", "31 days")
	add(-1, g.project, "58 minutes", "29 days")
	add(-1, g.other, "58 minutes", "25 hours")
	add(-1, g.project, "3 minutes", "")
	add(-1, g.project, "3 minutes", "23 hours")
	add(-1, gone, "", "")
	// A server without names leaves them alone, whatever there is to do.
	g.exec(t, "insert into endpoints (id, project_id, kind, address, target) values ('a name', $1, 'name', $2, $3)", g.project, theName, theTarget)
	g.exec(t, "insert into edge_names (name, target, drop_time) values ($1, $2, now())", theName, theTarget)
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(due); !slices.Equal(got, want) || len(due.Names) != 0 {
		t.Fatalf("due are %v, and the names %v; want %v, the longest waiting first, and no names", got, due.Names, want)
	}
	if due.Endpoints[3].ProjectID != g.other || due.Endpoints[4].ProjectID != g.project {
		t.Errorf("projects = %s, %s; want %s, %s", due.Endpoints[3].ProjectID, due.Endpoints[4].ProjectID, g.other, g.project)
	}
}

func ids(due Due) []string {
	var all []string
	for _, d := range due.Endpoints {
		all = append(all, d.ID)
	}
	return all
}

func TestNewsEmail(t *testing.T) {
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	e := Endpoint{
		ID: "an-id", Address: "www.example.com/data", Problem: ProblemOtherAnswer,
		ProblemTime: now.Add(-20 * time.Minute), EventTime: now.Add(-time.Hour), StopToldTime: now.Add(-48 * time.Hour),
	}
	to := Recipient{CustomerID: "a-customer", Email: "ada@example.com", ProjectName: "Shop", ReportingTimezone: "Asia/Kolkata"}
	for _, tc := range []struct {
		news News
		key  string
		want emailworkerv1.EndpointNewsPayload_builder
	}{
		{NewsReady, "an-id-ready-a-customer", emailworkerv1.EndpointNewsPayload_builder{
			News: emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY.Enum(), HasEvents: proto.Bool(true),
		}},
		{NewsStopped, "an-id-stopped-1798738800-a-customer", emailworkerv1.EndpointNewsPayload_builder{
			News: emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED.Enum(), Problem: proto.String("other_answer"), StopTime: timestamppb.New(e.ProblemTime),
		}},
		{NewsWorksAgain, "an-id-works_again-1798567200-a-customer", emailworkerv1.EndpointNewsPayload_builder{
			News: emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN.Enum(), StopTime: timestamppb.New(e.StopToldTime),
		}},
	} {
		tc.want.Email, tc.want.ProjectId, tc.want.ProjectName = proto.String("ada@example.com"), proto.String("a-project"), proto.String("Shop")
		tc.want.TimeZone, tc.want.Address, tc.want.NewsTime = proto.String("Asia/Kolkata"), proto.String("www.example.com/data"), timestamppb.New(now)
		want := emailworkerv1.EmailJob_builder{DispatchId: proto.String(tc.key), EndpointNews: tc.want.Build()}.Build()
		if got := newsEmail("a-project", e, tc.news, to, now); !proto.Equal(got, want) {
			t.Errorf("%s: %v, want %v", tc.news, got, want)
		}
	}
}
