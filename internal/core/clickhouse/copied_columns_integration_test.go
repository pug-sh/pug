package clickhouse_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	chgo "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/clickhouse"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegrationCopiedKeysNumericFilters pins numeric filters on the copied
// keys to the numbers their maps store. A copied column holds text, and with
// precise_float_parsing off, ClickHouse's default before 26.7, a number's text
// can read back as another Float64: 1.7091 as 1.7090999999999998, which fails
// >= 1.7091, and 5e-324, the smallest subnormal, as 0, which fails > 0.
// 1e-323 is a control that stays positive either way. From 26.7 the default
// reads text exactly, so the test turns the setting off on every query it
// runs, or a filter reading the column would pass here, and checks first that
// the text read still goes wrong. Each event holds one number under every
// copied key, and its distinct id names that number.
func TestIntegrationCopiedKeysNumericFilters(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := chgo.Context(context.Background(), chgo.WithSettings(chgo.Settings{"precise_float_parsing": 0}))
	const projectID = "proj_copied_numeric"

	batch, err := ch.Conn.PrepareBatch(ctx, clickhouse.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	at := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	for i, n := range []float64{1.7091, 5e-324, 1e-323} {
		v := chcol.NewVariantWithType(n, "Float64")
		auto, custom := map[string]chcol.Variant{}, map[string]chcol.Variant{}
		for key := range clickhouse.CopiedPropertyColumns {
			if key[0] == '$' {
				auto[key] = v
			} else {
				custom[key] = v
			}
		}
		if err := batch.Append(clickhouse.PrepareEventInsertArgs(
			uuid.NewString(), projectID, strconv.FormatFloat(n, 'g', -1, 64), "screen_view", auto, custom,
			at.Add(time.Duration(i)*time.Minute), uuid.NewString(),
		)...); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	// The test catches a filter reading a copied column only while that read
	// goes wrong. It stops going wrong if the setting no longer reaches the
	// server, as when something wraps ctx in WithSettings again (clickhouse-go
	// replaces the whole map), or on a server that reads text exactly even with
	// it off. Either would let such a filter pass, so the test stops first.
	for key, column := range clickhouse.CopiedPropertyColumns {
		rows, err := ch.Conn.Query(ctx,
			"SELECT distinct_id, toFloat64OrNull("+column+") FROM events WHERE project_id = ?", projectID)
		if err != nil {
			t.Fatalf("read %s as Float64: %v", column, err)
		}
		read := map[string]*float64{}
		for rows.Next() {
			var id string
			var v *float64
			if err := rows.Scan(&id, &v); err != nil {
				t.Fatalf("scan: %v", err)
			}
			read[id] = v
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		_ = rows.Close()
		for id, misread := range map[string]struct {
			wrong func(float64) bool
			like  string
		}{
			"1.7091": {func(v float64) bool { return v != 1.7091 }, "1.7090999999999998"},
			"5e-324": {func(v float64) bool { return v == 0 }, "0"},
		} {
			if v := read[id]; v == nil || !misread.wrong(*v) {
				got := "NULL"
				if v != nil {
					got = strconv.FormatFloat(*v, 'g', -1, 64)
				}
				t.Fatalf("%s (%s) read the %s event's text back as %s, want a misread like %s: the text read this test guards against no longer goes wrong, so a filter reading the column would pass",
					column, key, id, got, misread.like)
			}
		}
	}

	for key := range clickhouse.CopiedPropertyColumns {
		for _, alias := range []string{"", "e"} {
			prefix, from := "", "events"
			if alias != "" {
				prefix, from = alias+".", "events "+alias
			}
			for _, tc := range []struct {
				op    commonv1.FilterOperator
				value string
				want  []string
			}{
				{commonv1.FilterOperator_FILTER_OPERATOR_GTE, "1.7091", []string{"1.7091"}},
				{commonv1.FilterOperator_FILTER_OPERATOR_GT, "0", []string{"1.7091", "1e-323", "5e-324"}},
			} {
				cond, err := clickhouse.PropertyConditionAliased(commonv1.PropertyFilter_builder{
					Property: proto.String(key),
					Operator: tc.op.Enum(),
					Value:    proto.String(tc.value),
				}.Build(), projectID, alias)
				if err != nil {
					t.Fatalf("PropertyConditionAliased(%s %s %s, %q): %v", key, tc.op, tc.value, alias, err)
				}
				query := fmt.Sprintf("SELECT %[1]sdistinct_id FROM %[2]s WHERE %[1]sproject_id = ? AND %[3]s ORDER BY %[1]sdistinct_id",
					prefix, from, cond.SQL())
				rows, err := ch.Conn.Query(ctx, query, append([]any{projectID}, cond.Args()...)...)
				if err != nil {
					t.Fatalf("%s %s %s (alias %q): %v", key, tc.op, tc.value, alias, err)
				}
				var got []string
				for rows.Next() {
					var id string
					if err := rows.Scan(&id); err != nil {
						t.Fatalf("scan: %v", err)
					}
					got = append(got, id)
				}
				if err := rows.Err(); err != nil {
					t.Fatalf("rows: %v", err)
				}
				_ = rows.Close()
				if !slices.Equal(got, tc.want) {
					t.Errorf("%s %s %s (alias %q) matched the events holding %q, want %q", key, tc.op, tc.value, alias, got, tc.want)
				}
			}
		}
	}
}

// TestIntegrationCopiedColumnsReadAsTheirMaps pins the contract that lets
// PropertyExpr read a copied column: on every row, for every value type a key
// can hold, the column holds the text the map read it replaces gives, bare
// and under a table alias. Each event carries the same value under every
// copied key, each in the map its key belongs to. Numeric reads keep to the
// maps (TestIntegrationCopiedKeysNumericFilters).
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
		typed(5e-324, "Float64"),
		typed(1e-323, "Float64"),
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
			query := fmt.Sprintf("SELECT count(), countIf(%s != %s) FROM %s WHERE %sproject_id = ?", routed, mapped, from, prefix)
			var rows, diffs uint64
			if err := ch.Conn.QueryRow(ctx, query, projectID).Scan(&rows, &diffs); err != nil {
				t.Fatalf("%s (alias %q): %v", key, alias, err)
			}
			if rows != uint64(len(values)+1) || diffs != 0 {
				t.Errorf("%s (alias %q): of %d rows, %d read other text from %s than from the map; want %d rows and 0",
					key, alias, rows, diffs, col, len(values)+1)
			}
		}
	}
}

// SELECT * leaves out the events columns ClickHouse computes, MATERIALIZED and ALIAS ones, so
// EventColumns names each of them after the star: a query reading one from rows selected with
// EventColumns finds it there, and a column added to events without it fails here.
func TestIntegrationEventColumnsNameComputedColumns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	rows, err := ch.Conn.Query(ctx, `SELECT name FROM system.columns
		WHERE database = currentDatabase() AND table = 'events' AND default_kind IN ('MATERIALIZED', 'ALIAS')
		ORDER BY name`)
	if err != nil {
		t.Fatalf("read the columns of events: %v", err)
	}
	defer func() { _ = rows.Close() }()
	want := []string{"*"}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		want = append(want, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the columns of events: %v", err)
	}
	if len(want) == 1 {
		t.Fatal("events has no MATERIALIZED or ALIAS column, want migration 020's copies")
	}
	if got := clickhouse.EventColumns(); !slices.Equal(got, want) {
		t.Errorf("EventColumns() = %v, want %v", got, want)
	}
}
