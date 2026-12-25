package alerts

import (
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/testutil"
)

const (
	admin  = "ORG_ROLE_ADMIN"
	member = "ORG_ROLE_MEMBER"
	viewer = "ORG_ROLE_VIEWER"
)

type fixture struct {
	pg           *pgxpool.Pool
	svc          *Service
	org, project string
}

// newFixture seeds an org with one live project, Acme Web, and nobody in it.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	f := &fixture{pg: testutil.SetupPostgres(t).PgW}
	f.svc = NewService(f.pg)
	f.org = f.newOrg(t)
	f.project = f.newProject(t, "Acme Web")
	return f
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) newOrg(t *testing.T) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, "insert into orgs (id, display_name) values ($1, 'Acme')", id)
	return id
}

// newProject adds a live project to the fixture's org.
func (f *fixture) newProject(t *testing.T, name string) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, "insert into projects (id, org_id, display_name, create_time) values ($1, $2, $3, $4)", id, f.org, name, start.AddDate(-1, 0, 0))
	return id
}

// customer adds someone with a verified email, name@example.com, and no org.
func (f *fixture) customer(t *testing.T, name string) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, `insert into customers (id, display_name, email, password_hash, picture_uri, email_verified_at)
		values ($1, $2, $3, '', '', now())`, id, name, name+"@example.com")
	return id
}

// person is a customer who holds role in the fixture's org.
func (f *fixture) person(t *testing.T, name, role string) string {
	t.Helper()
	id := f.customer(t, name)
	f.join(t, id, role)
	return id
}

func (f *fixture) join(t *testing.T, customer, role string) {
	t.Helper()
	f.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, $3)", f.org, customer, role)
}

func (f *fixture) leave(t *testing.T, customer string) {
	t.Helper()
	f.exec(t, "delete from org_members where org_id = $1 and customer_id = $2", f.org, customer)
}

// email stores a pending email of a kind to customer, about a new note or another
// week of the fixture's project, with token for its unsubscribe link.
func (f *fixture) email(t *testing.T, customer string, kind Kind, token string) {
	t.Helper()
	subject, column := xid.New().String(), "annotation_id"
	if kind == WeekSummary {
		column = "week_summary_id"
		f.exec(t, `insert into week_summaries (id, project_id, week, quiet, details, create_time)
			values ($1, $2, date '2026-03-09' + 7 * (select count(*) from week_summaries)::int, false, '{}', now())`, subject, f.project)
	} else {
		f.exec(t, `insert into annotations (id, project_id, start_time, end_time, text, origin, details, group_key)
			values ($1, $2, now() - interval '2 days', now(), 'A note', $3, '{}', 'a group')`, subject, f.project, string(kind))
	}
	f.exec(t, `insert into alert_emails (id, `+column+`, customer_id, unsubscribe_token, state, next_attempt_time, create_time)
		values ($1, $2, $3, $4, 'pending', now(), now())`, xid.New().String(), subject, customer, token)
}

func (f *fixture) choose(t *testing.T, customer string, kind Kind, subscribed bool) {
	t.Helper()
	if err := f.svc.SetSubscribed(t.Context(), customer, f.project, kind, subscribed); err != nil {
		t.Fatalf("SetSubscribed(%s, %t): %v", kind, subscribed, err)
	}
}

func (f *fixture) wantSubscribed(t *testing.T, customer, project string, want Kinds) {
	t.Helper()
	got, err := f.svc.Subscribed(t.Context(), customer, project)
	if err != nil {
		t.Fatalf("Subscribed: %v", err)
	}
	if got != want {
		t.Fatalf("Subscribed = %+v, want %+v", got, want)
	}
}

// wantRows checks the one text column of each row that sql returns.
func (f *fixture) wantRows(t *testing.T, sql string, want ...string) {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), sql)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rows %q, want %q", got, want)
	}
}

