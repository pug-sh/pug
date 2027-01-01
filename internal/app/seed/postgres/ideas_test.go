package seed_test

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"

	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/ideas"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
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
	// What pug has tried by itself by then is no idea of the owner's.
	exec(`insert into ideas (id, project_id, event, outcome, event_key, outcome_key, tried_count, delete_time, search_time, found)
		values ('find0000000000000000', '` + project.ID + `', '{"kind": "product_viewed"}', '{"secondWeekReturn": {}}', 'event', 'outcome', 1, now(), now(), true)`)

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

// Somebody adds one of the demo's ideas and removes it while the worker starts. The worker waits for them, and leaves it removed.
func TestSeedDemoIdeasAfterSomebody(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	project := mustSeedAccount(t, ctx, db, "")
	somebody := mustCustomer(t, ctx, dbread.New(db.PgW), coreauth.DemoUserEmail)
	tx, err := db.PgW.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	theirs := ideas.NewService(tx, nil, goals.NewService(tx, nil))
	idea, err := theirs.Create(ctx, project.ID, somebody.ID, commonv1.EventFilter_builder{Kind: proto.String("wishlist_added")}.Build(),
		ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build())
	if err != nil {
		t.Fatal(err)
	}
	if err := theirs.Delete(ctx, project.ID, idea.GetId()); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		err = pgseed.SeedDemoIdeas(ctx, db.PgW, project.ID)
	}()
	defer func() { // also if the test stops early
		_ = tx.Rollback(ctx)
		<-done
	}()
	for start, waits := time.Now(), false; !waits; time.Sleep(10 * time.Millisecond) {
		if err := db.PgW.QueryRow(ctx, `select exists (select 1 from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock')`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("it doesn't wait for them")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if left, err := ideas.NewService(db.PgW, nil, goals.NewService(db.PgW, nil)).List(ctx, project.ID); err != nil || len(left) != 0 {
		t.Errorf("%d ideas are there (err %v), want none", len(left), err)
	}
}
