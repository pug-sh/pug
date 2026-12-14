package rollup30m_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/testutil"
)

func i64(v int64) chcol.Variant    { return chcol.NewVariantWithType(v, "Int64") }
func f64(v float64) chcol.Variant  { return chcol.NewVariantWithType(v, "Float64") }
func text(v string) chcol.Variant  { return chcol.NewVariantWithType(v, "String") }
func boolean(v bool) chcol.Variant { return chcol.NewVariantWithType(v, "Bool") }

// props makes a property map from keys and values in turn.
func props(kv ...any) map[string]chcol.Variant {
	m := map[string]chcol.Variant{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1].(chcol.Variant)
	}
	return m
}

// typed is an event whose custom properties keep the types ingest stores.
type typed struct {
	kind   string
	at     string
	bot    bool
	custom map[string]chcol.Variant
}

// insertTyped inserts events in one batch, as ingestion writes them.
func insertTyped(ctx context.Context, t *testing.T, conn driver.Conn, project string, events ...typed) {
	t.Helper()
	if err := insertTypedErr(ctx, conn, project, events...); err != nil {
		t.Fatalf("insert: %v", err)
	}
}

// insertTypedErr is insertTyped for a goroutine other than the test's, which
// must not end the test.
func insertTypedErr(ctx context.Context, conn driver.Conn, project string, events ...typed) error {
	batch, err := conn.PrepareBatch(ctx, chq.EventsInsertStmt)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	defer func() { _ = batch.Abort() }()
	for _, e := range events {
		occur, err := time.Parse(time.RFC3339, e.at)
		if err != nil {
			return err
		}
		var auto map[string]chcol.Variant
		if e.bot {
			auto = props("$bot", boolean(true))
		}
		if err := batch.Append(chq.PrepareEventInsertArgs(
			uuid.NewString(), project, "u1", e.kind, auto, e.custom, occur, uuid.NewString(),
		)...); err != nil {
			return fmt.Errorf("append: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("send: %w", err)
	}
	return nil
}

// numericRow is one key of the numeric rollup, with its four aggregates.
type numericRow struct {
	bucket         time.Time
	kind, property string
	bot            uint8
	cnt            uint64
	sum, min, max  float64
}

// aggregates reads every key's rows of the numeric rollup the way insights
// does, adding them up again, in NumericKeys order.
const aggregates = "sum(cnt), sum(value_sum), min(value_min), max(value_max)"

// numericRows runs query, which selects NumericKeys and then aggregates.
func numericRows(ctx context.Context, t *testing.T, conn driver.Conn, query string, args ...any) []numericRow {
	t.Helper()
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []numericRow
	for rows.Next() {
		var r numericRow
		var project string
		if err := rows.Scan(&project, &r.bucket, &r.kind, &r.property, &r.bot, &r.cnt, &r.sum, &r.min, &r.max); err != nil {
			t.Fatalf("scan: %v", err)
		}
		r.bucket = r.bucket.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// sameRows reports whether a and b hold the same rows in order, with buckets
// compared as instants.
func sameRows(a, b []numericRow) bool {
	return slices.EqualFunc(a, b, func(x, y numericRow) bool {
		if !x.bucket.Equal(y.bucket) {
			return false
		}
		x.bucket, y.bucket = time.Time{}, time.Time{}
		return x == y
	})
}

// tableRows reads project's rows of the numeric rollup for the given
// properties, the event rows among them when named. The names are the test's
// own, so they are written into the query.
func tableRows(ctx context.Context, t *testing.T, conn driver.Conn, project string, properties ...string) []numericRow {
	t.Helper()
	return numericRows(ctx, t, conn,
		"SELECT "+rollup30m.NumericKeys+", "+aggregates+" FROM "+rollup30m.NumericTable+
			" WHERE project_id = ? AND property IN ('"+strings.Join(properties, "', '")+"')"+
			" GROUP BY "+rollup30m.NumericKeys+" ORDER BY "+rollup30m.NumericKeys,
		project)
}

// TestIntegration_NumericRollupHoldsEachValue writes a bucket of play events
// whose dur is stored as each type ingest keeps, one play without dur, and a tap
// without it. Each kind gets an event row counting all its events, and play a
// dur row counting and aggregating the values that read as numbers: Int64 7,
// Float64 2.5 and String "3", but not String "abc" or Bool true. A backfill
// writes the same rows as the view.
func TestIntegration_NumericRollupHoldsEachValue(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	for _, path := range []string{"view", "backfill"} {
		t.Run(path, func(t *testing.T) {
			ch := testutil.SetupClickHouse(t)
			ctx := context.Background()
			db := open(t, ch)
			const project = "proj_values"

			if path == "backfill" {
				if err := rollup30m.Numeric.Drop(ctx, db); err != nil {
					t.Fatalf("Drop: %v", err)
				}
			}
			insertTyped(ctx, t, ch.Conn, project,
				typed{kind: "play", at: "2026-12-01T08:01:00Z", custom: props("dur", i64(7))},
				typed{kind: "play", at: "2026-12-01T08:02:00Z", custom: props("dur", f64(2.5))},
				typed{kind: "play", at: "2026-12-01T08:03:00Z", custom: props("dur", text("3"))},
				typed{kind: "play", at: "2026-12-01T08:04:00Z", custom: props("dur", text("abc"))},
				typed{kind: "play", at: "2026-12-01T08:05:00Z", custom: props("dur", boolean(true))},
				typed{kind: "play", at: "2026-12-01T08:06:00Z"},
				typed{kind: "tap", at: "2026-12-01T08:07:00Z"},
			)
			if path == "backfill" {
				if err := rollup30m.Numeric.Build(ctx, db, rollup30m.Options{
					Wait: func(context.Context, time.Time) error { return nil },
				}); err != nil {
					t.Fatalf("Build: %v", err)
				}
			}

			b := at(t, "2026-12-01T08:00:00Z")
			want := []numericRow{
				{bucket: b, kind: "play", property: rollup30m.EventRowProperty, cnt: 6},
				{bucket: b, kind: "play", property: "dur", cnt: 3, sum: 12.5, min: 2.5, max: 7},
				{bucket: b, kind: "tap", property: rollup30m.EventRowProperty, cnt: 1},
			}
			got := numericRows(ctx, t, ch.Conn,
				"SELECT "+rollup30m.NumericKeys+", "+aggregates+" FROM "+rollup30m.NumericTable+
					" WHERE project_id = ? GROUP BY "+rollup30m.NumericKeys+" ORDER BY "+rollup30m.NumericKeys, project)
			if !sameRows(got, want) {
				t.Errorf("rows:\n%+v\nwant:\n%+v", got, want)
			}
		})
	}
}

// TestIntegration_NumericEdgeColumnsMatchTheView pins NumericEdgeColumns to the
// view: over the same events, the edge read's event rows and a property's rows
// equal the table's, key for key. The events span two buckets, two kinds and a
// bot, and carry dur and a property whose name holds a dot and a dash. Their
// values are integers and binary fractions, which add exactly in any order.
func TestIntegration_NumericEdgeColumnsMatchTheView(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const project = "proj_edge"

	insertTyped(ctx, t, ch.Conn, project,
		typed{kind: "play", at: "2026-12-01T08:10:00Z", custom: props("dur", i64(4), "load.time-ms", f64(1.25))},
		typed{kind: "play", at: "2026-12-01T08:20:00Z", custom: props("dur", f64(2.5))},
		typed{kind: "play", at: "2026-12-01T08:25:00Z", custom: props("dur", text("abc"))},
		typed{kind: "tap", at: "2026-12-01T08:15:00Z", custom: props("dur", i64(-3))},
		typed{kind: "play", at: "2026-12-01T08:40:00Z", custom: props("dur", text("8"), "load.time-ms", text("0.5"))},
		typed{kind: "play", at: "2026-12-01T08:50:00Z", bot: true, custom: props("dur", f64(0.5))},
		typed{kind: "play", at: "2026-12-01T08:55:00Z"},
		typed{kind: "tap", at: "2026-12-01T08:35:00Z"},
	)

	for _, p := range []string{"dur", "load.time-ms"} {
		t.Run(p, func(t *testing.T) {
			events, values, hasValue := rollup30m.NumericEdgeColumns(p)
			keys := rollup30m.NumericKeys
			edge := numericRows(ctx, t, ch.Conn,
				"SELECT "+keys+", "+aggregates+" FROM ("+
					"SELECT "+events+" FROM events WHERE project_id = ? GROUP BY "+keys+
					" UNION ALL SELECT "+values+" FROM events WHERE project_id = ? AND "+hasValue+" GROUP BY "+keys+
					") GROUP BY "+keys+" ORDER BY "+keys,
				project, project)
			table := tableRows(ctx, t, ch.Conn, project, rollup30m.EventRowProperty, p)
			if len(table) == 0 {
				t.Fatal("the table holds no rows")
			}
			if !sameRows(edge, table) {
				t.Errorf("edge rows:\n%+v\ntable rows:\n%+v", edge, table)
			}
		})
	}
}