// both is what an admin or a member gets until they choose: the two alerts, and
// not the weekly email.
var both = Kinds{TrafficGap: true, TrafficSource: true}

func TestSubscribedDefaults(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		role string
		want Kinds
	}{{admin, both}, {member, both}, {viewer, Kinds{}}} {
		t.Run(tc.role, func(t *testing.T) {
			f.wantSubscribed(t, f.person(t, tc.role, tc.role), f.project, tc.want)
		})
	}
}

// Someone outside the org gets the same answer as for a project that is
// deleted, or never was.
func TestSubscriptionNeedsMembership(t *testing.T) {
	f := newFixture(t)
	insider := f.person(t, "insider", admin)
	deleted := f.newProject(t, "Deleted")
	f.exec(t, "update projects set deletion_time = now() where id = $1", deleted)
	for _, tc := range []struct{ name, customer, project string }{
		{"a stranger", f.customer(t, "stranger"), f.project},
		{"a deleted project", insider, deleted},
		{"no such project", insider, xid.New().String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.svc.Subscribed(t.Context(), tc.customer, tc.project); !errors.Is(err, ErrNotMember) {
				t.Errorf("Subscribed: %v, want ErrNotMember", err)
			}
			if err := f.svc.SetSubscribed(t.Context(), tc.customer, tc.project, TrafficSource, true); !errors.Is(err, ErrNotMember) {
				t.Errorf("SetSubscribed: %v, want ErrNotMember", err)
			}
		})
	}
	var rows int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from alert_subscriptions").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d choices stored, want none", rows)
	}
}

func TestEachKindHasItsOwnChoice(t *testing.T) {
	f := newFixture(t)
	mel := f.person(t, "mel", member)
	f.choose(t, mel, TrafficSource, false)
	f.wantSubscribed(t, mel, f.project, Kinds{TrafficGap: true})
	// A release before this one reads subscribed alone, and null as no choice.
	var gap *bool
	if err := f.pg.QueryRow(t.Context(), "select subscribed from alert_subscriptions").Scan(&gap); err != nil {
		t.Fatal(err)
	}
	if gap != nil {
		t.Fatalf("a choice about the other kind stored subscribed = %t", *gap)
	}
	f.choose(t, mel, TrafficGap, false)
	f.wantSubscribed(t, mel, f.project, Kinds{})
	f.choose(t, mel, TrafficSource, true)
	f.wantSubscribed(t, mel, f.project, Kinds{TrafficSource: true})
	f.choose(t, mel, WeekSummary, true)
	f.wantSubscribed(t, mel, f.project, Kinds{TrafficSource: true, WeekSummary: true})

	// Asking for the weekly email is no choice about the alerts.
	ann, vic := f.person(t, "ann", admin), f.person(t, "vic", viewer)
	f.choose(t, ann, WeekSummary, true)
	f.wantSubscribed(t, ann, f.project, Kinds{TrafficGap: true, TrafficSource: true, WeekSummary: true})
	f.choose(t, vic, WeekSummary, true)
	f.wantSubscribed(t, vic, f.project, Kinds{WeekSummary: true})
}

func TestSetSubscribedOutlivesRole(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name, role string
		kind       Kind
		choice     bool
		roles      []string // held after the choice, in turn
	}{
		{"gap off", member, TrafficGap, false, []string{admin}},
		{"gap on", viewer, TrafficGap, true, []string{member, viewer}},
		{"source off", member, TrafficSource, false, []string{admin}},
		{"source on", viewer, TrafficSource, true, []string{member, viewer}},
		{"week off", member, WeekSummary, false, []string{admin}},
		{"week on", viewer, WeekSummary, true, []string{member, viewer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := f.person(t, tc.name, tc.role)
			want := func(choice bool) {
				t.Helper()
				if got, err := f.svc.Subscribed(t.Context(), id, f.project); err != nil || got.Has(tc.kind) != choice {
					t.Fatalf("Subscribed = %+v, %v, want %t for this kind", got, err, choice)
				}
			}
			// The other way first, so the choice has a row to replace.
			for _, choice := range []bool{!tc.choice, tc.choice} {
				f.choose(t, id, tc.kind, choice)
				want(choice)
			}
			for _, role := range tc.roles {
				f.exec(t, "update org_members set role = $1 where customer_id = $2", role, id)
				want(tc.choice)
			}
		})
	}
}

