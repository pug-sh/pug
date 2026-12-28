package seed_test

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/testutil"
)

// The goals go in with the start of the history, and notes with the time that it is written up to. When the one fails, the other isn't
// there either.
func TestDemoProgress(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	db, ctx := testutil.SetupPostgres(t), t.Context()
	project, start := mustSeedAccount(t, ctx, db, ""), chseed.HistoryStart(time.Now(), 6)
	sale := chseed.Note{Start: start.AddDate(0, 0, 10), End: start.AddDate(0, 0, 14), Text: "Sale"}
	exec := func(sql string) {
		t.Helper()
		if _, err := db.PgW.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	type state struct {
		Start, Written time.Time
		Goals          [][2]string
		Notes          []string
	}
	check := func(when string, want state) {
		t.Helper()
		var got state
		var err error
		if got.Start, got.Written, err = pgseed.DemoProgress(ctx, db.PgW, project.ID); err != nil {
			t.Fatal(err)
		}
		saved, err := goals.NewService(db.PgW, nil).List(ctx, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range saved {
			if len(g.Event.GetFilters()) != 0 {
				t.Errorf("the goal %q has filters: %v", g.DisplayName, g.Event)
			}
			got.Goals = append(got.Goals, [2]string{g.DisplayName, g.Event.GetKind()})
		}
		noted, _, err := annotations.NewService(db.PgW).List(ctx, project.ID, start, time.Now(), 500, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range noted {
			got.Notes = append(got.Notes, n.GetText())
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%s (-want +got):\n%s", when, diff)
		}
	}

	begin := func() error { return pgseed.BeginDemo(ctx, db.PgW, project.ID, start) }
	save := func() error { return pgseed.SaveProgress(ctx, db.PgW, project.ID, sale.Start, []chseed.Note{sale}) }
	began := state{Start: start, Written: start, Goals: [][2]string{
		{"Sign up", "signup"}, {"Try the Pug Club", "trial_started"}, {"Place an order", "purchase"},
	}}
	saved := began
	saved.Written, saved.Notes = sale.Start, []string{"Sale"}
	var before state
	for _, c := range []struct {
		what  string
		do    func() error
		after state
	}{{"the start", begin, began}, {"the first ten days", save, saved}} {
		exec("alter table cron_state rename to aside")
		if err := c.do(); err == nil {
			t.Errorf("%s: no error, though there was no place for the time", c.what)
		}
		exec("alter table aside rename to cron_state")
		check(c.what+", which failed", before)
		if err := c.do(); err != nil {
			t.Fatal(err)
		}
		check(c.what, c.after)
		before = c.after
	}
}
