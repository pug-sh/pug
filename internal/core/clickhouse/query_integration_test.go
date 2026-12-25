package clickhouse_test

import (
	"testing"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegrationUnionOrderBy runs a union of the even and the odd numbers below
// 2,000 with an ORDER BY. ClickHouse applies an ORDER BY written after a union's
// last branch to that branch alone, so the numbers come back in order only if
// the whole union is sorted.
func TestIntegrationUnionOrderBy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)

	evens := chq.NewQuery().Select("number * 2 AS x").From("numbers(1000)")
	odds := chq.NewQuery().Select("number * 2 + 1 AS x").From("numbers(1000)")
	sql, args, err := chq.UnionAll(evens, odds).OrderBy("x ASC").Build()
	if err != nil {
		t.Fatalf("Build() error: %v", err)
	}
	rows, err := ch.Conn.Query(t.Context(), sql, args...)
	if err != nil {
		t.Fatalf("query: %v\n%s", err, sql)
	}
	defer func() { _ = rows.Close() }()
	var got []uint64
	for rows.Next() {
		var x uint64
		if err := rows.Scan(&x); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, x)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	if len(got) != 2000 {
		t.Fatalf("got %d rows, want 2000", len(got))
	}
	var want uint64
	for _, x := range got {
		if x != want {
			t.Fatalf("got %d where %d belongs: the rows are not in order\n%s", x, want, sql)
		}
		want++
	}
}
