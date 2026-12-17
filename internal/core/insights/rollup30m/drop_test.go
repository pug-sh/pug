package rollup30m_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// limitDrops opens ch's database on a connection that sets
// max_table_size_to_drop to 1, under which ClickHouse refuses to drop or empty
// a table that holds a row, as its default refuses one past 50 GB.
func limitDrops(t *testing.T, ch *testutil.TestClickHouse) *sql.DB {
	t.Helper()
	return openWith(t, ch, "max_table_size_to_drop", "1")
}

// buildSeeded seeds events over three months and builds r over them, so its
// table holds rows.
func buildSeeded(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, db *sql.DB, r *rollup30m.Rollup) {
	t.Helper()
	seedMonths(ctx, t, ch.Conn)
	if err := r.Build(ctx, db, rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
		t.Fatalf("Build: %v", err)
	}
}

// events counts the events r's table counts.
func events(ctx context.Context, t *testing.T, db *sql.DB, r *rollup30m.Rollup) uint64 {
	t.Helper()
	return count(ctx, t, db, "SELECT sum(cnt) FROM "+r.Table()+" WHERE "+countRows[r])
}

// TestIntegration_ARebuildDropsPastTheSizeLimit rebuilds on a connection under
// which ClickHouse refuses to drop a table that holds a row (limitDrops): one
// whose step 9 drops the old table, one whose step 2 drops a copy an earlier run
// left, and one stopped after its backfill, which drops its copy on its way out.
// Each drops what it means to, since a rebuild's drops lift the limit: they
// take only its own copy, or the old table it swapped out.
func TestIntegration_ARebuildDropsPastTheSizeLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range swapRollups {
		t.Run(r.Table(), func(t *testing.T) {
			t.Run("the old table", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				buildSeeded(ctx, t, ch, db, r)
				if err := r.Rebuild(ctx, limitDrops(t, ch), noWait); err != nil {
					t.Fatalf("Rebuild: %v", err)
				}
				matchesFreshBuild(ctx, t, db, r)
				noLeftovers(ctx, t, db, r)
			})
			t.Run("a copy an earlier run left", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				buildSeeded(ctx, t, ch, db, r)
				for _, q := range []string{
					"CREATE TABLE " + r.Table() + "_next AS " + r.Table(),
					"INSERT INTO " + r.Table() + "_next SELECT * FROM " + r.Table(),
				} {
					if _, err := db.ExecContext(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				if err := r.Rebuild(ctx, limitDrops(t, ch), noWait); err != nil {
					t.Fatalf("Rebuild: %v", err)
				}
				matchesFreshBuild(ctx, t, db, r)
				noLeftovers(ctx, t, db, r)
			})
			t.Run("the copy of a stopped rebuild", func(t *testing.T) {
				ch := testutil.SetupClickHouse(t)
				ctx := context.Background()
				db := open(t, ch)
				buildSeeded(ctx, t, ch, db, r)
				before := perKey(ctx, t, db, r, r.Table())
				rollup30m.SetAfterStep(t, func(n int) error {
					if n == 4 {
						return errStop
					}
					return nil
				})
				if err := r.Rebuild(ctx, limitDrops(t, ch), noWait); !errors.Is(err, errStop) {
					t.Fatalf("Rebuild = %v, want it stopped after its backfill", err)
				}
				if got := perKey(ctx, t, db, r, r.Table()); got != before {
					t.Errorf("the stopped rebuild changed the rollup:\n got %s\nwant %s", got, before)
				}
				noLeftovers(ctx, t, db, r)
			})
		})
	}
}

// TestIntegration_ABuildAndADropEmptyPastTheSizeLimit builds a rollup in place
// over a built one, and drops one, each on a connection under which ClickHouse
// refuses to empty a table that holds a row (limitDrops). Each empties the
// table, since its TRUNCATE lifts the limit.
func TestIntegration_ABuildAndADropEmptyPastTheSizeLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		t.Run("a build in place", func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			buildSeeded(ctx, t, ch, db, r)
			before := events(ctx, t, db, r)
			if err := r.Build(ctx, limitDrops(t, ch), rollup30m.Options{Truncate: true, Wait: noWait.Wait}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			mustBuilt(ctx, t, db, r, true)
			if got := events(ctx, t, db, r); got != before {
				t.Errorf("the build in place counts %d events, want %d", got, before)
			}
		})
		t.Run("a drop", func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			buildSeeded(ctx, t, ch, db, r)
			if err := r.Drop(ctx, limitDrops(t, ch)); err != nil {
				t.Fatalf("Drop: %v", err)
			}
			mustBuilt(ctx, t, db, r, false)
			if n := count(ctx, t, db, "SELECT count() FROM "+r.Table()); n != 0 {
				t.Errorf("Drop left %d rows", n)
			}
		})
	})
}

// TestIntegration_ADropRefusesAProfileThatKeepsTheSizeLimit drops a rollup
// under profiles that refuse the max_table_size_to_drop of 0 its drops send: one
// fixing the setting, one with a minimum over 0, one refusing 0, and one with a
// maximum under its minimum. Each refuses before it changes anything, naming
// the constraint, the value the drop sends and how to allow it for the user,
// and the rollup keeps its views and rows.
func TestIntegration_ADropRefusesAProfileThatKeepsTheSizeLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	forEachRollup(t, func(t *testing.T, r *rollup30m.Rollup) {
		ch := testutil.SetupClickHouse(t)
		ctx := context.Background()
		db := open(t, ch)
		buildSeeded(ctx, t, ch, db, r)
		before := events(ctx, t, db, r)
		for _, c := range []struct {
			name    string
			profile rollup30m.Profile
			// what names the profile's constraint, and fix how to let the
			// user set 0.
			what, fix string
		}{
			{"fixed", rollup30m.Profile{Fixed: map[string]string{"max_table_size_to_drop": "50000000000"}},
				"sets max_table_size_to_drop to 50000000000 and doesn't let it change", "let the user set it"},
			{"a minimum", bounds("max_table_size_to_drop", rollup30m.Bound{Value: "50000000000", Min: "1"}),
				"sets a minimum of 1 on max_table_size_to_drop", "lower the minimum to 0, or drop it"},
			{"0 refused", bounds("max_table_size_to_drop", rollup30m.Bound{Value: "50000000000", Disallowed: []string{"0"}}),
				"refuses 0 for max_table_size_to_drop", "take 0 off the values it refuses"},
			{"a maximum under its minimum", bounds("max_table_size_to_drop", rollup30m.Bound{Value: "1", Min: "2", Max: "1"}),
				"sets a maximum on max_table_size_to_drop, 1, under its minimum, 2, so it can't change",
				"set its minimum to at most 0 and its maximum to at least 0"},
		} {
			t.Run(c.name, func(t *testing.T) {
				rollup30m.SetProfile(t, c.profile)
				err := r.Drop(ctx, db)
				for _, want := range []string{
					"the ClickHouse user's profile " + c.what,
					"the drop sends max_table_size_to_drop = 0",
					"allow max_table_size_to_drop = 0 for this user: " + c.fix,
				} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("Drop = %v, want a refusal naming %q", err, want)
					}
				}
				mustBuilt(ctx, t, db, r, true)
				if got := events(ctx, t, db, r); got != before {
					t.Errorf("the refused drop left %d events counted, want %d", got, before)
				}
			})
		}
	})
}
