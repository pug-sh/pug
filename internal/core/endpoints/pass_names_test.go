package endpoints

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"

	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
)

// newNameGuard is a guard whose job runs names too, and the internet that it finds.
func newNameGuard(t *testing.T) (*guard, *internet) {
	t.Helper()
	i := newInternet(t)
	return guardOf(t, i.store), i
}

// setUp enters a name whose record is right and that Cloudflare has, as if it had worked until five minutes ago. The records
// of others have to go along, since a name server has only what it was last given.
func (i *internet) setUp(t *testing.T, project, name string, others ...string) Endpoint {
	t.Helper()
	e := i.createName(t, project, name)
	i.dns.has(append(others, name+" CNAME "+e.Target)...)
	i.check(t, e)
	i.cloudflare.has(name, "active", "active")
	i.exec(t, `update endpoints set problem = '', problem_time = null, problem_count = 0, told = 'works',
		answer_time = now() - interval '5 minutes', check_time = now() - interval '5 minutes', event_time = now() - interval '5 minutes' where id = $1`, e.ID)
	i.exec(t, "update edge_names set next_ask_time = now() - interval '4 minutes' where name = $1", name)
	i.cloudflare.took()
	return e
}

func TestPassTellsPeopleOfNames(t *testing.T) {
	g, i := newNameGuard(t)
	e := g.createName(t, g.project, theName)
	right := theName + " CNAME " + e.Target
	g.wantPass(t, "no record yet")
	i.dns.has(right)
	g.wantPass(t, "the record is there")
	g.wantPass(t, "Cloudflare is at it")
	i.cloudflare.has(theName, "active", "active")
	g.wantPass(t, "it works", "READY to sam@example.com")
	if n := g.jobs[0].GetEndpointNews(); n.GetAddress() != theName || n.GetTarget() != e.Target || n.HasFoundTarget() {
		t.Errorf("queued %v, want it about %s with its target %s", n, theName, e.Target)
	}
	g.wantPass(t, "it still works")

	g.exec(t, "update endpoints set event_time = now()")
	i.dns.has(theName + " CNAME shops.example.net")
	logs := captureLogs(t)
	g.wantPass(t, "its record leads elsewhere")
	g.wantPass(t, "for the second time")
	g.wantPass(t, "for the third time", "STOPPED to ada@example.com")
	if strings.Contains(logs.String(), "doesn't lead to pug yet") {
		t.Errorf("the log has it as a fault of pug's own: %s", logs)
	}
	if n := g.jobs[0].GetEndpointNews(); n.GetProblem() != "other_target" || n.GetFoundTarget() != "shops.example.net" || n.GetTarget() != e.Target {
		t.Errorf("queued %v, want where its record leads, and where it has to", n)
	}
	i.dns.has(right)
	g.wantPass(t, "its record is back", "WORKS_AGAIN to ada@example.com")
	if n := g.jobs[0].GetEndpointNews(); n.GetTarget() != e.Target || n.HasFoundTarget() || n.HasProblem() {
		t.Errorf("queued %v, want nothing of what was wrong", n)
	}
}

// The customer's own Cloudflare has refused pug's calls for days, and let every visitor through. What they hear once the record
// is gone is about the record alone.
func TestPassTellsSinceWhenARecordIsGone(t *testing.T) {
	g, i := newNameGuard(t)
	i.setUp(t, g.project, theName)
	// By now a pass looks at it once an hour.
	g.exec(t, `update endpoints set problem = 'refused', problem_time = now() - interval '2 days', problem_count = 70, event_time = now(),
		check_time = now() - interval '1 hour'`)
	i.dns.has()
	g.wantPass(t, "its record is gone")
	g.wantPass(t, "for the second time")
	g.wantPass(t, "for the third time", "STOPPED to ada@example.com")
	if since := time.Since(g.jobs[0].GetEndpointNews().GetStopTime().AsTime()).Round(time.Minute); since != 10*time.Minute {
		t.Errorf("they hear that it has been gone for %s, want 10 minutes", since)
	}
}

