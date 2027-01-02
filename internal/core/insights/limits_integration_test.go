package insights

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// marked returns an executor like e whose queries logged finds by mark.
func marked(e *Executor, mark string) *Executor {
	return e.with(clickhouse.Settings{"log_comment": mark})
}

// loggedQuery is a query ClickHouse finished, and the settings it ran under.
type loggedQuery struct {
	sql      string
	settings map[string]string
}

func logged(t *testing.T, conn driver.Conn, mark string) []loggedQuery {
	t.Helper()
	if err := conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(t.Context(), `SELECT query, Settings FROM system.query_log
		WHERE type = 'QueryFinish' AND log_comment = ? ORDER BY event_time_microseconds`, mark)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var queries []loggedQuery
	for rows.Next() {
		var q loggedQuery
		if err := rows.Scan(&q.sql, &q.settings); err != nil {
			t.Fatal(err)
		}
		queries = append(queries, q)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return queries
}

// wantLimits checks what q may use, and that ClickHouse itself stops it within timeout and the 5
// seconds WithTimeLimit adds.
func wantLimits(t *testing.T, q loggedQuery, timeout time.Duration) {
	t.Helper()
	spill := "3221225472"
	if strings.Contains(q.sql, "max_bytes_before_external_group_by = 1073741824") {
		spill = "1073741824" // the statement's own
	}
	for name, want := range map[string]string{
		"max_memory_usage":                          "4294967296",
		"max_bytes_before_external_group_by":        spill,
		"max_bytes_before_external_sort":            spill,
		"max_bytes_ratio_before_external_group_by":  "0.75",
		"max_bytes_ratio_before_external_sort":      "0",
		"max_temporary_data_on_disk_size_for_query": "5368709120",
	} {
		if got := q.settings[name]; got != want {
			t.Errorf("%s = %q, want %s, on\n%s", name, got, want, q.sql)
		}
	}
	most := timeout + 5*time.Second
	if seconds, err := strconv.Atoi(q.settings["max_execution_time"]); err != nil || seconds < 1 || time.Duration(seconds)*time.Second > most {
		t.Errorf("max_execution_time = %q, want at most %s, on\n%s", q.settings["max_execution_time"], most, q.sql)
	}
}

func TestIntegration_EveryQueryHasItsLimits(t *testing.T) {
	svc, conn := newStoredOnClickHouse(t)
	// A request has a span, which goes to ClickHouse in the same context as the limits.
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}}))
	mark := uuid.NewString()
	svc.executor = marked(svc.executor, mark)
	testutil.InsertEvents(ctx, t, conn.Conn, view("ada", "IN", uuid.NewString(), storedNow.AddDate(0, 0, -1)))

	asks := map[string]func() error{
		"Cores":           func() error { _, err := svc.Cores(ctx); return err },
		"GetFilterSchema": func() error { _, err := svc.GetFilterSchema(ctx, "proj", "view", nil); return err },
		"GetPropertyValues": func() error {
			_, err := svc.GetPropertyValues(ctx, "proj", "$country", "view", commonv1.PropertySource_PROPERTY_SOURCE_AUTO)
			return err
		},
		"SegmentUsers": func() error {
			sql, args, err := BuildSegmentUsersQuery(insightsv1.SegmentUsersRequest_builder{
				TimeRange: total(storedNow, 0).GetTimeRange(),
			}.Build(), "proj")
			if err != nil {
				return err
			}
			_, err = svc.executor.QueryStringColumn(ctx, "proj", sql, args)
			return err
		},
	}
	for name, spec := range everyInsight() {
		asks[name] = func() error { _, err := svc.Query(ctx, "proj", askAt(storedNow, spec), storedNow); return err }
	}
	for _, name := range []string{"CountWindows", "CountDimensions", "DailyCounts", "NewestEvent"} {
		asks[name] = func() error { return executorQueries(svc.executor)[name](ctx) }
	}
	for name, ask := range asks {
		if err := ask(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	queries := logged(t, conn.Conn, mark)
	if sent := int(conn.n.Load()); len(queries) != sent || sent < len(asks) {
		t.Errorf("found %d queries of %d sent, for %d questions", len(queries), sent, len(asks))
	}
	for _, q := range queries {
		wantLimits(t, q, queryTimeout)
	}
}

// Each of these returns a row before it hits its limit, and goes on for minutes or gigabytes
// without one.
func TestIntegration_AQueryStopsAtItsLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	conn := testutil.SetupClickHouse(t).Conn
	for name, tc := range map[string]struct {
		timeout  time.Duration
		settings clickhouse.Settings
		sql      string
		want     error
	}{
		"time": {
			timeout: time.Second,
			sql:     "SELECT toString(sleepEachRow(0.1)) FROM system.numbers SETTINGS max_block_size = 1",
			want:    errTooSlow,
		},
		"time, while ClickHouse reports no progress": {
			timeout:  time.Second,
			settings: clickhouse.Settings{"interactive_delay": time.Hour.Microseconds()},
			sql:      "SELECT toString(sleepEachRow(0.1)) FROM system.numbers SETTINGS max_block_size = 1",
			want:     errOutOfTime,
		},
		"memory": {
			timeout: queryTimeout,
			// The rest is what ClickHouse lets a thread use without counting it.
			settings: clickhouse.Settings{"max_memory_usage": 100 << 20, "max_untracked_memory": 0},
			sql: `SELECT 'first' UNION ALL
				SELECT toString(length(groupArray(number))) FROM numbers(1000000000)`,
			want: errTooMuchMemory,
		},
		"temporary files": {
			timeout:  queryTimeout,
			settings: clickhouse.Settings{"max_bytes_before_external_group_by": 1 << 20, "max_temporary_data_on_disk_size_for_query": 1 << 20},
			sql: `SELECT 'first' UNION ALL
				SELECT toString(count()) FROM (SELECT number FROM numbers(1000000000) GROUP BY number)`,
			want: errTooMuchMemory,
		},
	} {
		t.Run(name, func(t *testing.T) {
			mark := uuid.NewString()
			executor := marked(NewExecutor(conn), mark).with(tc.settings)
			executor.ch.timeout, executor.ch.patience = tc.timeout, tc.timeout // any word from ClickHouse ends the silence
			seen := 0
			err := executor.ch.eachRow(t.Context(), "test", "proj", tc.sql, nil, func(driver.Rows) error { seen++; return nil })
			if !errors.Is(err, tc.want) || seen == 0 {
				t.Errorf("after %d rows: %v, want %v after the first", seen, err, tc.want)
			}
			values, err := executor.QueryStringColumn(t.Context(), "proj", tc.sql, nil)
			if !errors.Is(err, tc.want) || values != nil {
				t.Errorf("QueryStringColumn = %v, %v; want no values and %v", values, err, tc.want)
			}

			// ClickHouse has to stop too, not only this side.
			var running uint64
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				if err := conn.QueryRow(t.Context(), "SELECT count() FROM system.processes WHERE Settings['log_comment'] = ?", mark).Scan(&running); err != nil {
					t.Fatal(err)
				}
				if running == 0 {
					return
				}
			}
			t.Errorf("%d of the queries still run", running)
		})
	}
}

