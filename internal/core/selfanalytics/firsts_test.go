package selfanalytics

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/auth/oauth"
	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/core/insights"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// stored returns the events that wait in the outbox, by their keys. All of them have to be of this kind.
func (f *fixture) stored(kind string) map[string]*eventsv1.Event {
	f.t.Helper()
	rows, err := dbread.New(f.pg).ListUnsentSelfAnalyticsEvents(f.t.Context(), dbread.ListUnsentSelfAnalyticsEventsParams{ProjectID: f.project, PageSize: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	events := map[string]*eventsv1.Event{}
	for _, row := range rows {
		e := &eventsv1.Event{}
		if err := protojson.Unmarshal(row.Event, e); err != nil {
			f.t.Fatal(err)
		}
		if row.Kind != kind || e.GetKind() != kind {
			f.t.Errorf("got a %s event %v, want only %s", row.Kind, e, kind)
		}
		events[row.Key] = e
	}
	return events
}

// check compares who an event is told of, its time and all its properties.
func check(t *testing.T, what string, e *eventsv1.Event, customer string, at time.Time, want props) {
	t.Helper()
	if e == nil {
		t.Errorf("%s: no event", what)
		return
	}
	if e.GetDistinctId() != customer || !e.GetOccurTime().AsTime().Equal(at) {
		t.Errorf("%s: told of %s at %s, want %s at %s", what, e.GetDistinctId(), e.GetOccurTime().AsTime(), customer, at)
	}
	got := e.GetCustomProperties()
	if len(got) != len(want) {
		t.Errorf("%s: properties %v, want %v", what, got, want)
	}
	for name, value := range want {
		if !proto.Equal(got[name], value) {
			t.Errorf("%s: %s is %v, want %v", what, name, got[name], value)
		}
	}
}

// links keeps the tokens of the sign-in links that were mailed.
type links []string

func (l *links) Publish(_ context.Context, _ string, data []byte) error {
	var job emailworkerv1.EmailJob
	if err := proto.Unmarshal(data, &job); err != nil {
		return err
	}
	*l = append(*l, job.GetMagicLink().GetToken())
	return nil
}

// These sign up as people do, so a sign-in that stores an account in another way fails here.
func TestSignups(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	var mailed links
	auth, err := coreauth.NewServiceForTest(ctx, f.pg, f.pg, []byte("a key for tests"), &mailed)
	if err != nil {
		t.Fatal(err)
	}
	orgs := coreorgs.NewService(f.pg, f.pg, nil)
	byLink := func(token string) {
		t.Helper()
		if _, err := auth.CompleteMagicLink(ctx, token, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	byProvider := func(provider, email, provenDomain string) {
		t.Helper()
		identity, err := oauth.NewVerifiedIdentity(oauth.ProviderName(provider), oauth.Claims{Subject: email, Email: email, EmailVerified: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := oauth.WithIdentityTx(ctx, f.pg, identity, func(ctx context.Context, r *dbread.Queries, w *dbwrite.Queries, id string, isNew bool) error {
			_, err := coreauth.FinishSignup(ctx, r, w, coreauth.Signup{CustomerID: id, CreatedNew: isNew, ProvenDomain: provenDomain})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// account returns the id of whoever signed up with email, when, and the organization they were in first.
	account := func(email string) (id string, at time.Time, org string) {
		t.Helper()
		if err := f.pg.QueryRow(ctx, `select c.id, c.create_time, m.org_id from customers c join org_members m on m.customer_id = c.id
			where c.email = $1 order by m.create_time limit 1`, email).Scan(&id, &at, &org); err != nil {
			t.Fatal(err)
		}
		return id, at, org
	}

	if err := auth.RequestMagicLink(ctx, "ada@example.com", "en"); err != nil || len(mailed) != 1 {
		t.Fatalf("no link was mailed: %v", err)
	}
	byLink(mailed[0])
	ada, adaAt, acme := account("ada@example.com")
	invite, err := orgs.InviteMemberWithRole(ctx, acme, ada, "bo@example.com", coreorgs.RoleMember, "en")
	if err != nil {
		t.Fatal(err)
	}
	byLink(invite.RawToken)
	byProvider("google", "cy@example.com", "")
	if _, err := orgs.VerifyDomainByOperator(ctx, acme, "corp.example"); err != nil {
		t.Fatal(err)
	}
	f.exec("update orgs set auto_join_role = 'ORG_ROLE_MEMBER' where id = $1", acme)
	byProvider(string(oauth.ConnectionProviderName("c1")), "di@corp.example", "corp.example")
	byProvider("google", coreauth.DemoUserEmail, "")
	alone := f.newCustomer("alone@example.com", day(2))
	f.join(acme, alone, member, time.Now()) // later on, which says nothing about the sign-up

	bo, boAt, _ := account("bo@example.com")
	cy, cyAt, cyOrg := account("cy@example.com")
	di, diAt, _ := account("di@corp.example")
	byProvider("github", "cy@example.com", "")

	s := f.service()
	if err := s.signups(ctx); err != nil {
		t.Fatal(err)
	}
	got := f.stored("signup")
	if len(got) != 5 {
		t.Errorf("%d sign-ups, want 5: %v", len(got), got)
	}
	check(t, "by email", got[ada], ada, adaAt, props{"method": text("email"), "workspaceId": text(acme)})
	check(t, "invited", got[bo], bo, boAt, props{"method": text("email"), "workspaceId": text(acme), "joinedBy": text("invite")})
	check(t, "with Google", got[cy], cy, cyAt, props{"method": text("google"), "workspaceId": text(cyOrg)})
	check(t, "through their company", got[di], di, diAt, props{"method": text("sso"), "workspaceId": text(acme), "joinedBy": text("domain")})
	check(t, "without an organization", got[alone], alone, day(2), props{"method": text("email")})
}

// watched keeps what ClickHouse was asked with, and calls before for each query, if there is one. It fails for the project named broken.
type watched struct {
	reader
	args   []any
	before func(ctx context.Context, projectID string)
	broken string
}

var errBroken = errors.New("broken")

func (w *watched) EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error {
	w.args = append(w.args, args...)
	if w.before != nil {
		w.before(ctx, projectID)
	}
	if w.broken != "" && w.broken == projectID {
		return errBroken
	}
	return w.reader.EachRow(ctx, what, projectID, sql, args, scan)
}

func TestFirstEvents(t *testing.T) {
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t).Conn
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	org, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(demoOrg, demo, admin, day(1))
	dee, dees := f.newCustomer("dee@example.com", day(1)), f.newOrg(day(1))
	f.join(dees, dee, admin, day(1))
	f.optOut(dee)
	web, old, odd, silent, gone, demoProject, deesProject := f.newProject(org, day(1)), f.newProject(org, day(1)), f.newProject(org, day(1)),
		f.newProject(org, day(1)), f.newProject(org, day(1)), f.newProject(demoOrg, day(1)), f.newProject(dees, day(1))
	f.exec("update projects set deletion_time = now() where id = $1", gone)

	event := func(project, lib string, occurred, arrived time.Time) testutil.Event {
		return testutil.Event{
			EventID: uuid.NewString(), ProjectID: project, DistinctID: "visitor", Kind: "page_view", SessionID: uuid.NewString(),
			Auto: map[string]string{"$lib": lib}, OccurTime: occurred, InsertTime: arrived,
		}
	}
	first := day(4).Add(9*time.Hour + 123*time.Millisecond)
	sameTime := event(web, "sdk-ios", first.Add(-time.Second), first.Add(time.Millisecond))
	sameTime.Kind = "a" // so that ClickHouse comes to it before the first one
	testutil.InsertEvents(t.Context(), t, ch,
		event(web, "sdk-node", day(1).AddDate(-1, 0, 0), day(5)), // an old event that arrived later
		event(web, "sdk-browser", first.Add(-time.Second), first),
		sameTime,
		event(old, "pug-node", day(6), day(6)),
		event(odd, "made up", day(7), day(7)),
		event(gone, "sdk-go", day(3), day(3)),
		event(demoProject, "sdk-browser", day(3), day(3)),
		event(deesProject, "sdk-browser", day(3), day(3)),
	)

	s, asked := f.service(), &watched{reader: insights.NewExecutor(ch), broken: old}
	s.ch = asked
	if err := s.firstEvents(t.Context()); !errors.Is(err, errBroken) {
		t.Errorf("one project can't be read, and the pass says %v", err)
	}
	if got := f.stored("first_event_received"); len(got) != 2 {
		t.Errorf("got %v, want those of the two projects that can be read", got)
	}
	asked.broken = ""
	if err := s.firstEvents(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := f.stored("first_event_received")
	if len(got) != 3 {
		t.Errorf("%d projects have a first event, want 3: %v", len(got), got)
	}
	check(t, "web", got[web], ada, first, props{"sdk": text("sdk-browser"), "projectId": text(web), "workspaceId": text(org)})
	check(t, "an SDK's old name", got[old], ada, day(6), props{"sdk": text("sdk-node"), "projectId": text(old), "workspaceId": text(org)})
	check(t, "no SDK of ours", got[odd], ada, day(7), props{"projectId": text(odd), "workspaceId": text(org)})
	if slices.Contains(asked.args, any(demoProject)) {
		t.Error("the demo's events were read, and would be on every pass")
	}

	asked.args = nil
	f.optIn(dee)
	testutil.InsertEvents(t.Context(), t, ch, event(silent, "sdk-go", day(8), day(8)), event(web, "sdk-go", day(2), day(2)))
	if err := s.firstEvents(t.Context()); err != nil {
		t.Fatal(err)
	}
	got = f.stored("first_event_received")
	check(t, "a first event on a later pass", got[silent], ada, day(8), props{"sdk": text("sdk-go"), "projectId": text(silent), "workspaceId": text(org)})
	if e := got[deesProject]; e != nil {
		t.Errorf("Dee opted out when the first event came, and now it is told: %v", e)
	}
	check(t, "web, told already", got[web], ada, first, props{"sdk": text("sdk-browser"), "projectId": text(web), "workspaceId": text(org)})
	if slices.Contains(asked.args, any(web)) {
		t.Error("a project that has its first event was read again")
	}
}

// A pass whose time is up keeps what it has found, and the next one goes on from there.
func TestFirstEventsCutOff(t *testing.T) {
	f := newFixture(t)
	ch := testutil.SetupClickHouse(t).Conn
	ada, org := f.newCustomer("ada@example.com", day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	for range 3 {
		testutil.InsertEvents(t.Context(), t, ch, testutil.Event{
			EventID: uuid.NewString(), ProjectID: f.newProject(org, day(1)), DistinctID: "visitor", Kind: "page_view",
			SessionID: uuid.NewString(), OccurTime: day(2), InsertTime: day(2),
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, lookups := f.service(), 0
	s.ch = &watched{reader: insights.NewExecutor(ch), before: func(ctx context.Context, projectID string) {
		if projectID == "" {
			return
		}
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > 5*time.Second {
			t.Error("one project's lookup may take longer than 5 seconds")
		}
		if lookups++; lookups == 2 {
			cancel()
		}
	}}
	if err := s.firstEvents(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("the pass was cut off, and it says %v", err)
	}
	if got := f.stored("first_event_received"); len(got) != 1 || lookups != 2 {
		t.Errorf("%d events are stored after %d lookups, want the first one's, and no lookup once the time is up", len(got), lookups)
	}
	if err := s.firstEvents(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.stored("first_event_received"); len(got) != 3 {
		t.Errorf("%d events are stored after the next pass, want 3", len(got))
	}
}

func TestFirstInsights(t *testing.T) {
	f := newFixture(t)
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	org, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(demoOrg, demo, admin, day(1))
	board := func(project string) string {
		id := newID()
		f.exec("insert into dashboards (id, project_id, display_name) values ($1, $2, 'Board')", id, project)
		return id
	}
	charts := func(board string, n int, at time.Time) {
		for range n {
			f.exec("insert into dashboard_tiles (id, dashboard_id, kind, insight_query, create_time) values ($1, $2, 1, '{}', $3)", newID(), board, at)
		}
	}
	note := func(board string, at time.Time) {
		f.exec("insert into dashboard_tiles (id, dashboard_id, kind, markdown_body, create_time) values ($1, $2, 2, 'Hi', $3)", newID(), board, at)
	}
	template, one, words, empty, gone, demoProject := f.newProject(org, day(1)), f.newProject(org, day(1)), f.newProject(org, day(1)),
		f.newProject(org, day(1)), f.newProject(org, day(1)), f.newProject(demoOrg, day(1))
	f.exec("update projects set deletion_time = now() where id = $1", gone)
	from, later := board(template), board(template)
	note(from, day(2))
	charts(from, 7, day(3))
	charts(from, 1, day(4))
	charts(later, 2, day(5))
	charts(board(one), 1, day(6))
	note(board(words), day(2))
	board(empty)
	charts(board(gone), 1, day(2))
	charts(board(demoProject), 1, day(2))

	// A text that becomes a chart is as new as the chart saved with it, and stays so when somebody edits it.
	turned := f.newProject(org, day(1))
	rewritten := board(turned)
	note(rewritten, day(2))
	dashboards := coredashboards.NewService(f.pg, f.pg)
	before, err := dashboards.GetDashboard(t.Context(), turned, rewritten)
	if err != nil {
		t.Fatal(err)
	}
	chart := func(id, description string) coredashboards.UpsertTileInput {
		return coredashboards.UpsertTileInput{ID: id, Payload: coredashboards.TilePayload{
			Description: description, Content: coredashboards.InsightTile{Spec: &insightsv1.InsightQuerySpec{}},
		}}
	}
	saved, err := dashboards.UpsertDashboard(t.Context(), turned, rewritten, coredashboards.UpsertDashboardInput{
		DisplayName: "Board", Tiles: []coredashboards.UpsertTileInput{chart(before.Tiles[0].ID, ""), chart("", "")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dashboards.UpsertDashboard(t.Context(), turned, rewritten, coredashboards.UpsertDashboardInput{
		DisplayName: "Board", Tiles: []coredashboards.UpsertTileInput{chart(saved.Tiles[0].ID, "edited"), chart(saved.Tiles[1].ID, "")},
	}); err != nil {
		t.Fatal(err)
	}

	s := f.service()
	for range 2 {
		if err := s.firstInsights(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := f.stored("first_insight_created")
	if len(got) != 3 {
		t.Errorf("%d projects have a first chart, want 3: %v", len(got), got)
	}
	check(t, "a text that became a chart", got[turned], ada, saved.Tiles[1].CreateTime.Time, props{"chartCount": number(2), "projectId": text(turned), "workspaceId": text(org)})
	check(t, "a template", got[template], ada, day(3), props{"chartCount": number(7), "projectId": text(template), "workspaceId": text(org)})
	check(t, "one chart", got[one], ada, day(6), props{"chartCount": number(1), "projectId": text(one), "workspaceId": text(org)})
}

func TestEachPage(t *testing.T) {
	all := []string{"a", "b", "c", "d", "e"}
	var pages [][]string
	list := func(after string) ([]string, error) {
		if after == "e" {
			return nil, errors.New("no more")
		}
		rest := slices.DeleteFunc(slices.Clone(all), func(s string) bool { return s <= after })
		return rest[:min(2, len(rest))], nil
	}
	err := eachPage(t.Context(), "letters", list, func(s string) string { return s }, func(page []string) error {
		pages = append(pages, page)
		if page[0] == "a" {
			return errBroken
		}
		return nil
	})
	if !slices.EqualFunc(pages, [][]string{{"a", "b"}, {"c", "d"}, {"e"}}, slices.Equal) {
		t.Errorf("pages = %v, want also those after the one that failed", pages)
	}
	if !errors.Is(err, errBroken) || !strings.Contains(err.Error(), "list letters: no more") {
		t.Errorf("err = %v, want the failed page and the failed list", err)
	}
}
