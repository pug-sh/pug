package seed_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/ideas"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// A worker writes the ideas down each time it starts, all of them or none. One that somebody removes stays removed.
func TestSeedDemoIdeas(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	project := mustSeedAccount(t, ctx, db, "")
	exec := func(sql string) {
		t.Helper()
		if _, err := db.PgW.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	svc := ideas.NewService(db.PgW, nil, goals.NewService(db.PgW, nil))
	list := func() []*ideasv1.Idea {
		t.Helper()
		all, err := svc.List(ctx, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	seed := func() error { return pgseed.SeedDemoIdeas(ctx, db.PgW, project.ID) }

	exec("alter table ideas add constraint no_videos check (event->>'kind' <> 'video_started')")
	if err := seed(); err == nil || len(list()) != 0 {
		t.Errorf("when one idea can't be stored, it ends with %v and leaves %d others", err, len(list()))
	}
	exec("alter table ideas drop constraint no_videos")

	for range 2 {
		if err := seed(); err != nil {
			t.Fatal(err)
		}
		var got [][2]string // the event and the outcome of each, as the page lists them
		for _, idea := range list() {
			outcome := idea.GetOutcome().GetSameDayEvent().GetEvent().GetKind()
			if idea.GetOutcome().HasSecondWeekReturn() {
				outcome = "comes back"
			}
			got = append(got, [2]string{idea.GetEvent().GetKind(), outcome})
		}
		want := [][2]string{{"video_started", "purchase"}, {"help_article_viewed", "comes back"}, {"wishlist_added", "comes back"}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("the ideas (-want +got):\n%s", diff)
		}
	}

	for all := list(); len(all) > 0; all = all[1:] {
		if err := svc.Delete(ctx, project.ID, all[0].GetId()); err != nil {
			t.Fatal(err)
		}
		if err := seed(); err != nil {
			t.Fatal(err)
		}
		if left := list(); len(left) != len(all)-1 {
			t.Fatalf("%d ideas are there, want the %d that nobody removed", len(left), len(all)-1)
		}
	}
}
