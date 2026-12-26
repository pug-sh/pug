package insights

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TrendRow is a single time-bucketed aggregate value of one of the request's events, with its
// kind and optional breakdowns. All trends queries (single-event, multi-event, with/without
// breakdowns) produce this row type.
type TrendRow struct {
	Time       time.Time
	EventIndex int32
	EventKind  string
	Breakdowns []string
	Value      float64
}

// FunnelRow is a single funnel step aggregate for one breakdown combination.
// Timing is nil for step 0 (entry step has no conversion time) and when timing is not requested.
type FunnelRow struct {
	StepIndex  int64
	EventKind  string
	Breakdowns []string
	Value      float64
	Timing     *StepTiming
}

// StepTiming holds the conversion-time statistics for one funnel step relative to the previous one.
// Instances produced by ComputeFunnelTiming have Distribution of length len(funnelTimingBuckets);
// callers constructing StepTiming directly (e.g. tests) are responsible for that invariant.
type StepTiming struct {
	Avg          time.Duration
	Median       time.Duration
	P95          time.Duration
	Distribution []int64
}

// UserFlowRow is a single step-scoped source-to-target edge aggregate from
// QueryUserFlow. Step is the 0-based depth of Source (the Sankey column); the
// edge connects depth Step to Step+1, so Target lives at depth Step+1.
type UserFlowRow struct {
	Step   int32
	Source string
	Target string
	Value  int64
}

// RetentionRow is a single retention aggregate for one cohort bucket, time bucket, and breakdown combination.
// A cohort nobody came back from has one, 0 in its own bucket.
type RetentionRow struct {
	CohortTime time.Time
	Time       time.Time
	Value      float64
	CohortSize float64
	Breakdowns []string
}

// maxLoggedSQLLen bounds the SQL length attached to error logs. Trends/funnel/retention
// queries with breakdowns and top_vals can run several KB; on sustained ClickHouse
// timeouts that multiplies log volume. Truncated SQL still identifies the failing query
// shape; the wrapped error and arg_count attribute carry the full failure context.
const maxLoggedSQLLen = 2048

func truncateSQL(sql string) string {
	if len(sql) <= maxLoggedSQLLen {
		return sql
	}
	return sql[:maxLoggedSQLLen] + "...[truncated]"
}

// isContextError reports a cancel or deadline: the request's lifecycle rather
// than a query fault, so callers propagate it instead of degrading the result.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// recordQueryError logs and records a failed query at the layer that detects it.
func recordQueryError(ctx context.Context, msg, projectID, sql string, argCount int, err error) {
	slog.ErrorContext(ctx, msg, slogx.Error(err),
		slog.String("project_id", projectID), slog.String("sql", truncateSQL(sql)), slog.Int("arg_count", argCount))
	telemetry.RecordError(ctx, err)
}

// Executor runs pre-built ClickHouse queries and scans the results.
type Executor struct {
	ch limitedConn
	// rollup says which event rollup ExecuteQuery may serve from.
	rollup rollupChoice
	// serial runs a request's queries one after the other, not side by side.
	serial bool
	// partial is set when a result goes out without the names a second query should have added.
	partial *atomic.Bool
}

// ExecutorOption configures an Executor.
type ExecutorOption func(*Executor)

// WithRollup30m serves every rollup-eligible query from the 30-minute table, and
// none from the daily one, when on: see Rollup30mUsable.
func WithRollup30m(on bool) ExecutorOption {
	return func(e *Executor) { e.rollup = rollupChoice(on) }
}

// WithMaxMemoryUsage lets each query use at most bytes of memory. 0 keeps the default.
func WithMaxMemoryUsage(bytes uint64) ExecutorOption {
	return func(e *Executor) {
		if bytes > 0 {
			e.ch = e.ch.with(memorySettings(bytes))
		}
	}
}