// Nobody but pug can do anything about these, so the log has them, and no email.
func TestPassKeepsItsOwnFaults(t *testing.T) {
	for name, tc := range map[string]struct {
		certificate string // what Cloudflare says of it
		problem     string
	}{
		"Cloudflare has the name, and nobody answers": {"active", "internal"},
		"Cloudflare has no certificate for it":        {"pending_deployment", "certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			g, i := newNameGuard(t)
			e := i.setUp(t, g.project, theName)
			answer := *i.site.handler.Load()
			i.site.answers(with(522, ""))
			i.cloudflare.has(theName, "active", tc.certificate)
			logs := captureLogs(t)
			for range 4 {
				g.wantPass(t, "nobody answers by it")
			}
			if got := g.one(t, e.ID); string(got.Problem) != tc.problem || got.State(time.Now()) != Broken {
				t.Errorf("%+v, want it broken by %s", got, tc.problem)
			}
			// Alerts look for these words.
			line := `msg="a name's record is right, and the name doesn't lead to pug yet" endpoint_id=` + e.ID + " project_id=" + g.project + " problem=" + tc.problem
			if n := strings.Count(logs.String(), line); n != 4 {
				t.Errorf("the log names it %d times, want each of 4 passes to: %s", n, logs)
			}
			i.cloudflare.has(theName, "active", "active")
			i.site.answers(answer)
			g.wantPass(t, "it works again, and nobody heard that it didn't")
		})
	}
}

// When nobody answers by any name, the fault is pug's own. So nobody hears of it and nothing is noted, and the log still has each.
func TestPassLogsItsOwnFaultsWhenUnsure(t *testing.T) {
	g, i := newNameGuard(t)
	var records, lines []string
	for n := range 3 {
		project, name := g.addProject(t, g.addOrg(t)), fmt.Sprintf("data%d.example.com", n)
		e := i.setUp(t, project, name, records...)
		records = append(records, name+" CNAME "+e.Target)
		lines = append(lines, `msg="a name's record is right, and the name doesn't lead to pug yet" endpoint_id=`+e.ID+" project_id="+project+" problem=internal")
	}
	i.site.answers(with(522, ""))
	g.later(t, 5*time.Minute)
	logs := captureLogs(t)
	if res, err := g.pass(t); res != (PassResult{Due: 3, Unsure: 3}) || err == nil || !strings.Contains(err.Error(), "names of 3 of the 3 orgs") {
		t.Errorf("Pass = %+v, %v; want it unsure about all three, and an error", res, err)
	}
	for _, line := range lines {
		if n := strings.Count(logs.String(), line); n != 1 {
			t.Errorf("the log has it %d times, want once: %s in %s", n, line, logs)
		}
	}
}

// Proxies come to pug by another way than names. When one way is broken, pug still says what is wrong on the other.
func TestPassWhenManyNamesFail(t *testing.T) {
	for _, areNames := range []bool{true, false} {
		t.Run(fmt.Sprintf("names fail: %t", areNames), func(t *testing.T) {
			g, i := newNameGuard(t)
			down := newSite(t, with(502, ""))
			var records []string
			for n := range 3 {
				org := g.addProject(t, g.addOrg(t))
				name := fmt.Sprintf("data%d.example.com", n)
				records = append(records, name+" CNAME "+i.setUp(t, org, name, records...).Target)
				if !areNames {
					g.enter(t, org, fmt.Sprintf("%s%d", down.address, n))
				}
			}
			var (
				alone, kind string
				want        PassResult
			)
			if areNames {
				alone, kind, want = g.enter(t, g.project, down.address), "names", PassResult{Due: 4, Wrong: 1, Unsure: 3}
				i.dns.has() // as if pug couldn't see any record
			} else {
				alone, kind, want = i.setUp(t, g.project, theName, records...).ID, "proxies", PassResult{Due: 7, Right: 3, Wrong: 1, Unsure: 3}
				i.dns.has(records...)
			}
			g.worked(t)
			res, err := g.pass(t)
			if res != want || err == nil || !strings.Contains(err.Error(), kind+" of 3 of the 3 orgs") || errors.Is(err, ErrNamesWait) {
				t.Errorf("Pass = %+v, %v; want %+v, and an error about %s", res, err, want, kind)
			}
			if e := g.one(t, alone); e.Problem == "" {
				t.Errorf("%+v, want it noted that this one fails", e)
			}
		})
	}
}

