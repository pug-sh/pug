package insights_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

// The server runs RollupBuilt at start, on its own connection, for each
// 30-minute rollup. A database the harness migrated has both built, by
// migrations 019 and 022; a build that is still running doesn't count until it
// has finished.
func TestIntegration_Rollup30mBuiltOnceABuildFinishes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, r := range []*rollup30m.Rollup{rollup30m.Events, rollup30m.Numeric} {
		t.Run(r.Table(), func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			built := func(label string, want bool) {
				t.Helper()
				if got, err := insights.RollupBuilt(ctx, ch.Conn, r); err != nil || got != want {
					t.Fatalf("%s: RollupBuilt = %t, %v; want %t, nil", label, got, err, want)
				}
			}
			built("migrated", true)

			db, err := sql.Open("clickhouse", ch.URL)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			// An event to backfill, so the build waits for a cutover.
			testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "proj_built", "u1", "page_view", uuid.NewString(),
				nil, nil, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
			waited := false
			if err := r.Build(ctx, db, rollup30m.Options{
				Truncate: true,
				Wait: func(context.Context, time.Time) error {
					waited = true
					built("while the build runs", false)
					return nil
				},
			}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			if !waited {
				t.Fatal("the build never waited for its cutover")
			}
			built("after the build", true)
		})
	}
}
