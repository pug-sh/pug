package insights_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/testutil"
)

// insertWithInsertTime inserts one event with an explicit insert_time, which
// ingestion never sets: it stands in for a row written on either side of the
// rebuild's cutover.
func insertWithInsertTime(ctx context.Context, t *testing.T, conn driver.Conn, project, distinctID, country string, occur, inserted time.Time) {
	t.Helper()
	err := conn.Exec(ctx,
		`INSERT INTO events (event_id, project_id, distinct_id, kind, session_id, occur_time, insert_time, country)
		 VALUES (?, ?, ?, 'page_view', ?, ?, ?, ?)`,
		uuid.NewString(), project, distinctID, uuid.NewString(), occur, inserted, country)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

// rollup30mTotals reads the $__total__ count per bucket, and the distinct users
// over every bucket.
func rollup30mTotals(ctx context.Context, t *testing.T, conn driver.Conn, project string) (map[time.Time]uint64, uint64) {
	t.Helper()
	rows, err := conn.Query(ctx,
		`SELECT bucket, sum(cnt) FROM dashboard_event_rollup_30m
		 WHERE project_id = ? AND dim_name = '$__total__' GROUP BY bucket`, project)
	if err != nil {
		t.Fatalf("read rollup: %v", err)
	}
	defer rows.Close()
	got := map[time.Time]uint64{}
	for rows.Next() {
		var b time.Time
		var n uint64
		if err := rows.Scan(&b, &n); err != nil {
			t.Fatalf("scan rollup: %v", err)
		}
		got[b.UTC()] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rollup rows: %v", err)
	}
	var users uint64
	if err := conn.QueryRow(ctx,
		`SELECT uniqMerge(uniq_state) FROM dashboard_event_rollup_30m
		 WHERE project_id = ? AND dim_name = '$__total__'`, project).Scan(&users); err != nil {
		t.Fatalf("read users: %v", err)
	}
	return got, users
}

// TestIntegration_RebuildRollup30mCountsEachEventOnce runs the rebuild on a server
// whose zone isn't UTC. Each event lands in the 30-minute table exactly once,
// whichever side of the cutover its insert_time falls: rows inserted before the
// rebuild, a row still in flight at the cutover, and a late event whose
// occur_time is old but whose insert_time is after the cutover.
func TestIntegration_RebuildRollup30mCountsEachEventOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouseIST(t)
	ctx := context.Background()
	const project = "proj_rebuild"

	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// Before the rebuild, with ClickHouse's own insert_time.
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), project, "u1", "page_view", uuid.NewString(),
		nil, nil, at("2026-10-03T10:10:00Z"))
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), project, "u2", "page_view", uuid.NewString(),
		map[string]string{"$country": "DE"}, nil, at("2026-11-20T23:50:00Z"))

	var cutover time.Time
	opts := insights.RebuildOptions{
		Wait: func(_ context.Context, until time.Time) error {
			// The MV exists now. Write one row on each side of the cutover.
			cutover = until.Add(-insights.Rollup30mSettle)
			insertWithInsertTime(ctx, t, ch.Conn, project, "u3", "", at("2026-11-20T23:55:00Z"), cutover.Add(time.Minute))
			insertWithInsertTime(ctx, t, ch.Conn, project, "u4", "", at("2026-12-01T00:05:00Z"), cutover.Add(-time.Second))
			return nil
		},
	}
	if err := insights.RebuildRollup30m(ctx, ch.Conn, opts); err != nil {
		t.Fatalf("RebuildRollup30m: %v", err)
	}
	if cutover.IsZero() {
		t.Fatal("the rebuild never waited for its cutover")
	}

	want := map[time.Time]uint64{
		at("2026-10-03T10:00:00Z"): 1,
		at("2026-11-20T23:30:00Z"): 2,
		at("2026-12-01T00:00:00Z"): 1,
	}
	check := func(label string) {
		t.Helper()
		got, users := rollup30mTotals(ctx, t, ch.Conn, project)
		if len(got) != len(want) {
			t.Errorf("%s: buckets %v, want %v", label, got, want)
		}
		for b, n := range want {
			if got[b] != n {
				t.Errorf("%s: bucket %s = %d, want %d", label, b.Format(time.RFC3339), got[b], n)
			}
		}
		if users != 4 {
			t.Errorf("%s: users = %d, want 4", label, users)
		}
		var de uint64
		if err := ch.Conn.QueryRow(ctx,
			`SELECT sum(cnt) FROM dashboard_event_rollup_30m
			 WHERE project_id = ? AND dim_name = '$country' AND dim_value = 'DE'`, project).Scan(&de); err != nil {
			t.Fatalf("read country: %v", err)
		}
		if de != 1 {
			t.Errorf("%s: $country DE = %d, want 1", label, de)
		}
	}
	check("first run")

	// A rerun would truncate a table a server may be reading: refused unless asked.
	if err := insights.RebuildRollup30m(ctx, ch.Conn, insights.RebuildOptions{}); !errors.Is(err, insights.ErrRollup30mNotEmpty) {
		t.Fatalf("rerun without Truncate: err = %v, want ErrRollup30mNotEmpty", err)
	}
	check("refused rerun")

	// The synthetic insert_times above sit ahead of the clock, so the rerun's
	// cutover is placed after them, as it would be on a real server.
	later := time.Now().Add(2 * time.Hour)
	rerun := insights.RebuildOptions{
		Truncate: true,
		Now:      func() time.Time { return later },
		Wait:     func(context.Context, time.Time) error { return nil },
	}
	if err := insights.RebuildRollup30m(ctx, ch.Conn, rerun); err != nil {
		t.Fatalf("rerun with Truncate: %v", err)
	}
	check("rerun with Truncate")
}

// Migration 018 creates only the table, so the rollup counts as built only once
// the rebuild has created its MV. A server checks this at start.
func TestIntegration_Rollup30mBuiltOnlyAfterRebuild(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()

	if built, err := insights.Rollup30mBuilt(ctx, ch.Conn); err != nil || built {
		t.Fatalf("before the rebuild: Rollup30mBuilt = %t, %v; want false, nil", built, err)
	}
	if err := insights.RebuildRollup30m(ctx, ch.Conn, insights.RebuildOptions{
		Wait: func(context.Context, time.Time) error { return nil },
	}); err != nil {
		t.Fatalf("RebuildRollup30m: %v", err)
	}
	if built, err := insights.Rollup30mBuilt(ctx, ch.Conn); err != nil || !built {
		t.Fatalf("after the rebuild: Rollup30mBuilt = %t, %v; want true, nil", built, err)
	}
}