// ClickHouse goes to temporary files at the lowest of several thresholds, and a new release can
// count one of them differently. The settings pug sends don't show that, only a query does.
func TestIntegration_AQueryStaysInMemoryToThreeQuartersOfItsLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	conn := testutil.SetupClickHouse(t).Conn
	const limit = 400 << 20
	mark := uuid.NewString()
	// The more threads, the more memory, so it says how many.
	if _, err := marked(NewExecutor(conn, WithMaxMemoryUsage(limit)), mark).QueryStringColumn(t.Context(), "proj", `
		SELECT toString(sum(c + s + m)) FROM (
			SELECT count() AS c, sum(number) AS s, max(number) AS m FROM numbers_mt(8000000) GROUP BY number
		) SETTINGS max_threads = 4, max_threads_min_free_memory_per_thread = 0`, nil); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(t.Context(), "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var peak, files uint64
	if err := conn.QueryRow(t.Context(), `SELECT memory_usage, ProfileEvents['ExternalAggregationWritePart']
		FROM system.query_log WHERE type = 'QueryFinish' AND log_comment = ?`, mark).Scan(&peak, &files); err != nil {
		t.Fatal(err)
	}
	if files != 0 {
		t.Errorf("it wrote %d temporary files at %d MiB of its %d, want none before %d", files, peak>>20, limit>>20, limit/4*3>>20)
	}
	if peak < limit/2 || peak > limit/4*3 {
		t.Errorf("it used %d MiB, want between %d and %d, or this test shows nothing", peak>>20, limit/2>>20, limit/4*3>>20)
	}
}

// spillingConn has each query go to temporary files from its first byte on. A threshold in the query itself wins over the
// connection's settings, so it is changed there.
type spillingConn struct{ driver.Conn }

var ownThreshold = regexp.MustCompile(`(max_bytes_before_external_(?:group_by|sort)) = \d+`)

func (c spillingConn) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	return c.Conn.Query(ctx, ownThreshold.ReplaceAllString(sql, "$1 = 1"), args...)
}

