package selfanalytics

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/encoding/protojson"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const viewer = "ORG_ROLE_VIEWER"

// storing counts the events that a step tries to store.
type storing struct {
	dbwrite.DBTX
	events int
}

func (s *storing) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	for _, arg := range args {
		if kinds, ok := arg.([]string); ok {
			s.events += len(kinds)
			break
		}
	}
	return s.DBTX.Exec(ctx, sql, args...)
}

// looking is Postgres, where something happens once a step has read its list and before it stores anything.
type looking struct {
	dbread.DBTX
	meanwhile func()
}

func (l looking) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: ListToldPersons ") {
		l.meanwhile()
	}
	return l.DBTX.Query(ctx, sql, args...)
}

// waiting returns the events that wait in the outbox, each by its kind and key.
func (f *fixture) waiting() map[string]*eventsv1.Event {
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
		events[row.Kind+" "+row.Key] = e
	}
	return events
}

// tells runs a step of s and returns the events that wait then. These have to be the ones wanted, and the step has to pass them
// over when it runs again.
func (f *fixture) tells(s *Service, step func(context.Context) error, want ...string) map[string]*eventsv1.Event {
	f.t.Helper()
	if err := step(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	events := f.waiting()
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(events)); !slices.Equal(got, want) {
		f.t.Errorf("told of %q, want %q", got, want)
	}
	again := &storing{DBTX: f.pg}
	s.writes = dbwrite.New(again)
	if err := step(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	if again.events > 0 {
		f.t.Errorf("the next run lists %d of them again", again.events)
	}
	return events
}

func TestMemberships(t *testing.T) {
	f := newFixture(t)
	ada, bo, cy, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(2)), f.newCustomer("cy@example.com", day(3)),
		f.newCustomer(coreauth.DemoUserEmail, day(3))
	acme, left := f.newOrg(day(1)), f.newOrg(day(1).Add(time.Hour))
	f.join(acme, ada, admin, day(1)) // whose sign-up made it
	f.join(acme, bo, member, day(2)) // who signed up with an invitation
	f.join(acme, cy, viewer, day(5))
	f.exec("update org_members set joined_via_domain = 'corp.example' where customer_id = $1", cy)
	f.join(acme, demo, member, day(5))
	f.join(left, bo, admin, day(4)) // whoever made it isn't in it any more
	dee, own := f.newCustomer("dee@example.com", day(6)), f.newOrg(day(6))
	f.join(own, dee, member, day(8)) // whose sign-up made it, and who left and came back
	second, err := coreorgs.NewService(f.pg, f.pg, nil).CreateOrgWithDefaults(t.Context(), ada, "Second", "UTC")
	if err != nil {
		t.Fatal(err)
	}

	s := f.service()
	made, invited, byDomain, later := "workspace_created "+second.ID+"/"+ada, "workspace_joined "+acme+"/"+bo, "workspace_joined "+acme+"/"+cy, "workspace_joined "+left+"/"+bo
	back := "workspace_joined " + own + "/" + dee
	got := f.tells(s, s.memberships, made, invited, byDomain, later, back)
	check(t, "a second organization", got[made], ada, second.CreateTime.Time, props{"workspaceId": text(second.ID)})
	check(t, "invited", got[invited], bo, day(2), props{"workspaceId": text(acme), "role": text("member"), "joinedBy": text("invite")})
	check(t, "through their company", got[byDomain], cy, day(5), props{"workspaceId": text(acme), "role": text("viewer"), "joinedBy": text("domain")})
	check(t, "a second one that they joined", got[later], bo, day(4), props{"workspaceId": text(left), "role": text("admin"), "joinedBy": text("invite")})
	check(t, "their own, again", got[back], dee, day(8), props{"workspaceId": text(own), "role": text("member"), "joinedBy": text("invite")})
}

