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

// explainPlan returns ClickHouse's plan for the explorer query params build.
func explainPlan(ctx context.Context, t *testing.T, conn driver.Conn, params EventExplorerParams) string {
	t.Helper()
	q, err := explorerQuery(params)
	if err != nil {
		t.Fatalf("explorerQuery: %v", err)
	}
	sql, args, err := q.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	rows, err := conn.Query(ctx, "EXPLAIN PLAN actions = 1 "+sql, args...)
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
		want      string
	}{
		{false, "ReadType: InReverseOrder"},
		{true, "ReadType: InOrder"},
	} {
		plan := explainPlan(ctx, t, ch.Conn, EventExplorerParams{ProjectID: "p", Order: ExplorerOrder{Ascending: tc.ascending}})
		if !strings.Contains(plan, tc.want) {
			t.Errorf("ascending %v: plan lacks %q:\n%s", tc.ascending, tc.want, plan)
		}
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
		plan := explainPlan(ctx, t, ch.Conn, EventExplorerParams{ProjectID: "p", PageSize: 200, Order: order})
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
