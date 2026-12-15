package clickhouse_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	chgo "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/events"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestIntegrationBucketedMaps reads events the ways pug does, merges January's
// parts so that migration 023's settings write their property maps in buckets,
// and reads again. An insight, an explorer page, an activity feed, the rows a
// rebuild of the numeric rollup would write and the maps themselves, keys in
// order, must come back unchanged. An erasure's delete then rewrites the merged
// part and must remove one person's rows and nothing else.
// A part an insert writes holds its maps without buckets, so merges wait until
// the first reads are done, and February, never merged, stays as inserted.
func TestIntegrationBucketedMaps(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	const projectID = "proj_bucketed_maps"
	const feedPerson, erased = "bm_u1", "bm_u2"
	people := []string{feedPerson, erased, "bm_u3"}

	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if err := ch.Conn.Exec(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(t, "SYSTEM STOP MERGES events")
	t.Cleanup(func() { _ = ch.Conn.Exec(context.Background(), "SYSTEM START MERGES events") })

	// Three January batches, a part each, and one February batch, its
	// partition's only part. Every map holds a value of each of the five
	// Variant types; a purchase adds an amount, Float64 or Int64, and a plan.
	// One event has an empty custom map and one has 40 custom keys. Amounts are
	// whole or halves, so their sum is exact in any order.
	typed := func(v any, typ string) chcol.Variant { return chcol.NewVariantWithType(v, typ) }
	fiveTypes := func(prefix string, i int, at time.Time) map[string]chcol.Variant {
		return map[string]chcol.Variant{
			prefix + "str":   typed(fmt.Sprintf("value %d", i), "String"),
			prefix + "int":   typed(int64(i*1000), "Int64"),
			prefix + "float": typed(float64(i)+0.25, "Float64"),
			prefix + "bool":  typed(i%2 == 0, "Bool"),
			prefix + "time":  typed(at.Add(-time.Duration(i)*time.Second), "DateTime64(3)"),
		}
	}
	const emptyCustom, wideCustom = 6, 27
	jan, feb := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
	var proRevenue float64
	eventsOf := map[string]int{}
	for _, batch := range [][2]int{{0, 20}, {20, 40}, {40, 60}, {60, 70}} {
		b, err := ch.Conn.PrepareBatch(ctx, clickhouse.EventsInsertStmt)
		if err != nil {
			t.Fatalf("prepare batch: %v", err)
		}
		for i := batch[0]; i < batch[1]; i++ {
			at := jan.Add(time.Duration(i) * 9 * time.Hour)
			if i >= 60 {
				at = feb.Add(time.Duration(i-60) * 11 * time.Hour)
			}
			person := people[i%len(people)]
			eventsOf[person]++
			kind, custom := "page_view", fiveTypes("bm_", i, at)
			extra := i % 7
			if i == wideCustom {
				extra = 35
			}
			for k := range extra {
				custom[fmt.Sprintf("bm_extra_%02d", k)] = typed(int64(k), "Int64")
				if k%2 == 1 {
					custom[fmt.Sprintf("bm_extra_%02d", k)] = typed(fmt.Sprintf("extra %d", k), "String")
				}
			}
			switch {
			case i == emptyCustom:
				custom = map[string]chcol.Variant{}
			case i%4 == 0:
				kind = "purchase"
				amount, value := typed(int64(i*10), "Int64"), float64(i*10)
				if i%8 == 0 {
					amount, value = typed(float64(i)+0.5, "Float64"), float64(i)+0.5
				}
				plan := "pro"
				if (i/4)%3 == 2 {
					plan = "free"
				} else {
					proRevenue += value
				}
				custom["amount"], custom["plan"] = amount, typed(plan, "String")
			}
			if err := b.Append(clickhouse.PrepareEventInsertArgs(
				uuid.NewString(), projectID, person, kind, fiveTypes("$bm_", i, at), custom, at, uuid.NewString(),
			)...); err != nil {
				t.Fatalf("append: %v", err)
			}
		}
		if err := b.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	const total = 70

	window := commonv1.TimeRange_builder{
		From: timestamppb.New(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		To:   timestamppb.New(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)),
	}.Build()
	// The plan filter keeps the insight on raw events whatever rollups exist.
	revenue := insightsv1.QueryRequest_builder{
		Spec: insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
				Event: commonv1.EventFilter_builder{
					Kind: proto.String("purchase"),
					Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
						Property: proto.String("plan"),
						Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
						Value:    proto.String("pro"),
					}.Build()},
				}.Build(),
				Aggregation:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
				AggregationProperty: proto.String("amount"),
			}.Build()},
		}.Build(),
		TimeRange:   window,
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
	executor, reader, now := insights.NewExecutor(ch.Conn), events.NewReader(ch.Conn), time.Now()

	type eventMaps struct{ person, maps string }
	readMaps := func(t *testing.T) []eventMaps {
		t.Helper()
		rows, err := ch.Conn.Query(ctx, `SELECT distinct_id,
				concat(toString(event_id), ' ', toString(auto_properties), ' ', toString(custom_properties))
			FROM events WHERE project_id = ? ORDER BY event_id`, projectID)
		if err != nil {
			t.Fatalf("read maps: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var out []eventMaps
		for rows.Next() {
			var m eventMaps
			if err := rows.Scan(&m.person, &m.maps); err != nil {
				t.Fatalf("scan maps: %v", err)
			}
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read maps: %v", err)
		}
		return out
	}
	// readNumeric runs the numeric rollup's view query over the stored events, as
	// a rebuild does. It reads the names and the values of custom_properties as
	// two columns, so a part that returned them in different orders would put one
	// property's values under another's name.
	readNumeric := func(t *testing.T) []string {
		t.Helper()
		var query string
		if err := ch.Conn.QueryRow(ctx, `SELECT as_select FROM system.tables
			WHERE database = currentDatabase() AND name = ?`, rollup30m.Numeric.View()).Scan(&query); err != nil {
			t.Fatalf("read the numeric rollup's query: %v", err)
		}
		rows, err := ch.Conn.Query(ctx, "SELECT toString(tuple(*)) AS row FROM ("+query+") WHERE project_id = ? ORDER BY row", projectID)
		if err != nil {
			t.Fatalf("read the numeric rollup's rows: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatalf("scan the numeric rollup's rows: %v", err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read the numeric rollup's rows: %v", err)
		}
		return out
	}
	type reads struct {
		insight  *insightsv1.QueryResponse
		explorer []events.Event
		feed     []events.Event
		numeric  []string
		maps     []eventMaps
	}
	read := func(t *testing.T) reads {
		t.Helper()
		// The insight asks for ClickHouse's query cache, and an answer from the
		// cache would compare nothing, so each read is tagged apart.
		uncached := chgo.Context(ctx, chgo.WithSettings(chgo.Settings{"query_cache_tag": uuid.NewString()}))
		insight, err := insights.ExecuteQuery(uncached, executor, projectID, revenue, now)
		if err != nil {
			t.Fatalf("insight: %v", err)
		}
		explorer, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
			ProjectID: projectID, TimeRange: window, PageSize: 100,
		})
		if err != nil {
			t.Fatalf("explorer: %v", err)
		}
		feed, _, err := reader.GetActivityFeed(ctx, events.ActivityFeedParams{
			ProjectID: projectID, DistinctID: feedPerson, TimeRange: window, PageSize: 100,
		})
		if err != nil {
			t.Fatalf("activity feed: %v", err)
		}
		return reads{insight, explorer, feed, readNumeric(t), readMaps(t)}
	}

	// partitions counts, per partition, the active parts' property maps held
	// in buckets, which a buckets_info substream marks, and those that are not.
	type layout struct{ bucketed, plain uint64 }
	partitions := func(t *testing.T) map[string]layout {
		t.Helper()
		rows, err := ch.Conn.Query(ctx, `SELECT partition,
				countIf(has(substreams, concat(column, '.buckets_info'))),
				countIf(NOT has(substreams, concat(column, '.buckets_info')))
			FROM system.parts_columns
			WHERE database = currentDatabase() AND table = 'events' AND active
				AND column IN ('auto_properties', 'custom_properties')
			GROUP BY partition`)
		if err != nil {
			t.Fatalf("read parts: %v", err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]layout{}
		for rows.Next() {
			var partition string
			var l layout
			if err := rows.Scan(&partition, &l.bucketed, &l.plain); err != nil {
				t.Fatalf("scan parts: %v", err)
			}
			out[partition] = l
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read parts: %v", err)
		}
		return out
	}

	before := read(t)
	var revenueRead float64
	for _, s := range before.insight.GetTrends().GetSeries() {
		for _, p := range s.GetPoints() {
			revenueRead += p.GetValue()
		}
	}
	switch {
	case revenueRead != proRevenue:
		t.Fatalf("pro revenue = %v, want %v", revenueRead, proRevenue)
	case len(before.explorer) != total || len(before.maps) != total:
		t.Fatalf("read %d events in the explorer and %d maps, want %d of each", len(before.explorer), len(before.maps), total)
	case len(before.feed) != eventsOf[feedPerson]:
		t.Fatalf("activity feed holds %d events, want %d", len(before.feed), eventsOf[feedPerson])
	case len(before.numeric) <= total:
		t.Fatalf("the numeric rollup's query gives %d rows, want each event's own and its numeric properties'", len(before.numeric))
	}
	customSizes := map[int]int{}
	for _, e := range before.explorer {
		customSizes[len(e.CustomProperties)]++
	}
	if customSizes[0] != 1 || customSizes[40] != 1 {
		t.Fatalf("events by custom map size = %v, want one empty and one of 40 keys", customSizes)
	}
	if got := partitions(t); got["202601"].bucketed+got["202602"].bucketed != 0 ||
		got["202601"].plain == 0 || got["202602"].plain == 0 {
		t.Fatalf("before the merge, parts' maps by partition = %+v, want every part as inserted, without buckets", got)
	}

	exec(t, "SYSTEM START MERGES events")
	exec(t, "OPTIMIZE TABLE events PARTITION 202601 FINAL")
	got := partitions(t)
	if jan := got["202601"]; jan.bucketed == 0 || jan.plain != 0 {
		t.Fatalf("January's parts are bucketed: %d maps in buckets, %d without; want every one in buckets", jan.bucketed, jan.plain)
	}
	if feb := got["202602"]; feb.bucketed != 0 || feb.plain == 0 {
		t.Fatalf("February's parts are as inserted: %d maps in buckets, %d without; want none in buckets", feb.bucketed, feb.plain)
	}

	after := read(t)
	if !proto.Equal(after.insight, before.insight) {
		t.Errorf("insight after the merge:\n%v\nwant:\n%v", after.insight, before.insight)
	}
	if !reflect.DeepEqual(after.explorer, before.explorer) {
		t.Errorf("explorer page after the merge differs:\n%+v\nwant:\n%+v", after.explorer, before.explorer)
	}
	if !reflect.DeepEqual(after.feed, before.feed) {
		t.Errorf("activity feed after the merge differs:\n%+v\nwant:\n%+v", after.feed, before.feed)
	}
	if i := firstDifference(after.numeric, before.numeric); i >= 0 {
		t.Errorf("the numeric rollup's rows after the merge differ from row %d of %d:\n%s\nwant:\n%s",
			i, len(before.numeric), nth(after.numeric, i), nth(before.numeric, i))
	}
	if i := firstDifference(after.maps, before.maps); i >= 0 {
		t.Errorf("maps after the merge differ from row %d of %d:\n%v\nwant:\n%v", i, len(before.maps), nth(after.maps, i), nth(before.maps, i))
	}

	// The delete erasure queues for one person (deleteStatement in
	// internal/core/erasure/sql.go), which rewrites both partitions' parts.
	// Erasure queues it with mutations_sync = 0 and finds it again by its
	// marker; mutations_sync = 2 makes the test wait for it instead.
	exec(t, "ALTER TABLE events DELETE WHERE project_id IN (?) AND distinct_id IN (?)"+
		" AND (project_id, distinct_id) IN ((?, ?)) AND 'erasure:bucketed-maps:0' != ''"+
		" SETTINGS mutations_sync = 2", projectID, erased, projectID, erased)
	want := slices.DeleteFunc(slices.Clone(before.maps), func(m eventMaps) bool { return m.person == erased })
	if len(want) != total-eventsOf[erased] {
		t.Fatalf("%d maps left to keep, want %d", len(want), total-eventsOf[erased])
	}
	if erasedRead := readMaps(t); !slices.Equal(erasedRead, want) {
		i := firstDifference(erasedRead, want)
		t.Errorf("maps after erasing %s differ from row %d of %d:\n%v\nwant:\n%v", erased, i, len(want), nth(erasedRead, i), nth(want, i))
	}
}

// firstDifference returns the first index at which got and want differ, or -1.
func firstDifference[T comparable](got, want []T) int {
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || got[i] != want[i] {
			return i
		}
	}
	return -1
}

// nth returns s[i], or the zero value when s is shorter.
func nth[T any](s []T, i int) T {
	var zero T
	if i < 0 || i >= len(s) {
		return zero
	}
	return s[i]
}
