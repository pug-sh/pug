package alerts

import (
	"errors"
	"testing"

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
	f.exec(t, "insert into projects (id, org_id, display_name) values ($1, $2, $3)", id, f.org, name)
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

func (f *fixture) wantSubscribed(t *testing.T, customer, project string, want bool) {
	t.Helper()
	got, err := f.svc.Subscribed(t.Context(), customer, project)
	if err != nil {
		t.Fatalf("Subscribed: %v", err)
	}
	if got != want {
		t.Fatalf("Subscribed = %v, want %v", got, want)
	}
}

func TestSubscribedDefaults(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		role string
		want bool
	}{{admin, true}, {member, true}, {viewer, false}} {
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
			if err := f.svc.SetSubscribed(t.Context(), tc.customer, tc.project, true); !errors.Is(err, ErrNotMember) {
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

func TestSetSubscribedOutlivesRole(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name, role string
		choice     bool
		roles      []string // held after the choice, in turn
	}{
		{"off", member, false, []string{admin}},
		{"on", viewer, true, []string{member, viewer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := f.person(t, tc.name, tc.role)
			// The other way first, so the choice has a row to replace.
			for _, choice := range []bool{!tc.choice, tc.choice} {
				if err := f.svc.SetSubscribed(t.Context(), id, f.project, choice); err != nil {
					t.Fatalf("SetSubscribed: %v", err)
				}
				f.wantSubscribed(t, id, f.project, choice)
			}
			for _, role := range tc.roles {
				f.exec(t, "update org_members set role = $1 where customer_id = $2", role, id)
				f.wantSubscribed(t, id, f.project, tc.choice)
			}
		})
	}
}

func TestUnsubscribe(t *testing.T) {
	f := newFixture(t)
	ann, bob := f.person(t, "ann", member), f.person(t, "bob", member)
	other := f.newProject(t, "Acme App")
	note := xid.New().String()
	f.exec(t, `insert into annotations (id, project_id, start_time, end_time, text, origin, details, group_key)
		values ($1, $2, now() - interval '2 days', now(), 'Visitors fell', 'ORIGIN_TRAFFIC_GAP', '{}', 'project')`, note, f.project)
	f.exec(t, `insert into alert_emails (id, annotation_id, customer_id, unsubscribe_token, state, next_attempt_time, create_time)
		values ($1, $2, $3, 'anns-token', 'pending', now(), now())`, xid.New().String(), note, ann)

	name, err := f.svc.ProjectByToken(t.Context(), "anns-token")
	if err != nil || name != "Acme Web" {
		t.Fatalf("ProjectByToken = %q, %v", name, err)
	}
	f.wantSubscribed(t, ann, f.project, true)

	unsubscribe := func() {
		t.Helper()
		project, name, err := f.svc.Unsubscribe(t.Context(), "anns-token")
		if err != nil || project != f.project || name != "Acme Web" {
			t.Fatalf("Unsubscribe = %q, %q, %v", project, name, err)
		}
	}
	for range 2 {
		unsubscribe()
		f.wantSubscribed(t, ann, f.project, false)
	}
	f.wantSubscribed(t, ann, other, true)
	f.wantSubscribed(t, bob, f.project, true)

	// Back on, then the link used after leaving: it still counts when they return.
	if err := f.svc.SetSubscribed(t.Context(), ann, f.project, true); err != nil {
		t.Fatal(err)
	}
	f.leave(t, ann)
	unsubscribe()
	f.join(t, ann, admin)
	f.wantSubscribed(t, ann, f.project, false)

	if _, err := f.svc.ProjectByToken(t.Context(), "unknown"); !errors.Is(err, ErrUnknownToken) {
		t.Errorf("ProjectByToken(unknown): %v, want ErrUnknownToken", err)
	}
	if _, _, err := f.svc.Unsubscribe(t.Context(), "unknown"); !errors.Is(err, ErrUnknownToken) {
		t.Errorf("Unsubscribe(unknown): %v, want ErrUnknownToken", err)
	}
}