// A chart too big for memory goes on in temporary files, and has to come out the same.
func TestIntegration_SpillingChangesNoAnswer(t *testing.T) {
	svc, conn := newStoredOnClickHouse(t)
	ctx := t.Context()
	var events []testutil.Event
	for s := range 300 {
		// Thirty visits run at once each day, so the events of one lie far apart.
		session, at := uuid.NewString(), storedNow.Add(-time.Duration(s/30+1)*24*time.Hour+time.Duration(s%30)*time.Second)
		for step := range 2 + s%4 {
			e := view(fmt.Sprintf("user-%d", s%40), "IN", session, at.Add(time.Duration(step)*time.Minute))
			e.Kind = []string{"view", "cart", "view", "buy"}[(s+step)%4]
			events = append(events, e)
		}
	}
	testutil.InsertEvents(ctx, t, conn.Conn, events...)

	event := func(kind string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()
	}
	for name, spec := range map[string]*insightsv1.InsightQuerySpec{
		"session stats": everyInsight()[insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS.String()],
		"a user flow":   everyInsight()[insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.String()],
		"paths between two events": insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(),
			UserFlow:    insightsv1.UserFlowQuery_builder{After: event("view"), Before: event("buy")}.Build(),
		}.Build(),
	} {
		t.Run(name, func(t *testing.T) {
			ask := func(e *Executor) *insightsv1.QueryResponse {
				t.Helper()
				resp, err := ExecuteQuery(ctx, e, "proj", askAt(storedNow, spec), storedNow)
				if err != nil {
					t.Fatal(err)
				}
				return resp
			}
			mark := uuid.NewString()
			inMemory := ask(svc.executor)
			spilled := ask(marked(NewExecutor(spillingConn{conn}), mark).with(clickhouse.Settings{
				"max_bytes_before_external_group_by": 1, "max_bytes_before_external_sort": 1,
				// So few rows would stay in memory all the same.
				"group_by_two_level_threshold": 1, "min_external_sort_block_bytes": 0,
				// Each block of rows goes into files of its own, so a visit is in several.
				"max_block_size": 20, "enable_reads_from_query_cache": 0,
			}))
			if !proto.Equal(spilled, inMemory) || proto.Size(inMemory) < 100 {
				t.Errorf("spilled   = %v\nin memory = %v", spilled, inMemory)
			}
			var files uint64
			if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
				t.Fatal(err)
			}
			if err := conn.QueryRow(ctx, `SELECT sum(ProfileEvents['ExternalAggregationWritePart'] + ProfileEvents['ExternalSortWritePart'])
				FROM system.query_log WHERE type = 'QueryFinish' AND log_comment = ?`, mark).Scan(&files); err != nil {
				t.Fatal(err)
			}
			if files == 0 {
				t.Error("nothing went to temporary files, so this compared a query with itself")
			}
		})
	}
}

// What stands inside if, multiIf, AND or OR is worked out again for each place that uses it, unless the query turns that
// off. The stages of the paths use each other many times, so one of these around them multiplies what they take.
func TestIntegration_PathsAreWorkedOutOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	conn, ctx := testutil.SetupClickHouse(t).Conn, t.Context()
	var events []testutil.Event
	for person := range 40 {
		session, at := uuid.NewString(), storedNow.Add(-time.Duration(person+1)*time.Hour)
		for step, kind := range []string{"view", "help", "cart", "help", "buy", "view"} {
			e := view(fmt.Sprintf("user-%d", person), "IN", session, at.Add(time.Duration(step)*time.Minute))
			e.Kind = kind
			events = append(events, e)
		}
	}
	testutil.InsertEvents(ctx, t, conn, events...)

	event := func(kind string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()
	}
	for name, flow := range map[string]*insightsv1.UserFlowQuery{
		"from the start": insightsv1.UserFlowQuery_builder{}.Build(),
		"after":          insightsv1.UserFlowQuery_builder{After: event("view")}.Build(),
		"before":         insightsv1.UserFlowQuery_builder{Before: event("buy")}.Build(),
		"between":        insightsv1.UserFlowQuery_builder{After: event("view"), Before: event("buy")}.Build(),
		"never arrived":  insightsv1.UserFlowQuery_builder{After: event("buy"), Before: event("cart"), DidNotArrive: proto.Bool(true)}.Build(),
	} {
		t.Run(name, func(t *testing.T) {
			// How many functions ClickHouse ran for an answer. A query's own settings win over these.
			functions := func(settings clickhouse.Settings) (ran uint64) {
				t.Helper()
				mark := uuid.NewString()
				settings["max_threads"], settings["enable_reads_from_query_cache"] = 1, 0
				spec := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW.Enum(), UserFlow: flow}.Build()
				resp, err := ExecuteQuery(ctx, marked(NewExecutor(conn), mark).with(settings), "proj", askAt(storedNow, spec), storedNow)
				if err != nil {
					t.Fatal(err)
				}
				if len(resp.GetUserFlow().GetLinks()) == 0 {
					t.Fatal("the answer has no paths, so this test shows nothing")
				}
				if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
					t.Fatal(err)
				}
				if err := conn.QueryRow(ctx, `SELECT sum(ProfileEvents['FunctionExecute'])
					FROM system.query_log WHERE type = 'QueryFinish' AND log_comment = ?`, mark).Scan(&ran); err != nil {
					t.Fatal(err)
				}
				return ran
			}
			once := functions(clickhouse.Settings{"short_circuit_function_evaluation": "disable"})
			if got := functions(clickhouse.Settings{}); got > once*5/4 {
				t.Errorf("it ran %d functions, and %d with every branch worked out once", got, once)
			}
		})
	}
}