func TestListDueWithNames(t *testing.T) {
	g, _ := newNameGuard(t)
	add := func(problem, checked, failing string) string {
		t.Helper()
		id := xid.New().String()
		g.exec(t, `insert into endpoints (id, project_id, kind, address, target, problem, check_time, problem_time)
			values ($1, $2, 'name', $3, $4, $5, now() - $6::interval, now() - $7::interval)`, id, g.project, id+".example.com", theTarget, problem, checked, failing)
		return id
	}
	add("no_record", "23 hours", "31 days")
	add("no_record", "58 minutes", "2 days")
	// Nobody at the customer's can hurry the first two, and somebody may be waiting for them.
	noCertificate := add("certificate", "5 minutes", "31 days")
	noAnswer := add("internal", "6 minutes", "2 days")
	forbidden := add("caa", "61 minutes", "2 days")
	g.exec(t, `insert into edge_names (name, target, drop_time, next_ask_time) values
		('b.example.com', $1, now() - interval '1 hour', now() - interval '10 minutes'),
		('c.example.com', $1, now() - interval '2 hours', now() - interval '10 minutes'),
		('d.example.com', $1, now() - interval '3 hours', now() - interval '5 minutes'), ('a.example.com', $1, null, now() - interval '20 minutes')`, theTarget)
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(due), []string{forbidden, noAnswer, noCertificate}; !slices.Equal(got, want) {
		t.Errorf("due are %v, want %v", got, want)
	}
	if want := []string{"c.example.com", "b.example.com", "d.example.com"}; !slices.Equal(due.Names, want) {
		t.Errorf("the names to drop are %v, want %v, the longest waiting first, and last the one that the last pass tried", due.Names, want)
	}
}

// What a delete couldn't have Cloudflare do, the job does.
func TestPassDropsNames(t *testing.T) {
	g, i := newNameGuard(t)
	shop := newSite(t, pug(t, "secret", true, ""))
	var records []string
	add := func(project, name string) Endpoint {
		t.Helper()
		e := i.setUp(t, project, name, records...)
		records = append(records, name+" CNAME "+e.Target)
		return e
	}
	first, second := add(g.project, "data1.example.com"), add(g.project, "data2.example.com")
	kept := add(g.project, "data3.example.com")
	i.createName(t, g.other, "data3.example.com")
	g.enter(t, g.project, shop.address)
	g.worked(t)
	i.cloudflare.refuses(map[string]string{"DELETE": "500 1000"})
	for _, e := range []Endpoint{first, second, kept} {
		if err := g.Delete(t.Context(), g.project, e.ID); err != nil {
			t.Fatal(err)
		}
	}
	want := func(what string, want PassResult, wait bool, methods string, names, edge []string) {
		t.Helper()
		g.later(t, 5*time.Minute)
		i.cloudflare.took()
		if res, err := g.pass(t); res != want || errors.Is(err, ErrNamesWait) != wait || (err != nil) != wait {
			t.Errorf("%s: Pass = %+v, %v; want %+v, and that names wait: %t", what, res, err, want, wait)
		}
		if asked, got := i.cloudflare.took(); asked != methods || !slices.Equal(got, names) || !slices.Equal(i.edge(t), edge) {
			t.Errorf("%s: after %q Cloudflare has %v and the edge %v, want %v and %v after %q", what, asked, got, i.edge(t), names, edge, methods)
		}
	}
	all := []string{"data1.example.com", "data2.example.com", "data3.example.com"}
	third := "data3.example.com for " + kept.Target
	// A failure stops neither the other names nor the checks. The check of the third finds that it is needed.
	want("Cloudflare fails", PassResult{Due: 2, Right: 2}, true, "GET DELETE GET DELETE", all,
		[]string{"data1.example.com for " + first.Target + ", deleted", "data2.example.com for " + second.Target + ", deleted", third})
	i.cloudflare.refuses(nil)
	want("Cloudflare is back", PassResult{Due: 2, Right: 2, Dropped: 2}, false, "GET DELETE GET DELETE", []string{"data3.example.com"}, []string{third})
	want("there is nothing to drop", PassResult{Due: 2, Right: 2}, false, "", []string{"data3.example.com"}, []string{third})
}

