package endpoints

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const namesDomain = "names.example.net"

func TestParseName(t *testing.T) {
	long := strings.Repeat("x", 63)
	for raw, want := range map[string]string{
		"data.example.com":                  "data.example.com",
		"Data.Example.COM.":                 "data.example.com",
		" https://data.example.com/\n":      "data.example.com",
		"HTTPS://data.example.com":          "data.example.com",
		"data.shop.example.co.uk":           "data.shop.example.co.uk",
		"B\u00fccher.example.com":           "xn--bcher-kva.example.com",
		"qa--data.example.com":              "qa--data.example.com",
		"www2.example.com":                  "www2.example.com",
		long + ".example.com":               long + ".example.com",
		"data.othernames.example.net":       "data.othernames.example.net",
		"data.othernames-example.net":       "data.othernames-example.net",
		"data.example.github.io":            "data.example.github.io", // of whoever has example.github.io
		"https://xn--bcher-kva.example.com": "xn--bcher-kva.example.com",
	} {
		if got, err := ParseName(raw, namesDomain); got != want || err != nil {
			t.Errorf("ParseName(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", " ", ".", "data", "localhost", "com", "co.uk",
		"example.com", "example.co.uk", "example.github.io", // a record like pug's can't stand there
		"www.example.com", "WWW.example.com", "www.shop.example.com", // the site is there
		"*.example.com", "data_.example.com", "-data.example.com", "data..example.com", "da ta.example.com", "data.example.com\x00", "x" + long + ".example.com",
		"http://data.example.com", "ftp://data.example.com", "https://https://data.example.com", "me@data.example.com", "me:secret@data.example.com",
		"data.example.com/data", "data.example.com//", "data.example.com?x=1", "data.example.com#top", "data.example.com:8443", "data.example.com:443", "data.example.com:",
		"203.0.113.7", "[2001:db8::1]", "2001:db8::1",
		namesDomain, "data." + namesDomain, "Data." + strings.ToUpper(namesDomain), // pug's own, where the records lead
		"db.svc.cluster.local", "printer.local", "metadata.google.internal", "data.example", "data.test", // only an internal network knows these
	} {
		if got, err := ParseName(raw, namesDomain); got != "" || !errors.Is(err, ErrName) {
			t.Errorf("ParseName(%q) = %q, %v; want ErrName", raw, got, err)
		}
	}
}

// Customers have these targets in their DNS, so they can never come out otherwise.
func TestNameTarget(t *testing.T) {
	const org, another = "00000000000000000001", "00000000000000000002"
	for _, tc := range []struct{ org, name, want string }{
		{org, "data.example.com", "85jcqi7v37.names.example.net"},
		{another, "data.example.com", "a7tn2em2ht.names.example.net"},
		{org, "stats.example.com", "ka969cp4c4.names.example.net"},
	} {
		if got := nameTarget(tc.org, tc.name, namesDomain); got != tc.want {
			t.Errorf("nameTarget(%s, %s) = %s, want %s", tc.org, tc.name, got, tc.want)
		}
	}
}

func TestNewCheckerWithNames(t *testing.T) {
	all := Config{NamesDomain: namesDomain, NamesZoneID: "zone", NamesToken: "a token"}
	for _, tc := range []struct {
		name string
		cfg  Config
		runs bool
		says string // in the error that stops the start, if one does
	}{
		{"none", Config{}, false, ""},
		{"none, and private addresses allowed", Config{AllowPrivate: true}, false, ""},
		{"all three", all, true, ""},
		{"all three from files, which end in a newline", Config{NamesDomain: "Names.Example.net\n", NamesZoneID: "zone\n", NamesToken: "a token\n"}, true, ""},
		{"no domain", Config{NamesZoneID: "zone", NamesToken: "a token"}, false, "PUG_NAMES_DOMAIN"},
		{"no zone", Config{NamesDomain: namesDomain, NamesToken: "a token"}, false, "PUG_NAMES_CLOUDFLARE_ZONE_ID"},
		{"no token", Config{NamesDomain: namesDomain, NamesZoneID: "zone"}, false, "PUG_NAMES_CLOUDFLARE_API_TOKEN"},
		{"the domain alone", Config{NamesDomain: namesDomain}, false, "PUG_NAMES_CLOUDFLARE_ZONE_ID"},
		{"no domain's name", Config{NamesDomain: "https://names.example.net", NamesZoneID: "zone", NamesToken: "a token"}, false, "PUG_NAMES_DOMAIN"},
	} {
		c, err := NewChecker(newProver(t, "secret"), tc.cfg)
		if tc.says == "" && err != nil || tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)) {
			t.Errorf("%s: %v, want an error that says %q", tc.name, err, tc.says)
		}
		if err != nil && strings.Contains(err.Error(), "a token") {
			t.Errorf("%s: the error has the token in it: %v", tc.name, err)
		}
		if got := (&Service{checker: c}).RunsNames(); got != tc.runs {
			t.Errorf("%s: runs names = %t, want %t", tc.name, got, tc.runs)
		} else if got && c.names.domain != namesDomain {
			t.Errorf("%s: domain = %q, want %q", tc.name, c.names.domain, namesDomain)
		}
	}
}

// newNameStore is a store whose server runs names. It reaches nobody until a test says whom.
func newNameStore(t *testing.T) *store {
	t.Helper()
	s := newStore(t)
	s.checker.names = &names{domain: namesDomain}
	return s
}

// of is a project of the store as the page's calls have it.
func (s *store) of(t *testing.T, project string) *dbread.Project {
	t.Helper()
	p := &dbread.Project{ID: project}
	if err := s.pg.QueryRow(t.Context(), "select org_id from projects where id = $1", project).Scan(&p.OrgID); err != nil {
		t.Fatal(err)
	}
	return p
}

