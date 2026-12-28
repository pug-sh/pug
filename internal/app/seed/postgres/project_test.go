package seed_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	coreoauth "github.com/pug-sh/pug/internal/core/auth/oauth"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	demoName     = "Pug & Pals"
	buildingName = "Pug & Pals (being built)"
)

// addProject gives org a project of that name, created at created, or now if it is zero.
func addProject(t *testing.T, ctx context.Context, db *testutil.TestPostgres, orgID, name string, created time.Time) string {
	t.Helper()
	p, err := projects.CreateProjectInTx(ctx, dbwrite.New(db.PgW), orgID, name, "")
	if err != nil {
		t.Fatal(err)
	}
	if !created.IsZero() {
		if _, err := db.PgW.Exec(ctx, "update projects set create_time = $1 where id = $2", created, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	return p.ID
}

// removeProject deletes a project as `pug projects delete` does.
func removeProject(t *testing.T, ctx context.Context, db *testutil.TestPostgres, id string) {
	t.Helper()
	if _, err := projects.NewService(db.PgW, db.PgW, nil).DeleteProjectByOperator(ctx, id, "test"); err != nil {
		t.Fatal(err)
	}
}

// liveProjects are the org's, oldest first.
func liveProjects(t *testing.T, ctx context.Context, db *testutil.TestPostgres, orgID string) []dbread.Project {
	t.Helper()
	live, err := dbread.New(db.PgW).GetProjectsByOrgID(ctx, orgID)
	if err != nil {
		t.Fatal(err)
	}
	return live
}

// Once there is a project of the script's, it is the demo, whatever the setting says. The setting only decides whether an old demo gets a
// new one beside it.
func TestSeedAccountPicksTheDemo(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	type live struct {
		name    string
		created time.Time
	}
	var (
		old      = live{"default", time.Now().AddDate(0, 0, -16)}
		aside    = live{"somebody's own", time.Time{}}
		building = live{buildingName, time.Time{}}
		finished = live{demoName, chseed.HistoryStart(time.Now(), 6)}
	)
	const fresh = -1
	type pick struct {
		project int // one of the live ones, or a fresh one
		kind    pgseed.Kind
	}
	for _, c := range []struct {
		name    string
		live    []live // the projects of the demo's org, unless it isn't there either
		noOrg   bool
		off, on pick // with the setting off and on
	}{
		{"an empty database", nil, true, pick{fresh, pgseed.Building}, pick{fresh, pgseed.Building}},
		{"a deleted demo", nil, false, pick{fresh, pgseed.Building}, pick{fresh, pgseed.Building}},
		{"an old demo", []live{aside, old}, false, pick{1, pgseed.Old}, pick{fresh, pgseed.Building}},
		{"one being built", []live{old, building}, false, pick{1, pgseed.Building}, pick{1, pgseed.Building}},
		{"a finished one", []live{old, building, finished}, false, pick{2, pgseed.Finished}, pick{2, pgseed.Finished}},
	} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, rebuild=%t", c.name, rebuild), func(t *testing.T) {
				db, ctx := testutil.SetupPostgres(t), t.Context()
				var org string
				ids := make([]string, len(c.live))
				if !c.noOrg {
					deleted := mustSeedAccount(t, ctx, db, "")
					removeProject(t, ctx, db, deleted.ID)
					org = deleted.OrgID
				}
				for i, p := range c.live {
					ids[i] = addProject(t, ctx, db, org, p.name, p.created)
				}
				want := c.off
				if rebuild {
					want = c.on
				}

				got, kind, err := pgseed.SeedAccount(ctx, db.PgW, rebuild)
				if err != nil {
					t.Fatal(err)
				}
				if kind != want.kind {
					t.Errorf("the demo is of kind %d, want %d", kind, want.kind)
				}
				if org != "" && got.OrgID != org {
					t.Errorf("the demo is in org %s, want %s", got.OrgID, org)
				}
				after := liveProjects(t, ctx, db, got.OrgID)
				if want.project != fresh {
					if got.ID != ids[want.project] || len(after) != len(ids) {
						t.Errorf("the demo is %q, one of %d projects, want %q of %d", got.DisplayName, len(after), c.live[want.project].name, len(ids))
					}
				} else if got.DisplayName != buildingName || slices.Contains(ids, got.ID) || len(after) != len(ids)+1 {
					t.Errorf("the demo is %q, one of %d projects, want a new one beside %d", got.DisplayName, len(after), len(ids))
				}

				again, kind, err := pgseed.SeedAccount(ctx, db.PgW, rebuild)
				if err != nil || again.ID != got.ID || kind != want.kind {
					t.Errorf("the next start picks %q of kind %d (err %v), want the same one", again.DisplayName, kind, err)
				}
			})
		}
	}
}