func TestUnsubscribe(t *testing.T) {
	f := newFixture(t)
	ann, bob := f.person(t, "ann", member), f.person(t, "bob", member)
	other := f.newProject(t, "Acme App")
	f.email(t, ann, TrafficGap, "anns-token")

	want := Alert{Kind: TrafficGap, ProjectID: f.project, ProjectName: "Acme Web"}
	if got, err := f.svc.AlertByToken(t.Context(), "anns-token"); err != nil || got != want {
		t.Fatalf("AlertByToken = %+v, %v, want %+v", got, err, want)
	}
	f.wantSubscribed(t, ann, f.project, both)

	unsubscribe := func() {
		t.Helper()
		if got, err := f.svc.Unsubscribe(t.Context(), "anns-token", false); err != nil || got != want {
			t.Fatalf("Unsubscribe = %+v, %v, want %+v", got, err, want)
		}
	}
	for range 2 {
		unsubscribe()
		f.wantSubscribed(t, ann, f.project, Kinds{TrafficSource: true})
	}
	f.wantSubscribed(t, ann, other, both)
	f.wantSubscribed(t, bob, f.project, both)

	// Back on, then the link used after leaving: it still counts when they return.
	f.choose(t, ann, TrafficGap, true)
	f.leave(t, ann)
	unsubscribe()
	f.join(t, ann, admin)
	f.wantSubscribed(t, ann, f.project, Kinds{TrafficSource: true})

	if _, err := f.svc.AlertByToken(t.Context(), "unknown"); !errors.Is(err, ErrUnknownToken) {
		t.Errorf("AlertByToken(unknown): %v, want ErrUnknownToken", err)
	}
	if _, err := f.svc.Unsubscribe(t.Context(), "unknown", true); !errors.Is(err, ErrUnknownToken) {
		t.Errorf("Unsubscribe(unknown): %v, want ErrUnknownToken", err)
	}
}

func TestUnsubscribeStopsItsKind(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name   string
		kind   Kind
		every  bool
		chosen bool // whether they had turned every kind on themselves
		want   Kinds
	}{
		{"gap", TrafficGap, false, false, Kinds{TrafficSource: true}},
		{"source", TrafficSource, false, false, Kinds{TrafficGap: true}},
		{"gap, all chosen", TrafficGap, false, true, Kinds{TrafficSource: true, WeekSummary: true}},
		{"source, all chosen", TrafficSource, false, true, Kinds{TrafficGap: true, WeekSummary: true}},
		{"week, all chosen", WeekSummary, false, true, both},
		{"every kind from a gap email, none chosen", TrafficGap, true, false, Kinds{}},
		{"every kind from a gap email", TrafficGap, true, true, Kinds{}},
		{"every kind from a source email", TrafficSource, true, true, Kinds{}},
		{"every kind from a weekly email", WeekSummary, true, true, Kinds{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := f.person(t, tc.name, member)
			if tc.chosen {
				for _, kind := range []Kind{TrafficGap, TrafficSource, WeekSummary} {
					f.choose(t, id, kind, true)
				}
			}
			f.email(t, id, tc.kind, tc.name)
			if got, err := f.svc.Unsubscribe(t.Context(), tc.name, tc.every); err != nil || got.Kind != tc.kind {
				t.Fatalf("Unsubscribe = %+v, %v, want kind %s", got, err, tc.kind)
			}
			f.wantSubscribed(t, id, f.project, tc.want)
		})
	}
}
