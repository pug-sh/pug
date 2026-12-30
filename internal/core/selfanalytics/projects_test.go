package selfanalytics

import (
	"testing"
	"time"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
)

func TestNewProjects(t *testing.T) {
	f := newFixture(t)
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	org, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(demoOrg, demo, admin, day(1))
	if _, err := coreorgs.NewService(f.pg, f.pg, nil).CreateOrgWithDefaults(t.Context(), ada, "With a project of its own", "UTC"); err != nil {
		t.Fatal(err)
	}
	more := f.newProject(org, day(3))
	f.newProject(demoOrg, day(3))
	f.exec("update projects set deletion_time = now() where id = $1", f.newProject(org, day(4)))

	s := f.service()
	got := f.tells(s, s.newProjects, "project_created "+more)
	check(t, "another project", got["project_created "+more], ada, day(3), props{"projectId": text(more), "workspaceId": text(org)})
}

func TestQuietProjects(t *testing.T) {
	f := newFixture(t)
	ada, demo := f.newCustomer("ada@example.com", day(1)), f.newCustomer(coreauth.DemoUserEmail, day(1))
	org, demoOrg := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(demoOrg, demo, admin, day(1))
	project, demoProject, gone := f.newProject(org, day(1)), f.newProject(demoOrg, day(1)), f.newProject(org, day(1))
	f.exec("update projects set deletion_time = now() where id = $1", gone)
	note := func(project, origin string, at time.Time) string {
		id := newID()
		f.exec("insert into annotations (id, project_id, origin, start_time, end_time, text, details, group_key) values ($1, $2, $3, $4, $5, 'Hi', '{}', 'project')",
			id, project, origin, at, at.AddDate(0, 0, 2))
		return id
	}
	first, second := note(project, "ORIGIN_TRAFFIC_GAP", day(5)), note(project, "ORIGIN_TRAFFIC_GAP", day(9))
	f.exec("update annotations set delete_time = now() where id = $1", second)
	note(project, "ORIGIN_MILESTONE", day(6))
	note(demoProject, "ORIGIN_TRAFFIC_GAP", day(5))
	note(gone, "ORIGIN_TRAFFIC_GAP", day(5))

	s := f.service()
	got := f.tells(s, s.quietProjects, "project_went_quiet "+first, "project_went_quiet "+second)
	check(t, "quiet", got["project_went_quiet "+first], ada, day(5), props{"projectId": text(project), "workspaceId": text(org)})
	check(t, "quiet again, and the note deleted", got["project_went_quiet "+second], ada, day(9), props{"projectId": text(project), "workspaceId": text(org)})
}
