package seed_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/ideas"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// A worker writes the ideas each time it starts. One that was stopped between two of them has the rest written later, and an idea that
// somebody removes stays removed.
func TestSeedDemoIdeas(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	project := mustSeedAccount(t, ctx, db, "")
	owner := mustCustomer(t, ctx, dbread.New(db.PgW), coreauth.DemoUserEmail)
	svc := ideas.NewService(db.PgW, nil, goals.NewService(db.PgW, nil))
	event := func(kind string) *commonv1.EventFilter { return commonv1.EventFilter_builder{Kind: &kind}.Build() }
	seedAndList := func() []*ideasv1.Idea {
		t.Helper()
		if err := pgseed.SeedDemoIdeas(ctx, db.PgW, project.ID); err != nil {
			t.Fatal(err)
		}
		all, err := svc.List(ctx, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		return all
	}

	back := ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
	if _, err := svc.Create(ctx, project.ID, owner.ID, event("wishlist_added"), back); err != nil {
		t.Fatal(err)
	}
	seedAndList()
	all := seedAndList()
	got := map[string]string{} // the outcome of each event
	for _, idea := range all {
		got[idea.GetEvent().GetKind()] = "comes back"
		if o := idea.GetOutcome(); o.HasSameDayEvent() {
			got[idea.GetEvent().GetKind()] = o.GetSameDayEvent().GetEvent().GetKind()
		}
	}
	want := map[string]string{"wishlist_added": "comes back", "help_article_viewed": "comes back", "video_started": "purchase"}
	if diff := cmp.Diff(want, got); diff != "" || len(all) != len(want) {
		t.Fatalf("%d ideas (-want +got):\n%s", len(all), diff)
	}

	for i, idea := range all {
		if err := svc.Delete(ctx, project.ID, idea.GetId()); err != nil {
			t.Fatal(err)
		}
		if left := seedAndList(); len(left) != len(all)-i-1 {
			t.Errorf("with %d ideas removed, %d are left of %d", i+1, len(left), len(all))
		}
	}
}
