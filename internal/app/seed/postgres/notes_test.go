package seed_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/rs/xid"
	"google.golang.org/protobuf/testing/protocmp"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/core/annotations"
	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/deps/postgres"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/testutil"
)

// The demo's owner notes what the script does, and a later run adds only what has begun since.
func TestSeedDemoNotes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := t.Context()
	project := mustSeedAccount(t, ctx, db, "")
	project.CreateTime.Time = time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	sale := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

	// Pug itself noted something that starts with the sale, and so did someone else.
	if err := dbwrite.New(db.PgW).CreatePugAnnotation(ctx, dbwrite.CreatePugAnnotationParams{
		ID: xid.New().String(), ProjectID: project.ID, Origin: "ORIGIN_MILESTONE", GroupKey: "best_day",
		StartTime: postgres.NewTimestamptz(sale), EndTime: postgres.NewTimestamptz(sale.AddDate(0, 0, 1)),
		Text: "Best day yet", Details: []byte(`{"bestDay":{}}`), Category: "CATEGORY_TRAFFIC",
	}); err != nil {
		t.Fatal(err)
	}
	viewer := mustCustomer(t, ctx, dbread.New(db.PgW), coreauth.DemoViewerEmail)
	if _, err := annotations.NewService(db.PgW).Create(ctx, project.ID, viewer.ID, annotations.PersonNote{
		Text: "New product photos", Start: sale,
	}); err != nil {
		t.Fatal(err)
	}

	seedNotes := func(now time.Time) []*annotationsv1.Annotation {
		t.Helper()
		if err := pgseed.SeedDemoNotes(ctx, db.PgW, project, now); err != nil {
			t.Fatal(err)
		}
		all, _, err := annotations.NewService(db.PgW).List(ctx, project.ID, sale.AddDate(-1, 0, 0), sale.AddDate(1, 0, 0), 500, "")
		if err != nil {
			t.Fatal(err)
		}
		var owners []*annotationsv1.Annotation
		for _, n := range all {
			if n.GetAuthorDisplayName() == "Biscuit" {
				owners = append(owners, n)
			}
		}
		return owners
	}

	before := seedNotes(sale.Add(-time.Hour))
	if again := seedNotes(sale.Add(-time.Hour)); !cmp.Equal(before, again, protocmp.Transform()) {
		t.Errorf("a second run changed the notes:\n%s", cmp.Diff(before, again, protocmp.Transform()))
	}
	after := seedNotes(sale)
	if len(after) == 0 || !cmp.Equal(before, after[:len(after)-1], protocmp.Transform(), cmpopts.EquateEmpty()) {
		t.Errorf("the sale didn't add one note to the %d before it", len(before))
	}

	var got []chseed.Note
	for _, n := range after {
		got = append(got, chseed.Note{
			Start: n.GetStartTime().AsTime(), End: n.GetEndTime().AsTime(),
			Text: n.GetText(), Emoji: n.GetEmoji(), Category: n.GetCategory(),
		})
	}
	if diff := cmp.Diff(chseed.Notes(project.CreateTime.Time, sale), got); diff != "" {
		t.Errorf("the owner's notes (-script +stored):\n%s", diff)
	}
}

// The worker and `pug seed` can write the notes at the same time. Each note is still written once.
func TestSeedDemoNotesAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := t.Context()
	project, now := mustSeedAccount(t, ctx, db, ""), time.Now()

	var runs sync.WaitGroup
	for range 8 {
		runs.Go(func() {
			if err := pgseed.SeedDemoNotes(ctx, db.PgW, project, now); err != nil {
				t.Error(err)
			}
		})
	}
	runs.Wait()
	var got int
	if err := db.PgW.QueryRow(ctx, "select count(*) from annotations").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := len(chseed.Notes(project.CreateTime.Time, now)); got != want {
		t.Errorf("8 runs at once wrote %d notes, want the script's %d", got, want)
	}
}

// A demo user seeded under an older name gets the one its notes are signed with. Nobody else is renamed.
func TestSeedAccountRenamesDemoUser(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db := testutil.SetupPostgres(t)
	ctx := t.Context()
	mustSeedAccount(t, ctx, db, "")
	if _, err := db.PgW.Exec(ctx, "update customers set display_name = 'Pug' where email = $1", coreauth.DemoUserEmail); err != nil {
		t.Fatal(err)
	}
	mustSeedAccount(t, ctx, db, "")
	for email, want := range map[string]string{coreauth.DemoUserEmail: "Biscuit", coreauth.DemoViewerEmail: "Snoop Pugg"} {
		if got := mustCustomer(t, ctx, dbread.New(db.PgW), email).DisplayName; got != want {
			t.Errorf("%s is called %q, want %q", email, got, want)
		}
	}
}