// While Cloudflare hangs, pug still looks after the proxies.
func TestPassWithoutTheTimeForDrops(t *testing.T) {
	g, i := newNameGuard(t)
	e := i.setUp(t, g.project, theName)
	shop := newSite(t, pug(t, "secret", true, ""))
	g.enter(t, g.project, shop.address)
	g.exec(t, "delete from endpoints where id = $1", e.ID)
	g.exec(t, "update edge_names set drop_time = now()")
	leave := make(chan struct{})
	i.cloudflare.before(http.MethodGet, func() { <-leave })
	defer close(leave)
	g.dropTime = 200 * time.Millisecond
	began := time.Now()
	if res, err := g.pass(t); err != nil || res != (PassResult{Due: 1, Right: 1, Emails: 1}) || time.Since(began) > 5*time.Second {
		t.Errorf("Pass = %+v, %v after %s; want the proxy checked soon, and no error", res, err, time.Since(began))
	}
	if edge, want := i.edge(t), []string{theName + " for " + e.Target + ", deleted"}; !slices.Equal(edge, want) {
		t.Errorf("the edge has %v, want %v", edge, want)
	}
}

// A name that Cloudflare didn't delete has had its turn, so the next pass begins with the others. Otherwise a few for which it
// takes all the time there is would keep them waiting for good.
func TestPassDropsNamesInTurn(t *testing.T) {
	g, i := newNameGuard(t)
	i.setUp(t, g.project, "data1.example.com")
	i.setUp(t, g.project, "data2.example.com")
	g.exec(t, "delete from endpoints")
	g.exec(t, "update edge_names set next_ask_time = now() - interval '1 hour'")
	g.exec(t, "update edge_names set drop_time = now() where name = 'data1.example.com'")
	i.cloudflare.refuses(map[string]string{"GET": "500 1000"})
	if res, err := g.pass(t); res != (PassResult{}) || !errors.Is(err, ErrNamesWait) {
		t.Errorf("Pass = %+v, %v; want it to try the first, in vain", res, err)
	}
	g.exec(t, "update edge_names set drop_time = now() where name = 'data2.example.com'")
	g.later(t, 5*time.Minute)
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if want := []string{"data2.example.com", "data1.example.com"}; err != nil || !slices.Equal(due.Names, want) {
		t.Errorf("the next pass has to drop %v, %v; want %v", due.Names, err, want)
	}
}

// The time for a pass can be over in the middle of a look at a record, a moment before the pass has noticed. That says nothing
// about the name, and is no failure of the check.
func TestPassEndsDuringALook(t *testing.T) {
	g, i := newNameGuard(t)
	i.setUp(t, g.project, theName)
	due, err := ListDue(t.Context(), g.pg, g.checker)
	if err != nil || len(due.Endpoints) != 1 {
		t.Fatalf("due are %+v, %v; want the name", due, err)
	}
	leave := make(chan struct{})
	i.dns.does(func() { <-leave })
	defer close(leave)
	ctx := late{t.Context(), time.Now().Add(50 * time.Millisecond)}
	found, errs := NewWatcher(g.pg, g.checker, "", nil).checkAll(ctx, due.Endpoints)
	if len(found) != 0 || len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "cut short") {
		t.Errorf("found %+v, %v; want only that the pass was cut short", found, errs)
	}
}