// anotherOrg returns a project of another org.
func (s *store) anotherOrg(t *testing.T) string {
	t.Helper()
	id := xid.New().String()
	s.exec(t, "insert into orgs (id, display_name) values ($1, 'Another')", id)
	s.exec(t, "insert into projects (id, org_id, display_name) values ($1, $1, 'Theirs')", id)
	return id
}

func (s *store) createName(t *testing.T, project, name string) Endpoint {
	t.Helper()
	e, err := s.CreateName(t.Context(), s.of(t, project), s.customer, name)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return e
}

func TestCreateName(t *testing.T) {
	s := newNameStore(t)
	org := s.of(t, s.project).OrgID
	if got := s.row(t).Names; len(got) != 0 {
		t.Fatalf("a new project has the names %v", got)
	}
	data := s.createName(t, s.project, "https://Data.example.com/")
	want := Endpoint{ID: data.ID, Address: "data.example.com", Target: nameTarget(org, "data.example.com", namesDomain), CreateTime: data.CreateTime}
	if data != want || data.CreateTime.IsZero() {
		t.Errorf("created %+v, want %+v", data, want)
	}
	s.create(t, s.project, "data.example.com/data") // a proxy beside it
	stats := s.createName(t, s.project, "stats.example.com")
	if got, want := addresses(s.list(t, s.project)), []string{"data.example.com", "data.example.com/data", "stats.example.com"}; !slices.Equal(got, want) {
		t.Errorf("list = %v, want %v", got, want)
	}
	// An SDK's call finds both kinds in the project's row, each in its own place.
	if row := s.row(t); !slices.Equal(row.Names, []string{"data.example.com", "stats.example.com"}) || !slices.Equal(row.Proxies, []string{"data.example.com/data"}) {
		t.Errorf("the project has the names %v and the proxies %v", row.Names, row.Proxies)
	}
	if _, err := s.CreateName(t.Context(), s.of(t, s.project), s.customer, "data.example.com."); !errors.Is(err, ErrTaken) {
		t.Errorf("create again: %v, want ErrTaken", err)
	}
	// Another project of the org gets the same target, so its record is there already.
	if e := s.createName(t, s.other, "data.example.com"); e.Target != data.Target {
		t.Errorf("another project's target = %s, want %s", e.Target, data.Target)
	}

	for _, id := range []string{data.ID, stats.ID} {
		if err := s.Delete(t.Context(), s.project, id); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if row := s.row(t); len(row.Names) != 0 || len(row.Proxies) != 1 {
		t.Errorf("after the last delete, the project has the names %v and the proxies %v", row.Names, row.Proxies)
	}
}

func TestCreateNameRefuses(t *testing.T) {
	s := newNameStore(t)
	if _, err := s.CreateName(t.Context(), s.of(t, s.project), s.customer, "example.com"); !errors.Is(err, ErrName) {
		t.Errorf("a domain itself: %v, want ErrName", err)
	}
	s.create(t, s.project, "www.example.com/data") // proxies don't count
	for i := range MaxNames - 1 {
		s.createName(t, []string{s.project, s.other}[i%2], fmt.Sprintf("n%d.example.com", i))
	}
	s.createName(t, s.other, "n0.example.com") // the org has this one already, so it counts once
	s.createName(t, s.project, "last.example.com")
	for name, want := range map[string]error{"late.example.com": ErrNameLimit, "n0.example.com": ErrTaken} {
		if _, err := s.CreateName(t.Context(), s.of(t, s.project), s.customer, name); !errors.Is(err, want) {
			t.Errorf("create %s: %v, want %v", name, err, want)
		}
	}
	s.createName(t, s.project, "n1.example.com") // the other project has it, so this takes no room

	// Another org has room of its own, and so has this one once a project with names is gone.
	s.createName(t, s.anotherOrg(t), "n0.example.com")
	s.exec(t, "update projects set deletion_time = now() where id = $1", s.other)
	s.createName(t, s.project, "room.example.com")
}

// Two projects of an org can't both take its last room for a name.
func TestCreateNameWaitsForTheOrg(t *testing.T) {
	s := newNameStore(t)
	for i := range MaxNames - 1 {
		s.createName(t, s.project, fmt.Sprintf("n%d.example.com", i))
	}
	tx, err := s.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	write := dbwrite.New(tx)
	if err := write.LockNames(t.Context(), s.other); err != nil {
		t.Fatal(err)
	}
	if _, err := write.CreateEndpoint(t.Context(), dbwrite.CreateEndpointParams{
		ID: xid.New().String(), ProjectID: s.other, Kind: kindName, Address: "last.example.com", Target: "x." + namesDomain,
	}); err != nil {
		t.Fatal(err)
	}
	var (
		project = s.of(t, s.project)
		late    error
		done    = make(chan struct{})
	)
	go func() {
		defer close(done)
		_, late = s.CreateName(t.Context(), project, s.customer, "late.example.com")
	}()
	s.waitForLock(t, done)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if <-done; !errors.Is(late, ErrNameLimit) {
		t.Errorf("create: %v, want ErrNameLimit", late)
	}
}

// A server without the settings has no such names, whatever the table holds.
func TestCreateNameWithoutTheSettings(t *testing.T) {
	s := newStore(t)
	if s.RunsNames() {
		t.Error("a server without the settings runs names")
	}
	if _, err := s.CreateName(t.Context(), s.of(t, s.project), s.customer, "data.example.com"); !errors.Is(err, ErrNoNames) {
		t.Errorf("create: %v, want ErrNoNames", err)
	}
	if list := s.list(t, s.project); len(list) != 0 {
		t.Errorf("the project has %v", list)
	}
}

// An org has the names of its live projects, and no others.
func TestOrgHasNames(t *testing.T) {
	s := newNameStore(t)
	org := s.of(t, s.project).OrgID
	want := func(what string, want bool) {
		t.Helper()
		if got, err := s.OrgHasNames(t.Context(), org); err != nil || got != want {
			t.Errorf("%s: the org has names = %t, %v; want %t", what, got, err, want)
		}
	}
	s.create(t, s.project, "www.example.com/data")
	s.createName(t, s.anotherOrg(t), "data.example.com")
	want("with a proxy, beside another org's name", false)
	s.createName(t, s.other, "data.example.com")
	want("with a name", true)

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.OrgHasNames(gone, org); !errors.Is(err, context.Canceled) {
		t.Errorf("for a caller who is gone: %v, want context.Canceled", err)
	}

	runs := s.checker.names
	s.checker.names = nil
	want("on a server that runs none", false)
	s.checker.names = runs
	s.exec(t, "update projects set deletion_time = now() where id = $1", s.other)
	want("once its project is deleted", false)
}

func TestEventsCameByName(t *testing.T) {
	s := newNameStore(t)
	s.createName(t, s.project, "data.example.com")
	s.create(t, s.project, "data.example.com/data")
	s.EventsCame(t.Context(), s.row(t), "data.example.com", "")
	list := s.list(t, s.project)
	if list[0].State(time.Now()) != Working || list[0].Proxy != "" {
		t.Errorf("after an event, the name is %+v, want that it works", list[0])
	}
	if !list[1].EventTime.IsZero() {
		t.Errorf("the proxy beside it is %+v, want no event", list[1])
	}
}

// A name beside it says nothing about a proxy that nobody entered.
func TestUnlistedProxyBesideAName(t *testing.T) {
	s := newNameStore(t)
	s.createName(t, s.project, "data.example.com")
	s.UnlistedCame(t.Context(), s.project)
	list, unlisted, err := s.List(t.Context(), s.project)
	if err != nil || !unlisted || len(list) != 1 {
		t.Errorf("list = %v, %t, %v; want the name, and that events come through a proxy", list, unlisted, err)
	}
	s.create(t, s.project, "www.example.com/data")
	if _, unlisted, err := s.List(t.Context(), s.project); err != nil || unlisted {
		t.Errorf("unlisted = %t, %v, though the project has a proxy now", unlisted, err)
	}
}

// internet is what pug finds out there: the name server of example.com, Cloudflare, and the names, which answer once Cloudflare
// has them.
type internet struct {
	*store
	dns        *nameServer
	cloudflare *cloudflare
	site       *site
	calling    func() // runs while pug calls a name
}

func newInternet(t *testing.T) *internet {
	t.Helper()
	i := &internet{store: newStore(t), dns: (&nameServer{}).start(t), cloudflare: newCloudflare(t), calling: func() {}}
	i.site = newSite(t, func(w http.ResponseWriter, r *http.Request) {
		i.calling()
		if !i.cloudflare.answers(r.Host) {
			http.Error(w, "nobody is here", 522)
			return
		}
		r.URL.Path = "/data" + r.URL.Path // where pug's stand-in listens
		pug(t, "secret", false, "")(w, r)
	})
	resolver := (&nameServer{records: []string{"example.com NS ns1.example.net"}}).start(t)
	i.checker = i.site.checker(t)
	i.checker.names = &names{domain: namesDomain, records: lookAt(resolver, map[string]*nameServer{"ns1.example.net": i.dns}), zone: i.cloudflare.zone}
	return i
}

// later lets pass what it takes for pug to check a name and to ask Cloudflare about it again.
func (i *internet) later(t *testing.T) {
	t.Helper()
	i.exec(t, "update endpoints set check_time = null")
	i.exec(t, "update edge_names set next_ask_time = now()")
}

// check has pug check the endpoint some time after everything before.
func (i *internet) check(t *testing.T, e Endpoint) Endpoint {
	t.Helper()
	now, err := i.tryCheck(t, e)
	if err != nil {
		t.Fatalf("check %s: %v", e.Address, err)
	}
	return now
}

func (i *internet) tryCheck(t *testing.T, e Endpoint) (Endpoint, error) {
	t.Helper()
	i.later(t)
	var project string
	if err := i.pg.QueryRow(t.Context(), "select project_id from endpoints where id = $1", e.ID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	return i.Check(t.Context(), project, i.customer, e.ID)
}

// edge returns the names that pug may have set up, as "data.example.com for <target>", with ", deleted" if somebody deleted it.
func (i *internet) edge(t *testing.T) []string {
	t.Helper()
	rows, err := i.pg.Query(t.Context(), "select name || ' for ' || target || case when drop_time is null then '' else ', deleted' end from edge_names order by name")
	if err != nil {
		t.Fatal(err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestCheckName(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	right := theName + " CNAME " + e.Target
	for _, step := range []struct {
		name    string
		records []string
		status  string // what becomes of the name at Cloudflare before the check
		state   State
		problem Problem
		found   string
		methods string // what pug asks Cloudflare for
		edge    []string
	}{
		{"no record", nil, "", Waiting, ProblemNoRecord, "", "", nil},
		{"the record leads elsewhere", []string{theName + " CNAME shops.example.net"}, "", Waiting, ProblemOtherTarget, "shops.example.net", "", nil},
		// Behind Cloudflare's proxy pug can't see whose the name is, and has never seen it.
		{"proxied from the start", []string{theName + " A 104.16.1.1"}, "", Waiting, ProblemProxied, "", "", nil},
		{"the record is right", []string{right}, "", Securing, ProblemCertificate, "", "GET POST", []string{theName + " for " + e.Target}},
		{"Cloudflare is at it", []string{right}, "", Securing, ProblemCertificate, "", "GET", []string{theName + " for " + e.Target}},
		{"Cloudflare has it", []string{right}, "active", Ready, "", "", "", []string{theName + " for " + e.Target}},
		{"proxied now", []string{theName + " A 104.16.1.1"}, "", Ready, "", "", "", []string{theName + " for " + e.Target}},
		{"the record is gone", nil, "", Ready, ProblemNoRecord, "", "", []string{theName + " for " + e.Target}}, // it takes three checks to count
		// Cloudflare knows where the record leads even then. Asking it to look again helps only once the record is right.
		{"proxied, and Cloudflare gave up on it", []string{theName + " A 104.16.1.1"}, "moved", Ready, ProblemOtherTarget, "", "GET", []string{theName + " for " + e.Target}},
		{"Cloudflare gave up on it", []string{right}, "moved", Ready, ProblemCertificate, "", "GET PATCH", []string{theName + " for " + e.Target}},
	} {
		i.dns.has(step.records...)
		if step.status != "" {
			i.cloudflare.has(theName, step.status, "active")
		}
		got := i.check(t, e)
		methods, _ := i.cloudflare.took()
		if got.State(time.Now()) != step.state || got.Problem != step.problem || got.FoundTarget != step.found || methods != step.methods {
			t.Errorf("%s: state %d, problem %q, found %q after %q; want %d, %q, %q after %q",
				step.name, got.State(time.Now()), got.Problem, got.FoundTarget, methods, step.state, step.problem, step.found, step.methods)
		}
		if edge := i.edge(t); !slices.Equal(edge, step.edge) {
			t.Errorf("%s: the edge has %v, want %v", step.name, edge, step.edge)
		}
	}
}

// Two orgs can enter a name. Its record says whose it is, and the other one changes nothing about it.
func TestCheckNameOfAnotherOrg(t *testing.T) {
	i := newInternet(t)
	another := i.anotherOrg(t)
	ours, theirs := i.createName(t, i.project, theName), i.createName(t, another, theName)
	if ours.Target == theirs.Target {
		t.Fatal("two orgs have the same target for a name")
	}
	i.dns.has(theName + " CNAME " + ours.Target)
	i.check(t, ours)
	i.cloudflare.has(theName, "active", "active")
	i.cloudflare.took()

	got := i.check(t, theirs)
	if got.State(time.Now()) != Waiting || got.Problem != ProblemOtherTarget || got.FoundTarget != ours.Target {
		t.Errorf("their check: %+v, want that the record leads to ours", got)
	}
	// Nor does it help them that pug can't see the record.
	i.dns.has(theName + " A 104.16.1.1")
	if got := i.check(t, theirs); got.Problem != ProblemProxied {
		t.Errorf("their check of a proxied name: %q, want %q", got.Problem, ProblemProxied)
	}
	if got := i.check(t, ours); got.Problem != "" {
		t.Errorf("our check of a proxied name: %q, want none", got.Problem)
	}
	if err := i.Delete(t.Context(), another, theirs.ID); err != nil {
		t.Fatal(err)
	}
	if edge, want := i.edge(t), []string{theName + " for " + ours.Target}; !slices.Equal(edge, want) {
		t.Errorf("after they deleted theirs, the edge has %v, want %v", edge, want)
	}

	// The domain changes hands, and the record with it.
	theirs = i.createName(t, another, theName)
	i.dns.has(theName + " CNAME " + theirs.Target)
	if got := i.check(t, theirs); got.State(time.Now()) != Ready {
		t.Errorf("their check once the record is theirs: %+v, want that it works", got)
	}
	if err := i.Delete(t.Context(), i.project, ours.ID); err != nil {
		t.Fatal(err)
	}
	if edge, want := i.edge(t), []string{theName + " for " + theirs.Target}; !slices.Equal(edge, want) {
		t.Errorf("after we deleted ours, the edge has %v, want %v", edge, want)
	}
	if methods, _ := i.cloudflare.took(); methods != "" {
		t.Errorf("Cloudflare was asked to %s, want nothing", methods)
	}
}

// With the right record and a certificate, nobody but pug is at fault when a name doesn't lead there. Behind a Cloudflare proxy
// of the customer's own, that one may be. Either is so at once, also while pug can't ask Cloudflare again yet.
func TestCheckNameWhoseFaultItIs(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	i.dns.has(theName + " CNAME " + e.Target)
	i.check(t, e)
	i.cloudflare.has(theName, "active", "active")
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		hidden Problem
	}{
		{"nobody answers", with(522, ""), ProblemUnreachable},
		{"a firewall", with(403, ""), ProblemRefused},
		{"a route is missing", with(404, "404 page not found"), ProblemOtherAnswer},
		{"another pug", func(w http.ResponseWriter, r *http.Request) {
			r.URL.Path = "/data" + r.URL.Path
			pug(t, "another", false, "")(w, r)
		}, ProblemOtherPug},
	} {
		i.site.answers(tc.answer)
		for _, step := range []struct {
			hidden  bool   // behind a proxy of their own
			methods string // what pug asks Cloudflare for, and "" when it did so just before
		}{{false, "GET"}, {true, ""}, {true, "GET"}, {false, ""}} {
			record, want := theName+" CNAME "+e.Target, ProblemInternal
			if step.hidden {
				record, want = theName+" A 104.16.1.1", tc.hidden
			}
			i.dns.has(record)
			i.later(t)
			if step.methods == "" {
				i.exec(t, "update edge_names set next_ask_time = now() + interval '20 seconds'")
			}
			i.cloudflare.took()
			got, err := i.Check(t.Context(), i.project, i.customer, e.ID)
			if methods, _ := i.cloudflare.took(); got.Problem != want || err != nil || methods != step.methods {
				t.Errorf("%s, %+v: %q, %v after %q; want %q", tc.name, step, got.Problem, err, methods, want)
			}
		}
	}
}

// Pug promises its customers that it sets no cookies on their domain, and what is in front of pug might, also with an error.
func TestCheckNameReportsCookies(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	right, hidden := theName+" CNAME "+e.Target, theName+" A 104.16.1.1"
	i.dns.has(right)
	i.check(t, e)
	plain := *i.site.handler.Load()
	cookie, failing := sets("id=1", plain), sets("id=1", with(503, ""))
	for _, tc := range []struct {
		name, record, certificate string
		answer                    http.HandlerFunc
		problem                   Problem
		reported                  bool
	}{
		{"no cookie", right, "active", plain, "", false},
		{"a cookie", right, "active", cookie, "", true},
		{"a cookie, which may be the customer's own", hidden, "active", cookie, "", false},
		{"a cookie with an error", right, "active", failing, ProblemInternal, true},
		{"a cookie with an error, which may be the customer's own", hidden, "active", failing, ProblemUnreachable, false},
		// Until Cloudflare has the name, a page of its own answers.
		{"a cookie with an error that may be Cloudflare's", right, "pending_validation", failing, ProblemCertificate, false},
	} {
		logs := captureLogs(t)
		i.cloudflare.has(theName, "active", tc.certificate)
		i.site.answers(tc.answer)
		i.dns.has(tc.record)
		if got := i.check(t, e); got.Problem != tc.problem {
			t.Errorf("%s: %q, want %q", tc.name, got.Problem, tc.problem)
		}
		said, line := logs.String(), "endpoint "+e.ID+" sets a cookie, and pug promises that none does" // alerts look for these words
		if strings.Contains(said, "level=ERROR") != tc.reported || strings.Contains(said, line) != tc.reported {
			t.Errorf("%s: an error is logged: %t, want %t: %s", tc.name, !tc.reported, tc.reported, said)
		}
	}
}

// While Cloudflare fails, a check still says what pug finds out by itself, or what Cloudflare said before.
func TestCheckNameWithoutCloudflare(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	right, proxied := theName+" CNAME "+e.Target, theName+" A 104.16.1.1"
	i.check(t, e)
	for _, step := range []struct {
		name, record string
		fails        string // how Cloudflare answers, or "" for as it should
		status       string // of the name there, and of its certificate
		problem      Problem
	}{
		{"the record has only just been right", right, "500 1000", "", ProblemCertificate},
		{"Cloudflare still has trouble", right, "500 1000", "", ProblemCertificate},
		{"Cloudflare says more", right, "", "active pending_validation", ProblemCAA},
		{"Cloudflare has had enough", right, "429 10000", "", ProblemCAA},
		{"Cloudflare has trouble", right, "502 page", "", ProblemCAA},
		{"Cloudflare refuses the name", right, "", "blocked pending_validation", ProblemNameRefused},
		{"Cloudflare has trouble again", right, "502 page", "", ProblemNameRefused},
		{"it works, and nobody has to ask", right, "500 1000", "active active", ""},
		{"proxied, so the customer's own Cloudflare may be in the way", proxied, "500 1000", "active expired", ProblemUnreachable},
	} {
		i.dns.has(step.record)
		if status, certificate, ok := strings.Cut(step.status, " "); ok {
			i.cloudflare.has(theName, status, certificate, caaProblem)
		}
		i.cloudflare.refuses(map[string]string{"GET": step.fails})
		logs := captureLogs(t)
		if got := i.check(t, e); got.Problem != step.problem {
			t.Errorf("%s: %q, want %q", step.name, got.Problem, step.problem)
		}
		// Only whoever runs pug can do anything about it.
		if asked, _ := i.cloudflare.took(); strings.Contains(logs.String(), "it failed: HTTP "+strings.Split(step.fails, " ")[0]) != (asked != "" && step.fails != "") {
			t.Errorf("%s: asked Cloudflare to %q and logged %q", step.name, asked, logs)
		}
	}

	// A server whose settings are gone knows only what was last found.
	i.checker.names = nil
	calls := i.site.calls.Load()
	if got := i.check(t, e); got.Problem != ProblemUnreachable || got.ProblemCount != 1 {
		t.Errorf("without the settings: %q for the %d. time, want what was last found", got.Problem, got.ProblemCount)
	}
	if methods, _ := i.cloudflare.took(); methods != "" || i.site.calls.Load() != calls {
		t.Errorf("without the settings, Cloudflare was asked to %q, and the name was called %d times", methods, i.site.calls.Load()-calls)
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &logs
}

func TestDeleteName(t *testing.T) {
	i := newInternet(t)
	// setUp enters the name in a project, and Cloudflare has it.
	setUp := func(project string) Endpoint {
		t.Helper()
		e := i.createName(t, project, theName)
		i.dns.has(theName + " CNAME " + e.Target)
		i.check(t, e)
		i.cloudflare.has(theName, "active", "active")
		i.cloudflare.took()
		i.later(t)
		return e
	}
	remove := func(project string, e Endpoint) {
		t.Helper()
		if err := i.Delete(t.Context(), project, e.ID); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	want := func(what, methods string, names, edge []string) {
		t.Helper()
		gotMethods, gotNames := i.cloudflare.took()
		if gotEdge := i.edge(t); gotMethods != methods || !slices.Equal(gotNames, names) || !slices.Equal(gotEdge, edge) {
			t.Errorf("%s: after %q Cloudflare has %v and the edge %v; want %v and %v after %q", what, gotMethods, gotNames, gotEdge, names, edge, methods)
		}
	}

	e := i.createName(t, i.project, theName)
	remove(i.project, e)
	want("a name whose record never led here", "", nil, nil)

	remove(i.project, setUp(i.project))
	want("the only one", "GET DELETE", nil, nil)

	kept := []string{theName}
	edge, deleted := []string{theName + " for " + e.Target}, []string{theName + " for " + e.Target + ", deleted"}
	first, second := setUp(i.project), setUp(i.other)
	remove(i.project, first)
	want("another project has it", "", kept, deleted)
	i.check(t, second)
	want("another project still has it", "", kept, edge)
	remove(i.other, second)
	want("the last one", "GET DELETE", nil, nil)
	i.createName(t, i.anotherOrg(t), theName)
	remove(i.project, setUp(i.project))
	want("another org only entered it", "GET DELETE", nil, nil)

	// The endpoint is gone at once, whatever Cloudflare says, and pug doesn't forget the name.
	first = setUp(i.project)
	i.cloudflare.refuses(map[string]string{"DELETE": "500 1000"})
	remove(i.project, first)
	want("Cloudflare fails", "GET DELETE", kept, deleted)
	if list := i.list(t, i.project); len(list) != 0 {
		t.Errorf("the project still has %v", list)
	}
	// Whoever takes the name again in the meantime keeps it.
	i.cloudflare.refuses(nil)
	second = i.createName(t, i.other, theName)
	i.check(t, second)
	want("taken again", "", kept, edge)
	remove(i.other, second)
	want("deleted again", "GET DELETE", nil, nil)

	i.createName(t, i.other, theName)
	first = setUp(i.project)
	i.exec(t, "update projects set deletion_time = now() where id = $1", i.other)
	remove(i.project, first)
	want("a deleted project has it", "GET DELETE", nil, nil)

	// A mistake that empties the list must not take down every customer's name.
	setUp(i.project)
	i.exec(t, "delete from endpoints")
	if dropped, err := i.checker.dropName(t.Context(), i.pg, theName); dropped || err != nil {
		t.Errorf("drop a name that nobody deleted = %t, %v; want nothing done", dropped, err)
	}
	want("nobody deleted it", "", kept, edge)

	// A server whose settings are gone leaves it to one that has them.
	first = setUp(i.project)
	on := i.checker.names
	i.checker.names = nil
	remove(i.project, first)
	i.checker.names = on
	want("without the settings", "", kept, deleted)
}

// Each of two projects that delete a name at once could see the other's, and leave the name to it.
func TestDeleteNameInTwoProjects(t *testing.T) {
	i := newInternet(t)
	for range 5 {
		first, second := i.createName(t, i.project, theName), i.createName(t, i.other, theName)
		i.dns.has(theName + " CNAME " + first.Target)
		i.check(t, first)
		i.later(t)
		var wg sync.WaitGroup
		for project, e := range map[string]Endpoint{i.project: first, i.other: second} {
			wg.Go(func() {
				if err := i.Delete(t.Context(), project, e.ID); err != nil {
					t.Errorf("delete: %v", err)
				}
			})
		}
		wg.Wait()
		if _, names := i.cloudflare.took(); len(names) != 0 || len(i.edge(t)) != 0 {
			t.Fatalf("Cloudflare has %v and the edge %v, want nothing", names, i.edge(t))
		}
	}
}

// Somebody deletes a name, or its whole project, while a check of it runs. Cloudflare must not get the name once nobody will
// delete it there.
func TestDeleteNameDuringItsLook(t *testing.T) {
	for what, remove := range map[string]func(*testing.T, *internet, pgx.Tx, Endpoint) error{
		"the name": func(t *testing.T, _ *internet, tx pgx.Tx, e Endpoint) error {
			_, err := tx.Exec(t.Context(), "delete from endpoints where id = $1", e.ID)
			return err
		},
		"its project": func(t *testing.T, i *internet, tx pgx.Tx, _ Endpoint) error { // as projects.Service does
			w, p := dbwrite.New(tx), i.of(t, i.project)
			_, err := w.GetProjectByIDForUpdate(t.Context(), dbwrite.GetProjectByIDForUpdateParams{OrgID: p.OrgID, ID: p.ID})
			return errors.Join(err, w.MarkEdgeNamesByProjectID(t.Context(), p.ID), w.HideProject(t.Context(), p.ID))
		},
	} {
		t.Run(what, func(t *testing.T) {
			i := newInternet(t)
			e := i.createName(t, i.project, theName)
			i.dns.has(theName + " CNAME " + e.Target)
			tx, err := i.pg.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(t.Context()) }()
			// The delete begins while pug looks at the record, and ends only after pug has seen it.
			deleting, checked := make(chan struct{}), make(chan struct{})
			i.dns.does(sync.OnceFunc(func() {
				defer close(deleting)
				if err := remove(t, i, tx, e); err != nil {
					t.Errorf("delete: %v", err)
				}
			}))
			go func() {
				defer close(checked)
				if _, err := i.Check(t.Context(), i.project, i.customer, e.ID); err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("check: %v", err)
				}
			}()
			<-deleting
			i.waitForLock(t, checked)
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			<-checked
			if methods, names := i.cloudflare.took(); methods != "" || len(names) != 0 || len(i.edge(t)) != 0 {
				t.Errorf("after %q Cloudflare has %v and the edge %v, want no call and nothing", methods, names, i.edge(t))
			}
		})
	}
}

func TestDeleteNameDuringItsCall(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	i.dns.has(theName + " CNAME " + e.Target)
	i.calling = func() {
		if err := i.Delete(t.Context(), i.project, e.ID); err != nil {
			t.Errorf("delete: %v", err)
		}
	}
	if _, err := i.Check(t.Context(), i.project, i.customer, e.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("check: %v, want ErrNotFound", err)
	}
	if methods, names := i.cloudflare.took(); methods != "GET" || len(names) != 0 || len(i.edge(t)) != 0 {
		t.Errorf("after %q Cloudflare has %v and the edge %v, want nothing after the delete's GET", methods, names, i.edge(t))
	}
}

// The delete doesn't wait while Cloudflare sets the name up. It might not find the name there yet, so that comes later.
func TestDeleteNameWhileItIsSetUp(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	i.dns.has(theName + " CNAME " + e.Target)
	i.cloudflare.before(http.MethodPost, func() {
		if err := i.Delete(t.Context(), i.project, e.ID); err != nil {
			t.Errorf("delete: %v", err)
		}
	})
	if _, err := i.Check(t.Context(), i.project, i.customer, e.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("check: %v, want ErrNotFound", err)
	}
	methods, names := i.cloudflare.took()
	if edge, want := i.edge(t), []string{theName + " for " + e.Target + ", deleted"}; methods != "GET POST" || !slices.Equal(names, []string{theName}) || !slices.Equal(edge, want) {
		t.Errorf("after %q Cloudflare has %v and the edge %v, want the name and %v after GET POST", methods, names, edge, want)
	}
	i.later(t)
	if dropped, err := i.checker.dropName(t.Context(), i.pg, theName); !dropped || err != nil {
		t.Errorf("dropName = %t, %v; want true", dropped, err)
	}
	if methods, names := i.cloudflare.took(); methods != "GET DELETE" || len(names) != 0 || len(i.edge(t)) != 0 {
		t.Errorf("later, after %q, Cloudflare has %v and the edge %v, want nothing after GET DELETE", methods, names, i.edge(t))
	}
}

// Two projects have the name, and only one of them has to ask for it.
func TestCheckNameWhileItIsSetUp(t *testing.T) {
	i := newInternet(t)
	first, second := i.createName(t, i.project, theName), i.createName(t, i.other, theName)
	i.dns.has(theName + " CNAME " + first.Target)
	i.cloudflare.before(http.MethodPost, func() {
		if got, err := i.Check(t.Context(), i.other, i.customer, second.ID); got.Problem != ProblemCertificate || err != nil {
			t.Errorf("the second check found %q, %v; want %q", got.Problem, err, ProblemCertificate)
		}
	})
	if got, err := i.Check(t.Context(), i.project, i.customer, first.ID); got.Problem != ProblemCertificate || err != nil {
		t.Errorf("the first check found %q, %v; want %q", got.Problem, err, ProblemCertificate)
	}
	if methods, _ := i.cloudflare.took(); methods != "GET POST" {
		t.Errorf("Cloudflare was asked to %s, want GET POST, once", methods)
	}
}

// Another project enters the name while Cloudflare deletes it. Its check mustn't find working what is gone a moment later.
func TestCheckNameWhileItIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		proxied bool    // since the name worked, so that pug can't see its record any more
		problem Problem // what a check finds, both meanwhile and afterwards
		methods string  // what the one afterwards asks Cloudflare for
		names   []string
	}{
		{"its record is there to see", false, ProblemCertificate, "GET POST", []string{theName}},
		{"its record is proxied", true, ProblemProxied, "", nil}, // nobody can see that it still leads here
	} {
		i := newInternet(t)
		old, other := i.createName(t, i.project, theName), i.of(t, i.other)
		i.dns.has(theName + " CNAME " + old.Target)
		i.check(t, old)
		i.cloudflare.has(theName, "active", "active")
		if tc.proxied {
			i.dns.has(theName + " A 104.16.1.1")
		}
		i.later(t)
		calls := i.site.calls.Load()
		var again Endpoint
		i.cloudflare.before(http.MethodDelete, func() {
			var err error
			if again, err = i.CreateName(t.Context(), other, i.customer, theName); err != nil {
				t.Errorf("%s: enter the name again: %v", tc.name, err)
			}
			if got, err := i.Check(t.Context(), i.other, i.customer, again.ID); got.Problem != tc.problem || err != nil {
				t.Errorf("%s: a check meanwhile found %q, %v; want %q", tc.name, got.Problem, err, tc.problem)
			}
		})
		if err := i.Delete(t.Context(), i.project, old.ID); err != nil {
			t.Fatal(err)
		}
		if _, names := i.cloudflare.took(); len(names) != 0 || len(i.edge(t)) != 0 || i.site.calls.Load() != calls {
			t.Errorf("%s: Cloudflare has %v and the edge %v, and the name was called %d times, want none of it", tc.name, names, i.edge(t), i.site.calls.Load()-calls)
		}
		if got := i.check(t, again); got.Problem != tc.problem {
			t.Errorf("%s: the next check found %q, want %q, since Cloudflare has to begin anew", tc.name, got.Problem, tc.problem)
		}
		methods, names := i.cloudflare.took()
		if edge := i.edge(t); methods != tc.methods || !slices.Equal(names, tc.names) || len(edge) != len(tc.names) {
			t.Errorf("%s: after %q Cloudflare has %v and the edge %v, want %v in both after %q", tc.name, methods, names, edge, tc.names, tc.methods)
		}
	}
}

// The customer's own Cloudflare may refuse pug's calls for days and let every visitor through. When the record then goes, that
// is a failure of its own. To one that had stopped the name before, it only adds.
func TestCheckNameWhoseRecordGoes(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name string
		// What pug knows about the name, which worked three days ago: its problem, for how long, how often found, and when the
		// last event came.
		before    Problem
		lasts     time.Duration
		count     int
		event     time.Duration
		record    string
		problem   Problem
		wantLasts time.Duration
		wantCount int
		state     State
	}{
		{"nothing was wrong", "", 0, 0, 0, "", ProblemNoRecord, 0, 1, Working},
		{"the calls failed for two days, and events came", ProblemRefused, 2 * day, 500, 0, "", ProblemNoRecord, 0, 1, Working},
		{"ten minutes later, and events still come", ProblemNoRecord, 10 * time.Minute, 2, 0, "", ProblemNoRecord, 10 * time.Minute, 3, Broken},
		{"the calls have just begun to fail, and no event came since", ProblemUnreachable, 10 * time.Minute, 2, time.Hour, "", ProblemNoRecord, 10 * time.Minute, 3, Broken},
		{"it stopped two days ago, and the last visitors are gone", ProblemUnreachable, 2 * day, 500, 47 * time.Hour, "", ProblemNoRecord, 2 * day, 501, Broken},
		{"the record stays, and only the calls go on failing", ProblemCertificate, 2 * day, 500, 0, theName + " CNAME " + e.Target, ProblemCertificate, 2 * day, 501, Working},
	} {
		i.exec(t, `update endpoints set answer_time = now() - interval '3 days', event_time = now() - make_interval(secs => $1), problem = $2,
			problem_time = case when $2 <> '' then now() - make_interval(secs => $3) end, problem_count = $4`, tc.event.Seconds(), string(tc.before), tc.lasts.Seconds(), tc.count)
		i.dns.has(tc.record)
		got := i.check(t, e)
		lasts, state := time.Since(got.ProblemTime).Round(time.Minute), got.State(time.Now())
		if got.Problem != tc.problem || lasts != tc.wantLasts || got.ProblemCount != tc.wantCount || state != tc.state {
			t.Errorf("%s: %q for %s, found %d times, state %d; want %q for %s, %d times, state %d",
				tc.name, got.Problem, lasts, got.ProblemCount, state, tc.problem, tc.wantLasts, tc.wantCount, tc.state)
		}
	}
}

// Cloudflare took very long to delete the name, and by then somebody may have had it set up again. Pug mustn't forget it.
func TestDeleteNameTakesTooLong(t *testing.T) {
	for name, meanwhile := range map[string]string{
		"a project has it again":     "update edge_names set drop_time = null",
		"Cloudflare was asked again": "update edge_names set next_ask_time = now() + interval '1 second'",
	} {
		i := newInternet(t)
		e := i.createName(t, i.project, theName)
		i.dns.has(theName + " CNAME " + e.Target)
		i.check(t, e)
		i.later(t)
		i.cloudflare.before(http.MethodDelete, func() {
			if _, err := i.pg.Exec(t.Context(), meanwhile); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
		if err := i.Delete(t.Context(), i.project, e.ID); err != nil {
			t.Fatal(err)
		}
		if edge := i.edge(t); len(edge) != 1 {
			t.Errorf("%s: the edge has %v, want the name", name, edge)
		}
	}
}

// However long Cloudflare takes, nobody may hold a connection to the database meanwhile: a server has only a few, and every
// write of it needs one, a sign-in too.
func TestNamesWhileCloudflareIsSlow(t *testing.T) {
	i := newInternet(t)
	var (
		records []string
		names   []Endpoint
	)
	for n := range min(MaxNames, int(i.pg.Config().MaxConns)) {
		e := i.createName(t, i.project, fmt.Sprintf("data%d.example.com", n))
		names, records = append(names, e), append(records, e.Address+" CNAME "+e.Target)
	}
	i.dns.has(records...)
	for _, step := range []struct {
		name string
		do   func(Endpoint) error
	}{
		{"checks", func(e Endpoint) error { _, err := i.Check(t.Context(), i.project, i.customer, e.ID); return err }},
		{"deletes", func(e Endpoint) error { return i.Delete(t.Context(), i.project, e.ID) }},
	} {
		var all sync.WaitGroup
		asked, goOn := make(chan struct{}, len(names)), make(chan struct{})
		i.cloudflare.before(http.MethodGet, func() { asked <- struct{}{}; <-goOn })
		for _, e := range names {
			all.Go(func() {
				if err := step.do(e); err != nil {
					t.Errorf("%s of %s: %v", step.name, e.Address, err)
				}
			})
		}
		for n := range names {
			select {
			case <-asked:
			case <-time.After(10 * time.Second):
				close(goOn)
				t.Fatalf("only %d of %d %s have asked Cloudflare", n, len(names), step.name)
			}
		}
		if held := i.pg.Stat().AcquiredConns(); held != 0 {
			t.Errorf("%d %s hold %d of %d connections while Cloudflare answers, want none", len(names), step.name, held, i.pg.Config().MaxConns)
		}
		close(goOn)
		all.Wait()
		i.later(t)
	}
	if _, left := i.cloudflare.took(); len(left) != 0 || len(i.edge(t)) != 0 {
		t.Errorf("Cloudflare has %v and the edge %v, want nothing", left, i.edge(t))
	}
}

// Cloudflare takes 1,200 calls in five minutes, for all names together, and then none for five minutes.
func TestNameAsksCloudflareSeldom(t *testing.T) {
	i := newInternet(t)
	e := i.createName(t, i.project, theName)
	i.dns.has(theName + " CNAME " + e.Target)
	want := func(what, methods string) {
		t.Helper()
		i.exec(t, "update endpoints set check_time = null")
		if got, err := i.Check(t.Context(), i.project, i.customer, e.ID); got.Problem != ProblemCertificate || err != nil {
			t.Errorf("%s: %q, %v; want %q", what, got.Problem, err, ProblemCertificate)
		}
		if asked, _ := i.cloudflare.took(); asked != methods {
			t.Errorf("%s: Cloudflare was asked to %q, want %q", what, asked, methods)
		}
	}
	pass := func(seconds int) {
		t.Helper()
		i.exec(t, "update edge_names set next_ask_time = next_ask_time - make_interval(secs => $1)", seconds)
	}
	want("the first check", "GET POST")
	want("another one right after it", "")
	pass(15)
	want("one 15 seconds after the first", "")
	pass(15)
	i.cloudflare.refuses(map[string]string{"GET": "429 10000"})
	want("one 30 seconds after the first", "GET")
	want("one right after Cloudflare refused", "")
	i.cloudflare.refuses(nil)

	// Nor does a delete ask, or somebody could have Cloudflare asked again and again by entering and deleting a name.
	if err := i.Delete(t.Context(), i.project, e.ID); err != nil {
		t.Fatal(err)
	}
	if methods, names := i.cloudflare.took(); methods != "" || !slices.Equal(names, []string{theName}) || !slices.Equal(i.edge(t), []string{theName + " for " + e.Target + ", deleted"}) {
		t.Errorf("after %q Cloudflare has %v and the edge %v, want the name, and that it is deleted", methods, names, i.edge(t))
	}
	e = i.createName(t, i.project, theName)
	want("one of the same name, entered again", "")
	pass(30)
	want("one 30 seconds later", "GET")
}

// waitForLock returns once somebody waits for a lock in the database, or once done closes.
func (s *store) waitForLock(t *testing.T, done <-chan struct{}) {
	t.Helper()
	for range 1000 {
		var n int
		if err := s.pg.QueryRow(t.Context(), "select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		select {
		case <-done:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("nobody waits for a lock")
}
