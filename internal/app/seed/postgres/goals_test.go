package seed_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/testutil"
)

// A build that stops before its first event writes the goals again.
func TestSeedDemoGoals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	project := mustSeedAccount(t, ctx, db, "")
	for range 2 {
		if err := pgseed.SeedDemoGoals(ctx, db.PgW, project.ID); err != nil {
			t.Fatal(err)
		}
	}

	saved, err := goals.NewService(db.PgW, nil).List(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got [][2]string
	for _, g := range saved {
		if len(g.Event.GetFilters()) != 0 {
			t.Errorf("the goal %q has filters: %v", g.DisplayName, g.Event)
		}
		got = append(got, [2]string{g.DisplayName, g.Event.GetKind()})
	}
	want := [][2]string{{"Sign up", "signup"}, {"Try the Pug Club", "trial_started"}, {"Place an order", "purchase"}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("goals (-want +got):\n%s", diff)
	}
}