// Anything else that fails beside Cloudflare is more than names that wait.
func TestPassFailsBesideCloudflare(t *testing.T) {
	g, i := newNameGuard(t)
	e := i.setUp(t, g.project, theName)
	i.cloudflare.has(theName, "pending", "pending_validation")
	i.cloudflare.refuses(map[string]string{"GET": "500 1000"})
	shop := newSite(t, pug(t, "secret", true, ""))
	g.enter(t, g.project, shop.address)
	g.takes = 0
	if res, err := g.pass(t); err == nil || errors.Is(err, ErrNamesWait) || !strings.Contains(err.Error(), "the queue is gone") || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("Pass = %+v, %v; want both errors, and no word that the rest is done", res, err)
	}
	g.takes = 1000
	g.later(t, 5*time.Minute)
	if res, err := g.pass(t); !errors.Is(err, ErrNamesWait) || res != (PassResult{Due: 2, Right: 1, Emails: 1}) {
		t.Errorf("Pass = %+v, %v; want everything done but the name", res, err)
	}
	if got := g.one(t, e.ID); got.Problem != "" {
		t.Errorf("%+v, want nothing noted about a name of which Cloudflare said nothing", got)
	}
}

// A name whose record is wrong for a month is given up at Cloudflare, and comes back by itself once the record does.
func TestPassGivesUpAName(t *testing.T) {
	g, i := newNameGuard(t)
	e := i.setUp(t, g.project, theName)
	right, edge := theName+" CNAME "+e.Target, theName+" for "+e.Target
	i.dns.has()
	want := func(what string, problem Problem, dropped int, methods string, left ...string) {
		t.Helper()
		g.exec(t, "update endpoints set check_time = now() - interval '2 days'")
		g.exec(t, "update edge_names set next_ask_time = now() - interval '2 days'")
		res, err := g.pass(t)
		asked, _ := i.cloudflare.took()
		if got := g.one(t, e.ID); err != nil || got.Problem != problem || res.Dropped != dropped || asked != methods || !slices.Equal(i.edge(t), left) {
			t.Errorf("%s: %+v, %v, problem %q, after %q the edge has %v; want %q, %d dropped, and %v after %q",
				what, res, err, got.Problem, asked, i.edge(t), problem, dropped, left, methods)
		}
	}
	failing := func(since string) {
		t.Helper()
		g.exec(t, `update endpoints set told = 'stopped', stop_told_time = now() - $1::interval, problem_time = now() - $1::interval,
			event_time = now() - interval '40 days'`, since)
	}
	want("the record is gone", ProblemNoRecord, 0, "", edge)
	failing("29 days 23 hours")
	want("for less than 30 days", ProblemNoRecord, 0, "", edge)
	want("the pass after that", ProblemNoRecord, 0, "", edge)
	failing("30 days")
	want("for 30 days", ProblemNoRecord, 0, "", edge+", deleted")
	want("the pass after that", ProblemNoRecord, 1, "GET DELETE")
	want("a day later", ProblemNoRecord, 0, "")
	i.dns.has(right)
	want("the record is back", ProblemCertificate, 0, "GET POST", edge)
	i.cloudflare.has(theName, "active", "active")
	want("Cloudflare has it again", "", 0, "", edge)

	// What was wrong in all that time doesn't matter.
	failing("40 days")
	g.exec(t, "update endpoints set problem = 'certificate'")
	i.dns.has()
	want("40 days without a certificate, and now without a record", ProblemNoRecord, 0, "", edge+", deleted")
}