// NewExecutor creates an Executor backed by the given ClickHouse connection.
func NewExecutor(ch driver.Conn, opts ...ExecutorOption) *Executor {
	if ch == nil {
		panic("insights: ch is nil")
	}
	e := &Executor{ch: limitedConn{conn: ch, timeout: queryTimeout, patience: maxSilence, settings: memorySettings(defaultMaxMemory)}}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// with returns an executor like e whose queries also send settings.
func (e *Executor) with(settings clickhouse.Settings) *Executor {
	c := *e
	c.ch = e.ch.with(settings)
	return &c
}

// ForCron returns an executor like e for a job that nobody waits for. It runs a request's queries one
// after the other, each on at most threads threads and for at most each, or for as long as the job
// gives it when that is 0. None uses ClickHouse's query cache, so the time they take is what the
// answer really costs.
func (e *Executor) ForCron(threads int, each time.Duration) *Executor {
	c := e.with(clickhouse.Settings{
		"max_threads":                   threads,
		"enable_reads_from_query_cache": 0,
		// Its window ends at this very moment, so no one could read the entry.
		"enable_writes_to_query_cache": 0,
	})
	c.serial = true
	c.ch.timeout = each
	return c
}

// Cores asks ClickHouse how many threads it gives a query: as many as it has cores, unless its
// operator set fewer.
func (e *Executor) Cores(ctx context.Context) (int, error) {
	var n uint64
	if err := e.ch.eachRow(ctx, "ask for the number of cores", "", "SELECT toUInt64(getSetting('max_threads'))", nil, func(rows driver.Rows) error {
		return rows.Scan(&n)
	}); err != nil {
		return 0, fmt.Errorf("ask ClickHouse how many cores it has: %w", err)
	}
	return int(n), nil
}

// group is an errgroup for the queries of one request.
func (e *Executor) group(ctx context.Context) (*errgroup.Group, context.Context) {
	eg, ctx := errgroup.WithContext(ctx)
	if e.serial {
		eg.SetLimit(1)
	}
	return eg, ctx
}

// EachRow runs a query that another package built, for a project, within the limits of every query here. It hands scan each
// row of the answer; what names the query in the logs.
func (e *Executor) EachRow(ctx context.Context, what, projectID, sql string, args []any, scan func(driver.Rows) error) error {
	return e.ch.eachRow(ctx, what, projectID, sql, args, scan)
}

// QuerySessionStats runs one query of a session stats request.
func (e *Executor) QuerySessionStats(ctx context.Context, projectID string, q SessionStatsQuery) ([]SessionStatsRow, error) {
	var result []SessionStatsRow
	if err := e.ch.eachRow(ctx, "query session stats", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		var total uint8
		row := SessionStatsRow{Values: make([]float64, q.NumMetrics())}
		dest := make([]any, 0, 3+q.NumMetrics())
		dest = append(dest, &row.Period, &row.Time, &total)
		for i := range row.Values {
			dest = append(dest, &row.Values[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		row.Total = total == 1
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QuerySessionStats: %w", err)
	}
	return result, nil
}

// QueryTrends executes a trends query and returns rows of (time, event_index, event_kind,
// [breakdown_0..N], value).
func (e *Executor) QueryTrends(ctx context.Context, projectID string, q TrendsQuery) ([]TrendRow, error) {
	var result []TrendRow
	if err := e.ch.eachRow(ctx, "query trends", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		row := TrendRow{Breakdowns: make([]string, q.NumBreakdowns())}
		dest := make([]any, 0, 4+q.NumBreakdowns())
		dest = append(dest, &row.Time, &row.EventIndex, &row.EventKind)
		for i := range row.Breakdowns {
			dest = append(dest, &row.Breakdowns[i])
		}
		dest = append(dest, &row.Value)
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryTrends: %w", err)
	}
	return result, nil
}

// QueryScalar executes a query that returns a single float64 value.
func (e *Executor) QueryScalar(ctx context.Context, projectID string, q ScalarQuery) (float64, error) {
	var value float64
	if err := e.ch.eachRow(ctx, "query scalar", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		return rows.Scan(&value)
	}); err != nil {
		return 0, fmt.Errorf("QueryScalar: %w", err)
	}
	return value, nil
}

// AggregateKeyMeta holds count and recency metadata for a key (event kind or property key).
// ValueType is populated only when the query selects a value_type column (property_keys queries);
// it is empty for event_names queries which do not have that column.
type AggregateKeyMeta struct {
	Key       string
	ValueType string
	Count     uint64
	LastSeen  time.Time
}

// QueryAggregateKeys executes a query against event_names or property_keys and returns rows of
// (kind/key[, value_type], count, last_seen). The value_type column is optional: property_keys
// queries emit 4 columns; event_names queries emit 3. Column count is detected via rows.Columns().
func (e *Executor) QueryAggregateKeys(ctx context.Context, projectID string, sql string, args []any) ([]AggregateKeyMeta, error) {
	var result []AggregateKeyMeta
	if err := e.ch.eachRow(ctx, "query aggregate keys", projectID, sql, args, func(rows driver.Rows) error {
		var row AggregateKeyMeta
		dest := []any{&row.Key, &row.Count, &row.LastSeen}
		// Dispatch on the presence of the value_type column rather than column count:
		// less brittle if either query ever adds an unrelated projection.
		if slices.Contains(rows.Columns(), "value_type") {
			dest = []any{&row.Key, &row.ValueType, &row.Count, &row.LastSeen}
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryAggregateKeys: %w", err)
	}
	return result, nil
}

// QueryStringColumn executes a query and returns a list of string values from the first column.
func (e *Executor) QueryStringColumn(ctx context.Context, projectID string, sql string, args []any) ([]string, error) {
	var result []string
	if err := e.ch.eachRow(ctx, "query string column", projectID, sql, args, func(rows driver.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		result = append(result, id)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryStringColumn: %w", err)
	}
	return result, nil
}

// QueryFunnel executes a funnel query and returns rows of
// (step_index, event_kind[, breakdown_0..N], value).
func (e *Executor) QueryFunnel(ctx context.Context, projectID string, q FunnelQuery) ([]FunnelRow, error) {
	var result []FunnelRow
	if err := e.ch.eachRow(ctx, "query funnel", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		row := FunnelRow{Breakdowns: make([]string, q.NumBreakdowns())}
		dest := make([]any, 0, 3+q.NumBreakdowns())
		dest = append(dest, &row.StepIndex, &row.EventKind)
		for i := range row.Breakdowns {
			dest = append(dest, &row.Breakdowns[i])
		}
		dest = append(dest, &row.Value)
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryFunnel: %w", err)
	}
	// GroupFunnelSeries adds each row's step to its series in row order: sort by
	// breakdown, then step, so each series' steps are in order whatever order the
	// statement returns its rows in.
	slices.SortFunc(result, func(a, b FunnelRow) int {
		for i := range a.Breakdowns {
			if i >= len(b.Breakdowns) {
				return 1
			}
			if c := cmp.Compare(a.Breakdowns[i], b.Breakdowns[i]); c != 0 {
				return c
			}
		}
		if len(a.Breakdowns) < len(b.Breakdowns) {
			return -1
		}
		return cmp.Compare(a.StepIndex, b.StepIndex)
	})
	return result, nil
}

// QueryUserFlow executes a user-flow query and returns rows of (source, target, value).
func (e *Executor) QueryUserFlow(ctx context.Context, projectID string, q UserFlowQuery) ([]UserFlowRow, error) {
	var result []UserFlowRow
	if err := e.ch.eachRow(ctx, "query user flow", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		var row UserFlowRow
		// step is emitted as Int32 (toInt32(idx-1)); count() is UInt64 in ClickHouse,
		// so scan into uint64 then narrow to int64. A session count for a single edge
		// cannot approach math.MaxInt64, so the conversion never wraps;
		// UserFlowLink.value is int64 (proto, gte=1) and GroupUserFlowResult drops
		// value<=0 as a backstop.
		var value uint64
		if err := rows.Scan(&row.Step, &row.Source, &row.Target, &value); err != nil {
			return err
		}
		row.Value = int64(value)
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryUserFlow: %w", err)
	}
	return result, nil
}

// TopKRow is a single ranked dimension bucket from a top-K query.
type TopKRow struct {
	DimensionValue string
	IsOthers       bool
	Value          float64
}

// QueryTopK executes a top-K query and returns rows of (dim_value, is_others, value)
// in SQL order: top rows metric-descending, the $others bucket (if any) last.
func (e *Executor) QueryTopK(ctx context.Context, projectID string, q TopKQuery) ([]TopKRow, error) {
	if q.SQL() == "" {
		// Defensive: a zero-value TopKQuery means a builder's (TopKQuery, error)
		// error went unchecked. Fail locally rather than send empty SQL to CH.
		return nil, errors.New("QueryTopK: empty SQL (unchecked zero-value TopKQuery)")
	}
	var result []TopKRow
	if err := e.ch.eachRow(ctx, "query top k", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		var row TopKRow
		// is_others is a UInt8 in ClickHouse: if(..., 0, 1) on the default
		// path, a constant 0 on the omit_others fast path.
		var isOthers uint8
		if err := rows.Scan(&row.DimensionValue, &isOthers, &row.Value); err != nil {
			return err
		}
		row.IsOthers = isOthers != 0
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryTopK: %w", err)
	}
	return result, nil
}

// TopKProfileRow is one enrichment row from BuildTopKProfilesQuery.
type TopKProfileRow struct {
	ID         string
	ExternalID string
	Properties map[string]any
}

// QueryTopKProfiles executes the top-K profile enrichment lookup and returns
// rows keyed by profile id. The properties column arrives as a JSON string
// (toJSONString) and is decoded into a plain map.
func (e *Executor) QueryTopKProfiles(ctx context.Context, projectID string, sql string, args []any) (map[string]TopKProfileRow, error) {
	result := make(map[string]TopKProfileRow)
	if err := e.ch.eachRow(ctx, "query top k profiles", projectID, sql, args, func(rows driver.Rows) error {
		var row TopKProfileRow
		var propertiesJSON string
		if err := rows.Scan(&row.ID, &row.ExternalID, &propertiesJSON); err != nil {
			return err
		}
		if propertiesJSON != "" && propertiesJSON != "{}" {
			if err := json.Unmarshal([]byte(propertiesJSON), &row.Properties); err != nil {
				return fmt.Errorf("decode the properties of profile %s: %w", row.ID, err)
			}
		}
		result[row.ID] = row
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryTopKProfiles: %w", err)
	}
	return result, nil
}

// QueryFunnelUserEvents executes the array-based funnel query and returns per-user
// event arrays for Go-side step matching and timing computation.
// Columns: (user_key, times, step_matches[, breakdown_0..N]).
func (e *Executor) QueryFunnelUserEvents(ctx context.Context, projectID string, q FunnelTimingQuery) ([]FunnelUserEvents, error) {
	var result []FunnelUserEvents
	if err := e.ch.eachRow(ctx, "query funnel user events", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		row := FunnelUserEvents{Breakdowns: make([]string, q.NumBreakdowns())}
		dest := make([]any, 0, 3+q.NumBreakdowns())
		dest = append(dest, &row.UserKey, &row.Times, &row.StepMatches)
		for i := range row.Breakdowns {
			dest = append(dest, &row.Breakdowns[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryFunnelUserEvents: %w", err)
	}
	return result, nil
}

// QueryRetention executes a retention query and returns rows of
// (cohort_time, time, value, cohort_size[, breakdown_0..N]).
func (e *Executor) QueryRetention(ctx context.Context, projectID string, q RetentionQuery) ([]RetentionRow, error) {
	var result []RetentionRow
	if err := e.ch.eachRow(ctx, "query retention", projectID, q.SQL(), q.Args(), func(rows driver.Rows) error {
		row := RetentionRow{Breakdowns: make([]string, q.NumBreakdowns())}
		dest := make([]any, 0, 4+q.NumBreakdowns())
		dest = append(dest, &row.CohortTime, &row.Time, &row.Value, &row.CohortSize)
		for i := range row.Breakdowns {
			dest = append(dest, &row.Breakdowns[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		result = append(result, row)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("QueryRetention: %w", err)
	}
	return result, nil
}

// breakdownKey joins breakdown values into a single map key using a null-byte separator.
// Breakdown values come from ClickHouse string columns and cannot contain null bytes.
func breakdownKey(vals []string) string {
	return strings.Join(vals, "\x00")
}

// GroupSeries groups TrendRow results into TrendSeries, keyed by (event_index, event_kind,
// breakdown_tuple). The properties slice provides the property name for each breakdown
// dimension, and events is how many events the request has.
//
// When breakdownLimit > 0 and breakdowns are present, only the top N breakdown combinations
// (by total value) are kept; the rest are merged into a "$others" series. One event keeps
// its top N per kind. Two or more all keep the first event's top N, ranking a value it
// totals 0 only with rankZeros (see firstEventTopN).
//
// Validation errors (breakdown/property length mismatch) are logged and recorded against ctx's span.
func GroupSeries(ctx context.Context, rows []TrendRow, properties []string, breakdownLimit, events int, rankZeros bool) ([]*insightsv1.TrendSeries, error) {
	var orderedKeys []trendSeriesKey
	entriesByKey := map[trendSeriesKey]*trendSeriesEntry{}

	for _, r := range rows {
		if len(r.Breakdowns) != len(properties) {
			err := fmt.Errorf("row has %d breakdowns but expected %d", len(r.Breakdowns), len(properties))
			slog.ErrorContext(ctx, "GroupSeries: breakdown/property length mismatch", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		key := trendSeriesKey{eventIndex: r.EventIndex, eventKind: r.EventKind, breakdown: breakdownKey(r.Breakdowns)}
		if _, ok := entriesByKey[key]; !ok {
			orderedKeys = append(orderedKeys, key)
			bd := make(map[string]string, len(properties))
			for i, prop := range properties {
				bd[prop] = r.Breakdowns[i]
			}
			entriesByKey[key] = &trendSeriesEntry{breakdown: bd}
		}
		entriesByKey[key].total += r.Value
		entriesByKey[key].points = append(entriesByKey[key].points, insightsv1.DataPoint_builder{
			Time:  timestamppb.New(r.Time),
			Value: proto.Float64(r.Value),
		}.Build())
	}

	if breakdownLimit > 0 && len(properties) > 0 {
		orderedKeys, entriesByKey = applyTrendsTopN(orderedKeys, entriesByKey, properties, breakdownLimit, events > 1, rankZeros)
	}

	series := make([]*insightsv1.TrendSeries, 0, len(orderedKeys))
	for _, k := range orderedKeys {
		e := entriesByKey[k]
		slices.SortStableFunc(e.points, func(a, b *insightsv1.DataPoint) int {
			return a.GetTime().AsTime().Compare(b.GetTime().AsTime())
		})
		s := insightsv1.TrendSeries_builder{
			EventKind:  proto.String(k.eventKind),
			EventIndex: proto.Int32(k.eventIndex),
			Points:     e.points,
		}.Build()
		if len(e.breakdown) > 0 {
			s.SetBreakdown(e.breakdown)
		}
		series = append(series, s)
	}
	return series, nil
}

type trendSeriesKey struct {
	eventIndex int32
	eventKind  string
	breakdown  string
}

// trendSeriesGroup is the series of one kind of one event.
type trendSeriesGroup struct {
	eventIndex int32
	eventKind  string
}

type trendSeriesEntry struct {
	breakdown map[string]string
	points    []*insightsv1.DataPoint
	total     float64
}

// applyTrendsTopN keeps each (event, kind) group's top N breakdown combinations by total,
// or with shared the first event's top N in every group, and merges the rest into a
// "$others" series, summing points by time bucket.
func applyTrendsTopN(
	orderedKeys []trendSeriesKey,
	entriesByKey map[trendSeriesKey]*trendSeriesEntry,
	properties []string,
	limit int,
	shared, rankZeros bool,
) ([]trendSeriesKey, map[trendSeriesKey]*trendSeriesEntry) {
	byGroup := map[trendSeriesGroup][]trendSeriesKey{}
	for _, k := range orderedKeys {
		g := trendSeriesGroup{eventIndex: k.eventIndex, eventKind: k.eventKind}
		byGroup[g] = append(byGroup[g], k)
	}
	var rank map[string]int
	if shared {
		rank = firstEventTopN(orderedKeys, entriesByKey, limit, rankZeros)
	}

	othersBreakdown := make(map[string]string, len(properties))
	for _, prop := range properties {
		othersBreakdown[prop] = othersBucket
	}
	othersBreakdownVals := make([]string, len(properties))
	for i := range othersBreakdownVals {
		othersBreakdownVals[i] = othersBucket
	}
	othersBreakdownKey := breakdownKey(othersBreakdownVals)

	var newKeys []trendSeriesKey
	groups := slices.Collect(maps.Keys(byGroup))
	slices.SortFunc(groups, func(a, b trendSeriesGroup) int {
		return cmp.Or(cmp.Compare(a.eventKind, b.eventKind), cmp.Compare(a.eventIndex, b.eventIndex))
	})

	for _, g := range groups {
		keys := byGroup[g]
		var topKeys, restKeys []trendSeriesKey
		if shared {
			for _, k := range keys {
				if _, ok := rank[k.breakdown]; ok {
					topKeys = append(topKeys, k)
				} else {
					restKeys = append(restKeys, k)
				}
			}
			slices.SortFunc(topKeys, func(a, b trendSeriesKey) int {
				return cmp.Compare(rank[a.breakdown], rank[b.breakdown])
			})
		} else {
			slices.SortFunc(keys, func(a, b trendSeriesKey) int {
				if c := cmp.Compare(entriesByKey[b].total, entriesByKey[a].total); c != 0 {
					return c
				}
				// Tie-break on breakdown value ascending: matches rollup SQL
				// (sum(cnt) DESC, dim_value ASC) so $others bucketing is identical.
				return cmp.Compare(a.breakdown, b.breakdown)
			})
			topKeys, restKeys = keys[:min(limit, len(keys))], keys[min(limit, len(keys)):]
		}

		newKeys = append(newKeys, topKeys...)
		if len(restKeys) == 0 {
			continue
		}

		othersKey := trendSeriesKey{eventIndex: g.eventIndex, eventKind: g.eventKind, breakdown: othersBreakdownKey}
		othersEntry := entriesByKey[othersKey]
		if othersEntry == nil {
			othersEntry = &trendSeriesEntry{breakdown: othersBreakdown}
			entriesByKey[othersKey] = othersEntry
		}

		// A real "$others" value is the bucket itself, as in the rollup SQL: don't merge it
		// into itself, and list it once when it ranks inside the top N.
		for _, rk := range restKeys {
			if rk == othersKey {
				continue
			}
			re := entriesByKey[rk]
			othersEntry.total += re.total
			mergeTrendPoints(othersEntry, re.points)
			delete(entriesByKey, rk)
		}
		if !slices.Contains(topKeys, othersKey) {
			newKeys = append(newKeys, othersKey)
		}
	}

	return newKeys, entriesByKey
}

// firstEventTopN ranks the breakdown combinations by the first event's totals, over all its
// kinds, and returns the top limit with their rank. Without rankZeros a 0 total means no
// rows, as the multi-event scan pads every event with 0s and the rollup ranks only rows.
func firstEventTopN(orderedKeys []trendSeriesKey, entriesByKey map[trendSeriesKey]*trendSeriesEntry, limit int, rankZeros bool) map[string]int {
	totals := map[string]float64{}
	for _, k := range orderedKeys {
		if k.eventIndex == 0 {
			totals[k.breakdown] += entriesByKey[k].total
		}
	}
	ranked := slices.Collect(maps.Keys(totals))
	if !rankZeros {
		ranked = slices.DeleteFunc(ranked, func(b string) bool { return totals[b] == 0 })
	}
	slices.SortFunc(ranked, func(a, b string) int {
		return cmp.Or(cmp.Compare(totals[b], totals[a]), cmp.Compare(a, b))
	})
	rank := make(map[string]int, min(limit, len(ranked)))
	for i, b := range ranked[:min(limit, len(ranked))] {
		rank[b] = i
	}
	return rank
}

func mergeTrendPoints(dst *trendSeriesEntry, points []*insightsv1.DataPoint) {
	for _, pt := range points {
		merged := false
		for _, op := range dst.points {
			if op.GetTime().AsTime().Equal(pt.GetTime().AsTime()) {
				op.SetValue(op.GetValue() + pt.GetValue())
				merged = true
				break
			}
		}
		if !merged {
			dst.points = append(dst.points, insightsv1.DataPoint_builder{
				Time:  pt.GetTime(),
				Value: proto.Float64(pt.GetValue()),
			}.Build())
		}
	}
}

// GroupFunnelSeries groups FunnelRow results into FunnelSeries, keyed by breakdown tuple.
// The properties slice provides the property name for each breakdown dimension.
//
// When breakdownLimit > 0, only the top N breakdown combinations (by step-0 total) are kept;
// the rest are merged into a "$others" series with summed step totals.
//
// Validation errors (breakdown/property length mismatch) are logged and recorded against ctx's span.
func GroupFunnelSeries(ctx context.Context, rows []FunnelRow, properties []string, breakdownLimit int) ([]*insightsv1.FunnelSeries, error) {
	if breakdownLimit > 0 && len(properties) > 0 {
		rows = applyFunnelTopN(rows, properties, breakdownLimit)
	}

	type seriesEntry struct {
		breakdown map[string]string
		steps     []*insightsv1.FunnelStep
	}

	var orderedKeys []string
	entriesByKey := map[string]*seriesEntry{}

	for _, r := range rows {
		if len(r.Breakdowns) != len(properties) {
			err := fmt.Errorf("funnel row has %d breakdowns but expected %d", len(r.Breakdowns), len(properties))
			slog.ErrorContext(ctx, "GroupFunnelSeries: breakdown/property length mismatch", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		key := breakdownKey(r.Breakdowns)
		if _, ok := entriesByKey[key]; !ok {
			orderedKeys = append(orderedKeys, key)
			bd := make(map[string]string, len(properties))
			for i, prop := range properties {
				bd[prop] = r.Breakdowns[i]
			}
			entriesByKey[key] = &seriesEntry{breakdown: bd}
		}
		step := insightsv1.FunnelStep_builder{
			EventKind: proto.String(r.EventKind),
			Total:     proto.Float64(r.Value),
		}.Build()
		if r.Timing != nil {
			buckets := make([]*insightsv1.DistributionBucket, len(r.Timing.Distribution))
			for i, count := range r.Timing.Distribution {
				bucket := insightsv1.DistributionBucket_builder{
					Label: proto.String(funnelTimingBuckets[i].label),
					Count: proto.Int64(count),
				}.Build()
				if !funnelTimingBuckets[i].openEnded {
					bucket.SetUpperBound(durationpb.New(funnelTimingBuckets[i].upper))
				}
				buckets[i] = bucket
			}
			step.SetTiming(insightsv1.StepTiming_builder{
				Avg:          durationpb.New(r.Timing.Avg),
				Median:       durationpb.New(r.Timing.Median),
				P95:          durationpb.New(r.Timing.P95),
				Distribution: buckets,
			}.Build())
		}
		entriesByKey[key].steps = append(entriesByKey[key].steps, step)
	}

	series := make([]*insightsv1.FunnelSeries, 0, len(orderedKeys))
	for _, k := range orderedKeys {
		e := entriesByKey[k]
		s := insightsv1.FunnelSeries_builder{Steps: e.steps}.Build()
		if len(e.breakdown) > 0 {
			s.SetBreakdown(e.breakdown)
		}
		series = append(series, s)
	}
	return series, nil
}

// applyFunnelTopN rewrites FunnelRow slices: keeps top N breakdown combos by step-0 total,
// merges the rest into "$others" with summed values per step. Timing is dropped for merged rows.
func applyFunnelTopN(rows []FunnelRow, properties []string, limit int) []FunnelRow {
	type bdTotal struct {
		key   string
		total float64
	}
	totals := map[string]float64{}
	for _, r := range rows {
		if r.StepIndex == 0 {
			totals[breakdownKey(r.Breakdowns)] += r.Value
		}
	}
	sorted := make([]bdTotal, 0, len(totals))
	for k, v := range totals {
		sorted = append(sorted, bdTotal{k, v})
	}
	slices.SortFunc(sorted, func(a, b bdTotal) int {
		if c := cmp.Compare(b.total, a.total); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})

	topSet := make(map[string]bool, limit)
	for i := range sorted {
		if i >= limit {
			break
		}
		topSet[sorted[i].key] = true
	}

	othersBreakdowns := make([]string, len(properties))
	for i := range othersBreakdowns {
		othersBreakdowns[i] = "$others"
	}

	// Rewrite: keep top rows as-is, merge rest into $others by step.
	type stepKey struct {
		stepIndex int64
		eventKind string
	}
	othersByStep := map[stepKey]*FunnelRow{}
	var result []FunnelRow
	for _, r := range rows {
		if topSet[breakdownKey(r.Breakdowns)] {
			result = append(result, r)
			continue
		}
		sk := stepKey{r.StepIndex, r.EventKind}
		if existing, ok := othersByStep[sk]; ok {
			existing.Value += r.Value
		} else {
			merged := FunnelRow{
				StepIndex:  r.StepIndex,
				EventKind:  r.EventKind,
				Breakdowns: othersBreakdowns,
				Value:      r.Value,
			}
			othersByStep[sk] = &merged
		}
	}
	for _, r := range othersByStep {
		result = append(result, *r)
	}

	slices.SortFunc(result, func(a, b FunnelRow) int {
		for i := range a.Breakdowns {
			if i >= len(b.Breakdowns) {
				return 1
			}
			if c := cmp.Compare(a.Breakdowns[i], b.Breakdowns[i]); c != 0 {
				return c
			}
		}
		if len(a.Breakdowns) < len(b.Breakdowns) {
			return -1
		}
		return cmp.Compare(a.StepIndex, b.StepIndex)
	})
	return result
}

// retentionBuckets returns the start of each of the chart's buckets that a cohort can have a value in:
// those that have begun by now, and any later one that a device whose clock is ahead put a row in. A
// range that hasn't begun keeps all of its own, so that every row has a bucket.
func retentionBuckets(req *insightsv1.QueryRequest, rows []RetentionRow, now time.Time) ([]time.Time, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, err
	}
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime()
	if now.After(from) && now.Before(to) {
		to = now
	}
	for _, r := range rows {
		if !r.Time.Before(to) {
			to = r.Time.Add(time.Nanosecond)
		}
	}
	return chartBuckets(req.GetGranularity(), from, to), nil
}

// GroupRetentionSeries groups RetentionRow results into RetentionSeries, keyed by breakdown tuple.
// Within each series, rows are grouped into cohorts. Insertion order is preserved for both
// series and cohorts.
//
// buckets are the starts of the chart's buckets (see retentionBuckets). A cohort has a point in each
// from its own on, 0 where no row has a value, since clients read its points by position.
//
// When breakdownLimit > 0, only the top N breakdown combinations (by total cohort size) are
// kept; the rest are merged into a "$others" series with re-computed retention percentages.
//
// Validation errors (breakdown/property length mismatch) are logged and recorded against ctx's span.
func GroupRetentionSeries(ctx context.Context, rows []RetentionRow, properties []string, breakdownLimit int, buckets []time.Time) ([]*insightsv1.RetentionSeries, error) {
	if breakdownLimit > 0 && len(properties) > 0 {
		rows = applyRetentionTopN(rows, properties, breakdownLimit)
	}
	// Every cohort shares these: a year by day has 66,795 points a series, most of them 0.
	zeros := make([]*insightsv1.DataPoint, len(buckets))
	for i, t := range buckets {
		zeros[i] = insightsv1.DataPoint_builder{Time: timestamppb.New(t), Value: proto.Float64(0)}.Build()
	}
	// at is the index of the bucket that starts nearest to a row's time, since ClickHouse's time zone
	// data can miss a new rule that Go's has, and start a day an hour off.
	at := func(t time.Time) int {
		i := sort.Search(len(buckets), func(i int) bool { return buckets[i].After(t) })
		if i == len(buckets) || i > 0 && t.Sub(buckets[i-1]) < buckets[i].Sub(t) {
			i--
		}
		return i
	}

	type cohortEntry struct {
		order  []time.Time
		byTime map[time.Time]*insightsv1.RetentionCohort
	}
	type seriesEntry struct {
		series  *insightsv1.RetentionSeries
		cohorts cohortEntry
	}

	var orderedKeys []string
	entriesByKey := map[string]*seriesEntry{}
	total := 0

	for _, row := range rows {
		if len(row.Breakdowns) != len(properties) {
			err := fmt.Errorf("retention row has %d breakdowns but expected %d", len(row.Breakdowns), len(properties))
			slog.ErrorContext(ctx, "GroupRetentionSeries: breakdown/property length mismatch", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		key := breakdownKey(row.Breakdowns)
		if _, ok := entriesByKey[key]; !ok {
			orderedKeys = append(orderedKeys, key)
			bd := make(map[string]string, len(properties))
			for i, prop := range properties {
				bd[prop] = row.Breakdowns[i]
			}
			rs := &insightsv1.RetentionSeries{}
			if len(bd) > 0 {
				rs.SetBreakdown(bd)
			}
			entriesByKey[key] = &seriesEntry{
				series:  rs,
				cohorts: cohortEntry{byTime: map[time.Time]*insightsv1.RetentionCohort{}},
			}
		}
		entry := entriesByKey[key]
		if _, ok := entry.cohorts.byTime[row.CohortTime]; !ok {
			empty := zeros[at(row.CohortTime):]
			if total += len(empty); total > maxRetentionPoints {
				slog.WarnContext(ctx, "retention answer has too many points", slog.Int("limit", maxRetentionPoints))
				return nil, errTooMuchMemory
			}
			entry.cohorts.order = append(entry.cohorts.order, row.CohortTime)
			entry.cohorts.byTime[row.CohortTime] = insightsv1.RetentionCohort_builder{
				Cohort:     proto.String(row.CohortTime.Format(time.RFC3339)),
				CohortSize: proto.Float64(row.CohortSize),
				Points:     slices.Clone(empty),
			}.Build()
		}
		points := entry.cohorts.byTime[row.CohortTime].GetPoints()
		// ClickHouse wraps a week or month after February 2106 back to 1970, before its cohort.
		if i := at(row.Time) - at(row.CohortTime); i >= 0 {
			points[i] = insightsv1.DataPoint_builder{
				Time:  timestamppb.New(row.Time),
				Value: proto.Float64(row.Value),
			}.Build()
		}
	}

	out := make([]*insightsv1.RetentionSeries, 0, len(orderedKeys))
	for _, key := range orderedKeys {
		entry := entriesByKey[key]
		for _, ct := range entry.cohorts.order {
			entry.series.SetCohorts(append(entry.series.GetCohorts(), entry.cohorts.byTime[ct]))
		}
		out = append(out, entry.series)
	}
	return out, nil
}

// applyRetentionTopN keeps the top N breakdown combos by total cohort size, merging the
// rest into "$others". For merged rows, cohort sizes are summed and retention percentages
// are re-computed as weighted averages.
func applyRetentionTopN(rows []RetentionRow, properties []string, limit int) []RetentionRow {
	type bdTotal struct {
		key       string
		cohortSum float64
	}
	// Each of a cohort's rows has its size, which counts once. The query puts them next to each other.
	startsCohort := func(i int) bool {
		return i == 0 || !rows[i].CohortTime.Equal(rows[i-1].CohortTime) || !slices.Equal(rows[i].Breakdowns, rows[i-1].Breakdowns)
	}
	totals := map[string]float64{}
	for i, r := range rows {
		if startsCohort(i) {
			totals[breakdownKey(r.Breakdowns)] += r.CohortSize
		}
	}
	sorted := make([]bdTotal, 0, len(totals))
	for k, v := range totals {
		sorted = append(sorted, bdTotal{k, v})
	}
	slices.SortFunc(sorted, func(a, b bdTotal) int {
		if c := cmp.Compare(b.cohortSum, a.cohortSum); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})

	topSet := make(map[string]bool, limit)
	for i := range sorted {
		if i >= limit {
			break
		}
		topSet[sorted[i].key] = true
	}

	othersBreakdowns := make([]string, len(properties))
	for i := range othersBreakdowns {
		othersBreakdowns[i] = "$others"
	}

	type cellKey struct {
		cohortTime time.Time
		time       time.Time
	}
	othersSizes := map[time.Time]float64{}
	othersRetained := map[cellKey]float64{}

	var result []RetentionRow
	for i, r := range rows {
		if topSet[breakdownKey(r.Breakdowns)] {
			result = append(result, r)
			continue
		}
		if startsCohort(i) {
			othersSizes[r.CohortTime] += r.CohortSize
		}
		othersRetained[cellKey{r.CohortTime, r.Time}] += (r.Value / 100.0) * r.CohortSize
	}

	// Sorted: the series keeps row order, and a cohort's points are read by position.
	cells := slices.SortedFunc(maps.Keys(othersRetained), func(a, b cellKey) int {
		return cmp.Or(a.cohortTime.Compare(b.cohortTime), a.time.Compare(b.time))
	})
	for _, ck := range cells {
		size := othersSizes[ck.cohortTime]
		pct := 0.0
		if size > 0 {
			pct = (othersRetained[ck] * 100.0) / size
		}
		result = append(result, RetentionRow{
			CohortTime: ck.cohortTime,
			Time:       ck.time,
			Value:      pct,
			CohortSize: size,
			Breakdowns: othersBreakdowns,
		})
	}

	return result
}