func TestInvitations(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada, cy, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("cy@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	acme, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(acme, ada, admin, day(1))
	f.join(acme, cy, admin, day(2))
	f.join(demoOrg, demo, admin, day(1))
	orgs := coreorgs.NewService(f.pg, f.pg, nil)
	// invite returns the invitation's id and when it was sent.
	invite := func(org, inviter, email string, role coreorgs.Role) (id string, at time.Time) {
		t.Helper()
		if _, err := orgs.InviteMemberWithRole(ctx, org, inviter, email, role, "en"); err != nil {
			t.Fatal(err)
		}
		if err := f.pg.QueryRow(ctx, "select id, create_time from org_invitations where org_id = $1 and email = $2", org, email).Scan(&id, &at); err != nil {
			t.Fatal(err)
		}
		return id, at
	}
	accept := func(invitation, customer string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, f.pg, func(tx pgx.Tx) error {
			_, err := coreorgs.ApplyInviteAcceptanceInTx(ctx, dbwrite.New(tx), invitation, customer)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	open, openAt := invite(acme, cy, "open@example.com", coreorgs.RoleViewer)
	taken, takenAt := invite(acme, ada, "Bo@Example.com", coreorgs.RoleMember)
	bo := f.newCustomer("bo@example.com", day(1))
	accept(taken, bo)
	gone, goneAt := invite(acme, ada, "di@example.com", coreorgs.RoleAdmin)
	di := f.newCustomer("di@example.com", day(1))
	accept(gone, di)
	f.exec("delete from org_members where customer_id = $1", di)
	nobodys, nobodysAt := invite(acme, ada, "ed@example.com", coreorgs.RoleMember)
	f.exec("update org_invitations set inviter_id = null where id = $1", nobodys)
	before, beforeAt := invite(acme, ada, "fay@example.com", coreorgs.RoleMember) // who was in it already
	fay := f.newCustomer("fay@example.com", day(1))
	f.join(acme, fay, member, day(3))
	f.exec("update org_invitations set status = 'INVITATION_STATUS_ACCEPTED' where id = $1", before)
	expired, expiredAt := invite(acme, ada, "hal@example.com", coreorgs.RoleMember) // who came through their company instead
	f.join(acme, f.newCustomer("hal@example.com", day(1)), member, time.Now())
	invite(demoOrg, demo, "gil@example.com", coreorgs.RoleMember)
	var joined time.Time
	if err := f.pg.QueryRow(ctx, "select create_time from org_members where customer_id = $1", bo).Scan(&joined); err != nil {
		t.Fatal(err)
	}

	s := f.service()
	got := f.tells(s, s.invitations, "invite_sent "+open, "invite_sent "+taken, "invite_accepted "+taken, "invite_sent "+gone, "invite_sent "+nobodys, "invite_sent "+before,
		"invite_sent "+expired)
	check(t, "open", got["invite_sent "+open], cy, openAt, props{"inviteId": text(open), "workspaceId": text(acme), "inviterId": text(cy), "role": text("viewer")})
	check(t, "taken", got["invite_sent "+taken], ada, takenAt, props{"inviteId": text(taken), "workspaceId": text(acme), "inviterId": text(ada), "role": text("member")})
	check(t, "accepted", got["invite_accepted "+taken], bo, joined, props{
		"inviteId": text(taken), "workspaceId": text(acme), "inviteeId": text(bo), "role": text("member"),
	})
	check(t, "accepted by somebody who left", got["invite_sent "+gone], ada, goneAt, props{"inviteId": text(gone), "workspaceId": text(acme), "inviterId": text(ada), "role": text("admin")})
	check(t, "from somebody whose account is gone", got["invite_sent "+nobodys], ada, nobodysAt, props{"inviteId": text(nobodys), "workspaceId": text(acme), "role": text("member")})
	check(t, "to somebody who was in it", got["invite_sent "+before], ada, beforeAt, props{"inviteId": text(before), "workspaceId": text(acme), "inviterId": text(ada), "role": text("member")})
	check(t, "never accepted", got["invite_sent "+expired], ada, expiredAt, props{"inviteId": text(expired), "workspaceId": text(acme), "inviterId": text(ada), "role": text("member")})

	// An invitation that was told of when it was sent is told of again when it is accepted.
	late := f.newCustomer("open@example.com", day(1))
	accept(open, late)
	if err := f.service().invitations(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, _, _ := f.outbox(); rows != 8 {
		t.Errorf("%d events are stored, want the 7 and the one about the late acceptance", rows)
	}
}

func TestWorkspaceSettings(t *testing.T) {
	f := newFixture(t)
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	org, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(demoOrg, demo, admin, day(1))
	orgs := coreorgs.NewService(f.pg, f.pg, nil)
	domain, err := orgs.AddDomain(t.Context(), org, "corp.example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orgs.AddDomain(t.Context(), demoOrg, "demo.example"); err != nil {
		t.Fatal(err)
	}
	f.exec("update org_domains set create_time = $1", day(3))
	connection := newID()
	f.exec(`insert into org_sso_connections (client_id, client_secret_ciphertext, create_time, id, issuer_url, label, org_id)
		values ('client', '', $1, $2, 'https://id.corp.example', 'Corp', $3)`, day(4), connection, org)

	s := f.service()
	got := f.tells(s, s.workspaceSettings, "workspace_settings_updated "+domain.ID, "workspace_settings_updated "+connection)
	check(t, "a domain", got["workspace_settings_updated "+domain.ID], ada, day(3), props{"workspaceId": text(org), "setting": text("domain")})
	check(t, "single sign-on", got["workspace_settings_updated "+connection], ada, day(4), props{"workspaceId": text(org), "setting": text("sso")})
}

func TestRoleChanges(t *testing.T) {
	f := newFixture(t)
	ada, bo, cy, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1)), f.newCustomer("cy@example.com", day(1)),
		f.newCustomer(coreauth.DemoUserEmail, day(1))
	acme, other := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(acme, ada, admin, day(1))
	f.join(acme, bo, member, day(2))
	f.join(acme, demo, member, day(2))
	f.join(other, bo, member, day(2))
	orgs := coreorgs.NewService(f.pg, f.pg, nil)
	give := func(customer string, role coreorgs.Role) {
		t.Helper()
		if _, err := orgs.UpdateMemberRole(t.Context(), acme, customer, role); err != nil {
			t.Fatal(err)
		}
	}
	leave := func(customer string) {
		t.Helper()
		f.exec("delete from org_members where org_id = $1 and customer_id = $2", acme, customer)
	}
	var meanwhile func() // what happens during the next look, once it has read the roles
	// changed looks at all roles and returns the changes that it tells of, each as the member's id and their old and new role.
	changed := func() (told []string) {
		t.Helper()
		start, before, s := f.now(), f.waiting(), f.service()
		if meanwhile != nil {
			s.reads, meanwhile = dbread.New(looking{f.pg, meanwhile}), nil
		}
		if err := s.roleChanges(t.Context()); err != nil {
			t.Fatal(err)
		}
		for key, e := range f.waiting() {
			if before[key] != nil {
				continue
			}
			of := func(name string) string { return e.GetCustomProperties()[name].GetStringValue() }
			if at := e.GetOccurTime().AsTime(); at.Before(start) || at.After(f.now()) {
				t.Errorf("%s is from %s, want the time of the look", key, at)
			}
			if of("workspaceId") != acme || of("memberId") != e.GetDistinctId() {
				t.Errorf("%s names another organization or member: %v", key, e)
			}
			told = append(told, e.GetDistinctId()+" "+of("previousRole")+" "+of("newRole"))
		}
		slices.Sort(told)
		return told
	}
	want := func(when string, want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := changed(); !slices.Equal(got, want) {
			t.Errorf("%s: told of %q, want %q", when, got, want)
		}
	}

	want("the first look, which has nothing to compare with")
	give(bo, coreorgs.RoleViewer)
	give(demo, coreorgs.RoleViewer)
	f.join(acme, cy, member, day(3))
	want("a new role", bo+" member viewer")
	want("the same roles")
	give(bo, coreorgs.RoleAdmin)
	give(cy, coreorgs.RoleAdmin)
	want("two new roles, one of somebody who came since the first look", bo+" viewer admin", cy+" member admin")
	give(bo, coreorgs.RoleViewer)
	want("a role they had before", bo+" admin viewer")
	give(bo, coreorgs.RoleMember)
	give(bo, coreorgs.RoleViewer)
	want("there and back between two looks")
	leave(bo)
	f.join(acme, bo, admin, day(4))
	want("somebody who left and came back")
	give(bo, coreorgs.RoleMember)
	want("their next role", bo+" admin member")

	f.optOut(bo)
	give(cy, coreorgs.RoleViewer) // so that a look reads on after cy, whose id is later than bo's
	meanwhile = func() {
		give(bo, coreorgs.RoleViewer)
		f.optIn(bo)
	}
	want("somebody gets another role and opts in while a look runs that is past them", cy+" admin viewer")
	want("the look after that, the first to see it")
	give(bo, coreorgs.RoleMember)
	want("the next role of whoever opted in", bo+" viewer member")
	give(bo, coreorgs.RoleAdmin)
	meanwhile = func() {
		leave(bo)
		f.join(acme, bo, viewer, day(5))
	}
	want("somebody with a new role leaves and comes back while a look runs", bo+" member admin")
	want("the look after they came back")
	give(bo, coreorgs.RoleMember)
	meanwhile = func() { leave(bo) }
	want("somebody with a new role leaves while a look runs", bo+" viewer member")
	f.join(acme, bo, member, day(6))
	want("the same role as before they left")

	f.exec("alter table self_analytics_members add constraint broken check (role <> 'ORG_ROLE_ADMIN') not valid")
	give(bo, coreorgs.RoleAdmin)
	told := len(f.waiting())
	if err := f.service().roleChanges(t.Context()); err == nil || len(f.waiting()) != told {
		t.Errorf("what a look saw can't be stored, and it says %v and tells of %d changes", err, len(f.waiting())-told)
	}
	f.exec("alter table self_analytics_members drop constraint broken")
	want("the look after one that failed", bo+" member admin")

	give(bo, coreorgs.RoleViewer)
	project := f.project
	f.project = f.newProject(other, day(1))
	want("the first look for another project")
	f.project = project
	want("the same change for the first one", bo+" admin viewer")
}