func TestGivenUp(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	g := newGuard(t)
	g.checker.names = &names{domain: namesDomain, zone: newCloudflare(t).zone}
	for _, tc := range []struct {
		name string
		e    Endpoint
		want bool
	}{
		{"it works", Endpoint{}, false},
		{"no record for 30 days", Endpoint{Problem: ProblemNoRecord, ProblemTime: ago(30 * day)}, true},
		{"no record for less", Endpoint{Problem: ProblemNoRecord, ProblemTime: ago(30*day - time.Minute)}, false},
		{"another target for 30 days", Endpoint{Problem: ProblemOtherTarget, ProblemTime: ago(30 * day)}, true},
		{"no certificate for 30 days", Endpoint{Problem: ProblemCertificate, ProblemTime: ago(30 * day)}, false},
		{"pug has been down for 30 days", Endpoint{Problem: ProblemInternal, ProblemTime: ago(30 * day)}, false},
		{"its last visitors came a month ago", Endpoint{Problem: ProblemOtherTarget, ProblemTime: ago(40 * day), EventTime: ago(30 * day)}, true},
		// Only pug can't see the right record, as when the domain answers each continent in another way.
		{"visitors still come by it", Endpoint{Problem: ProblemOtherTarget, ProblemTime: ago(40 * day), EventTime: ago(30*day - time.Minute)}, false},
	} {
		if got := tc.e.givenUp(now); got != tc.want {
			t.Errorf("%s: given up = %t, want %t", tc.name, got, tc.want)
		}
		// Postgres decides the same, by the time of the drop.
		id, shift := xid.New().String(), time.Since(now)
		name := id + ".example.com"
		g.exec(t, "insert into edge_names (name, target, drop_time) values ($1, $2, now())", name, theTarget)
		g.exec(t, `insert into endpoints (id, project_id, kind, address, target, problem, problem_time, event_time) values ($1, $2, 'name', $3, $4, $5, $6, $7)`,
			id, g.project, name, theTarget, string(tc.e.Problem), orNull(tc.e.ProblemTime, shift), orNull(tc.e.EventTime, shift))
		if dropped, err := g.checker.dropName(t.Context(), g.pg, name); dropped != tc.want || err != nil {
			t.Errorf("%s: dropped = %t, %v; want %t", tc.name, dropped, err, tc.want)
		}
		var left int
		if err := g.pg.QueryRow(t.Context(), "select count(*) from edge_names where name = $1", name).Scan(&left); err != nil || left == 1 == tc.want {
			t.Errorf("%s: %d rows are left, %v; want it gone: %t", tc.name, left, err, tc.want)
		}
	}
}

// orNull is a time of a test's own day, moved to today, for Postgres.
func orNull(at time.Time, shift time.Duration) any {
	if at.IsZero() {
		return nil
	}
	return at.Add(shift)
}

// Whoever gets the email learns from it where the record leads, and where it has to.
func TestNewsEmailOfAName(t *testing.T) {
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	e := Endpoint{
		ID: "an-id", Address: theName, Target: theTarget, Problem: ProblemOtherTarget, FoundTarget: "shops.example.net",
		ProblemTime: now.Add(-20 * time.Minute), StopToldTime: now.Add(-48 * time.Hour),
	}
	for news, found := range map[News]string{NewsReady: "", NewsStopped: "shops.example.net", NewsWorksAgain: ""} {
		got := newsEmail("a-project", e, news, Recipient{CustomerID: "a-customer", Email: "ada@example.com"}, now).GetEndpointNews()
		if got.GetAddress() != theName || got.GetTarget() != theTarget || got.GetFoundTarget() != found || got.GetNews() == emailworkerv1.EndpointNews_ENDPOINT_NEWS_UNSPECIFIED {
			t.Errorf("%s: %v, want the name, its target, and the record that is there now: %q", news, got, found)
		}
	}
}
