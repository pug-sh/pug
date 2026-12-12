package clickhouse_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegrationCopiedColumnsReadAsTheirMaps pins the contract that lets
// PropertyExpr read a copied column: on every row, for every value type a key
// can hold, the column reads the same as the map read it replaces, as text
// and as a number, bare and under a table alias. Each event carries the same
// value under every copied key, each in the map its key belongs to.
func TestIntegrationCopiedColumnsReadAsTheirMaps(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_copied_columns"

	typed := func(v any, typ string) chcol.Variant { return chcol.NewVariantWithType(v, typ) }
	values := []chcol.Variant{
		typed("Home", "String"),
		typed("", "String"),
		typed("2.50", "String"),
		typed(int64(42), "Int64"),
		typed(int64(9007199254740993), "Int64"),
		typed(int64(math.MinInt64), "Int64"),
		typed(0.1, "Float64"),
		typed(0.1+0.2, "Float64"),
		typed(1e21, "Float64"),
		typed(1e-7, "Float64"),
		typed(math.Copysign(0, -1), "Float64"),
		typed(math.NaN(), "Float64"),
		typed(math.Inf(-1), "Float64"),
		typed(math.MaxFloat64, "Float64"),
		typed(true, "Bool"),
		typed(time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC), "DateTime64(3)"),
	}
	batch, err := ch.Conn.PrepareBatch(ctx, clickhouse.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	at := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	for i, v := range append(values, chcol.Variant{}) {
		auto, custom := map[string]chcol.Variant{}, map[string]chcol.Variant{}
		if i < len(values) { // the last event holds no copied key
			for key := range clickhouse.CopiedPropertyColumns {
				if key[0] == '$' {
					auto[key] = v
				} else {
					custom[key] = v
				}
			}
		}
		if err := batch.Append(clickhouse.PrepareEventInsertArgs(
			uuid.NewString(), projectID, "u1", "screen_view", auto, custom,
			at.Add(time.Duration(i)*time.Minute), uuid.NewString(),
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	for key, col := range clickhouse.CopiedPropertyColumns {
		for _, alias := range []string{"", "e"} {
			prefix, from := "", "events"
			if alias != "" {
				prefix, from = alias+".", "events "+alias
			}
			routed := clickhouse.PropertyExprAliased(key, alias)
			if routed != prefix+col {
				t.Fatalf("PropertyExprAliased(%q, %q) = %s, want the column %s%s", key, alias, routed, prefix, col)
			}
			mapped := clickhouse.MapPropertyExpr(key, alias)
			routedNum := clickhouse.PropertyNumericExpr(key, alias)
			mappedNum := clickhouse.MapPropertyNumericExpr(key, alias)
			query := fmt.Sprintf(`SELECT count(), countIf(%[1]s != %[2]s),
				countIf(NOT (isNotDistinctFrom(%[3]s, %[4]s) OR (isNaN(assumeNotNull(%[3]s)) AND isNaN(assumeNotNull(%[4]s)))))
				FROM %[5]s WHERE %[6]sproject_id = ?`, routed, mapped, routedNum, mappedNum, from, prefix)
			var rows, textDiffs, numberDiffs uint64
			if err := ch.Conn.QueryRow(ctx, query, projectID).Scan(&rows, &textDiffs, &numberDiffs); err != nil {
				t.Fatalf("%s (alias %q): %v", key, alias, err)
			}
			if rows != uint64(len(values)+1) || textDiffs != 0 || numberDiffs != 0 {
				t.Errorf("%s (alias %q): of %d rows, %d read other text and %d another number from %s than from the map; want %d rows, 0 and 0",
					key, alias, rows, textDiffs, numberDiffs, col, len(values)+1)
			}
		}
	}
}
