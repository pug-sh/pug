package events

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/testutil"
)

// explain returns ClickHouse's EXPLAIN of the given kind for the explorer query
// params build.
func explain(ctx context.Context, t *testing.T, conn driver.Conn, kind string, params EventExplorerParams) string {
	t.Helper()
	q, err := explorerQuery(params)
	if err != nil {
		t.Fatalf("explorerQuery: %v", err)
	}
	sql, args, err := q.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	rows, err := conn.Query(ctx, "EXPLAIN "+kind+" "+sql, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}
	return plan.String()
}

// The time order is led by the table key's minute column, so ClickHouse reads
// the events in key order and stops at the page. Ordered by occur_time alone,
// the same events in the same order cost a sort of every event the project
// has.
func TestExplorerTimeOrderReadsInKeyOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "p", "u", "page_view", uuid.NewString(), nil, nil, time.Now())

	for _, tc := range []struct {
		ascending bool
		order     string
	}{
		{false, "InReverseOrder"},
		{true, "InOrder"},
	} {
		plan := explain(ctx, t, ch.Conn, "PLAN actions = 1", EventExplorerParams{ProjectID: "p", Order: ExplorerOrder{Ascending: tc.ascending}})
		// The pretty format, the default from 26.7 (explain_query_plan_default),
		// labels the read "Read type:"; the legacy format, the only one before
		// 26.7, labels it "ReadType:".
		if !strings.Contains(plan, "Read type: "+tc.order) && !strings.Contains(plan, "ReadType: "+tc.order) {
			t.Errorf("ascending %v: plan does not read in %s order:\n%s", tc.ascending, tc.order, plan)
		}
	}
}

// When it merges parts read in key order, ClickHouse buffers about 16 MiB of
// every part if the query filters, so a page can read millions of rows. The
// events sit in two partitions, which never merge into one part, so the plan
// always merges two streams.
func TestExplorerTimeOrderDoesNotReadAhead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	now := time.Now()
	for _, at := range []time.Time{now, now.AddDate(0, -2, 0)} {
		testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "p", "u", "page_view", uuid.NewString(), nil, nil, at)
	}

	pipeline := explain(ctx, t, ch.Conn, "PIPELINE", EventExplorerParams{ProjectID: "p"})
	if !strings.Contains(pipeline, "MergingSortedTransform") {
		t.Fatalf("pipeline merges no parts:\n%s", pipeline)
	}
	if strings.Contains(pipeline, "BufferChunks") {
		t.Errorf("pipeline buffers every part before merging:\n%s", pipeline)
	}
}

// A sorted order ranks every event in the range, so only its key may be read
// for all of them: the two property maps, the widest columns, are read for
// the returned page alone. ClickHouse does this only up to a LIMIT
// (query_plan_max_limit_for_lazy_materialization), so the test reads the
// largest page a sorted order serves.
func TestExplorerSortedOrdersReadMapsLazily(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), "p", "u", "page_view", uuid.NewString(), nil, nil, time.Now())

	for _, order := range []ExplorerOrder{
		{Sort: ExplorerSortKind},
		{Sort: ExplorerSortProperty, Property: "$pathname", Ascending: true},
		{Sort: ExplorerSortProperty, Property: "$mobile"},
	} {
		plan := explain(ctx, t, ch.Conn, "PLAN actions = 1", EventExplorerParams{ProjectID: "p", PageSize: 200, Order: order})
		lazy := lazilyReadColumns(plan)
		for _, col := range []string{"auto_properties", "custom_properties"} {
			if !slices.Contains(lazy, col) {
				t.Errorf("%s %s: %s is not read lazily (lazy: %q):\n%s", order.Sort, order.Property, col, lazy, plan)
			}
		}
	}
}

// lazilyReadColumns returns the columns a plan reads only for the rows that
// survive its LIMIT.
func lazilyReadColumns(plan string) []string {
	for line := range strings.Lines(plan) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Lazily read columns:"); ok {
			return strings.Split(strings.TrimSpace(rest), ", ")
		}
	}
	return nil
}