// Visitors keep the old demo while the new one is built beside it, and get the new one from its last step on.
func TestFinishDemo(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	auth, err := coreauth.NewService(ctx, db.PgW, db.PgW, []byte("test-secret-key-for-jwt"), nil, coreoauth.Config{}, true)
	if err != nil {
		t.Fatal(err)
	}
	visitorsGet := func(when, want string) {
		t.Helper()
		if s, err := auth.DemoSignIn(ctx); err != nil || s.ProjectID != want {
			t.Errorf("%s visitors get %s (err %v), want %s", when, s.ProjectID, err, want)
		}
	}

	first := mustSeedAccount(t, ctx, db, "")
	removeProject(t, ctx, db, first.ID)
	addProject(t, ctx, db, first.OrgID, "default", time.Now().AddDate(0, 0, -16))
	before := liveProjects(t, ctx, db, first.OrgID)
	old := before[0]
	project, _, err := pgseed.SeedAccount(ctx, db.PgW, true)
	if err != nil {
		t.Fatal(err)
	}
	visitorsGet("during the build", old.ID)

	start := chseed.HistoryStart(time.Now(), 6)
	if err := pgseed.FinishDemo(ctx, db.PgW, project.ID, start); err != nil {
		t.Fatal(err)
	}
	visitorsGet("after it", project.ID)
	done, kind, err := pgseed.SeedAccount(ctx, db.PgW, false)
	if err != nil || done.ID != project.ID || kind != pgseed.Finished || done.DisplayName != demoName || !done.CreateTime.Time.Equal(start) {
		t.Errorf("the finished demo is %q of kind %d, created %s (err %v), want %q, created %s",
			done.DisplayName, kind, done.CreateTime.Time, err, demoName, start)
	}
	if diff := cmp.Diff(old, liveProjects(t, ctx, db, first.OrgID)[1]); diff != "" {
		t.Errorf("the build changed the old demo (-before +after):\n%s", diff)
	}

	// Deleted, it can't be finished any more.
	removeProject(t, ctx, db, project.ID)
	if err := pgseed.FinishDemo(ctx, db.PgW, project.ID, start); err == nil {
		t.Error("a deleted demo was finished")
	}
}

// Somebody can have given the demo's names to other projects, and no two of an org's live ones share one.
func TestFinishDemoWhenItsNameIsTaken(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	project, start := mustSeedAccount(t, ctx, db, ""), chseed.HistoryStart(time.Now(), 6)
	const besideName = "Pug & Pals (new)"
	var others []string
	for _, name := range []string{demoName, besideName} {
		others = append(others, addProject(t, ctx, db, project.OrgID, name, time.Time{}))
	}
	for _, want := range []string{"Pug & Pals (" + project.ID + ")", besideName, demoName} {
		if err := pgseed.FinishDemo(ctx, db.PgW, project.ID, start); err != nil {
			t.Fatal(err)
		}
		if got := liveProjects(t, ctx, db, project.OrgID)[0].DisplayName; got != want {
			t.Errorf("while %d of its names are taken the demo is called %q, want %q", len(others), got, want)
		}
		if n := len(others); n > 0 {
			removeProject(t, ctx, db, others[n-1])
			others = others[:n-1]
		}
	}
}
