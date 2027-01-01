package clickhouse

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Condition is an opaque SQL fragment with its positional args.
type Condition struct {
	sql  string
	args []any
}

// SQL returns the condition SQL fragment.
func (c Condition) SQL() string {
	return c.sql
}

// Args returns positional args for this condition.
func (c Condition) Args() []any {
	return c.args
}

// IsZero reports whether the condition is a zero-value (should be skipped).
func (c Condition) IsZero() bool {
	return c.sql == ""
}

// Eq returns a condition: col = ?
func Eq(col string, val any) Condition {
	return Condition{sql: col + " = ?", args: []any{val}}
}

// Neq returns a condition: col != ?
func Neq(col string, val any) Condition {
	return Condition{sql: col + " != ?", args: []any{val}}
}

// Gte returns a condition: col >= ?
func Gte(col string, val any) Condition {
	return compare(col, " >= ", val, true)
}

// Gt returns a condition: col > ?
func Gt(col string, val any) Condition {
	return compare(col, " > ", val, false)
}

// Lte returns a condition: col <= ?
func Lte(col string, val any) Condition {
	return compare(col, " <= ", val, false)
}

// Lt returns a condition: col < ?
func Lt(col string, val any) Condition {
	return compare(col, " < ", val, true)
}

// milliTime is a time bound as epoch milliseconds, a DateTime64(3).
const milliTime = "fromUnixTimestamp64Milli(toInt64(?), 'UTC')"

// compare returns col op ?, binding a time.Time as epoch milliseconds. The
// driver formats a time.Time as a whole-second DateTime, which moves each end
// of a window to the second it falls in, and on a DateTime64 column lets
// ClickHouse prune a part whose rows all sit in the last second before a < or
// <= bound. Columns hold milliseconds, so a finer time is rounded to the
// millisecond that keeps the comparison's meaning: up for >= and <, down for >
// and <=.
func compare(col, op string, val any, roundUp bool) Condition {
	t, ok := val.(time.Time)
	if !ok {
		return Condition{sql: col + op + "?", args: []any{val}}
	}
	ms := t.UnixMilli()
	if roundUp && t.After(time.UnixMilli(ms)) {
		ms++
	}
	return Condition{sql: col + op + milliTime, args: []any{ms}}
}

// In returns a condition: col IN (?, ...). No vals matches nothing: a zero
// Condition would be dropped by And and match everything.
func In[T any](col string, vals []T) Condition {
	if len(vals) == 0 {
		return Condition{sql: "0"}
	}
	args := make([]any, len(vals))
	for i, v := range vals {
		args[i] = v
	}
	return Condition{sql: col + " IN (" + strings.Repeat("?, ", len(vals)-1) + "?)", args: args}
}

// RawCond wraps a raw SQL clause and its args into a Condition.
func RawCond(sql string, args ...any) Condition {
	return Condition{sql: sql, args: args}
}

// And joins conditions with AND. Zero-value conditions are skipped.
// Returns zero-value if no non-zero conditions remain.
// Returns the single condition unchanged if only one remains.
// Wraps in parens when two or more conditions remain.
func And(conds ...Condition) Condition {
	active := filterZero(conds)
	switch len(active) {
	case 0:
		return Condition{}
	case 1:
		return active[0]
	}
	return join(" AND ", active)
}

// Or joins conditions with OR. Zero-value conditions are skipped.
// Returns zero-value if no non-zero conditions remain.
// Returns the single condition unchanged if only one remains.
// Wraps in parens when two or more conditions remain.
func Or(conds ...Condition) Condition {
	active := filterZero(conds)
	switch len(active) {
	case 0:
		return Condition{}
	case 1:
		return active[0]
	}
	return join(" OR ", active)
}

// When returns c if ok is true, otherwise a zero-value Condition.
func When(ok bool, c Condition) Condition {
	if ok {
		return c
	}
	return Condition{}
}

// filterZero returns the conditions that aren't empty, in a slice of its own: conds can be those of a query that is being
// built twice at the same time.
func filterZero(conds []Condition) []Condition {
	return slices.DeleteFunc(slices.Clone(conds), Condition.IsZero)
}

func join(op string, conds []Condition) Condition {
	parts := make([]string, len(conds))
	var args []any
	for i, c := range conds {
		parts[i] = c.sql
		args = append(args, c.args...)
	}
	return Condition{
		sql:  "(" + strings.Join(parts, op) + ")",
		args: args,
	}
}

// cte holds a named CTE: a sub-query, or a UNION ALL of them.
type cte struct {
	name  string
	sub   *Query
	union *UnionQuery
}

// build renders the CTE's body, refusing SETTINGS, which only the outermost
// query may carry.
func (c cte) build() (string, []any, error) {
	if c.union != nil {
		if len(c.union.settings) > 0 {
			panic(fmt.Sprintf("clickhouse: cte %q: SETTINGS is only allowed on the outermost query", c.name))
		}
		return c.union.Build()
	}
	if len(c.sub.settings) > 0 {
		panic(fmt.Sprintf("clickhouse: cte %q: SETTINGS is only allowed on the outermost query; call WithQueryCache on the outer query, not the CTE sub-query", c.name))
	}
	return c.sub.Build()
}

// settingKV holds one key/value pair emitted in a SETTINGS clause.
// Build() formats each pair as "key = value"; producers (intSetting, etc.)
// are responsible for choosing a value form ClickHouse will accept.
type settingKV struct {
	key   string
	value string
}

func (s settingKV) format() string {
	return s.key + " = " + s.value
}

// intSetting returns a settingKV for an integer-valued ClickHouse setting.
func intSetting(key string, value int) settingKV {
	return settingKV{key: key, value: strconv.Itoa(value)}
}

// upsertSetting replaces the value for an existing key, or appends if the key is new.
// Keeps the SETTINGS clause idempotent across repeated builder calls.
func upsertSetting(settings []settingKV, s settingKV) []settingKV {
	for i := range settings {
		if settings[i].key == s.key {
			settings[i].value = s.value
			return settings
		}
	}
	return append(settings, s)
}

// Query builds a single SELECT statement.
type Query struct {
	selects    []string
	selectArgs []any // positional args for SELECT expressions (e.g., windowFunnel conditions)
	from       string
	wheres     []Condition
	groupBy    []string
	havings    []string
	havingArgs []any
	orderBy    []string
	limitBy    []string
	limitByN   int64
	limit      *int64
	ctes       []cte
	settings   []settingKV
}

// NewQuery returns a new empty Query.
func NewQuery() *Query {
	return &Query{}
}

// Select appends SELECT expressions (no positional args).
func (q *Query) Select(exprs ...string) *Query {
	q.selects = append(q.selects, exprs...)
	return q
}

// SelectExpr appends a SELECT expression that contains positional ? args.
// Args are emitted after CTE args and before WHERE args, matching ClickHouse
// document order. Used for expressions like windowFunnel()(occur_time, kind = ?).
func (q *Query) SelectExpr(expr string, args ...any) *Query {
	q.selects = append(q.selects, expr)
	q.selectArgs = append(q.selectArgs, args...)
	return q
}

// From sets the FROM clause (table name, or a full FROM expression including JOINs).
func (q *Query) From(table string) *Query {
	q.from = table
	return q
}

// Where appends conditions. All conditions across multiple Where calls are AND-joined.
// Zero-value conditions are silently skipped.
func (q *Query) Where(conds ...Condition) *Query {
	for _, c := range conds {
		if !c.IsZero() {
			q.wheres = append(q.wheres, c)
		}
	}
	return q
}

// GroupBy appends GROUP BY columns.
func (q *Query) GroupBy(cols ...string) *Query {
	q.groupBy = append(q.groupBy, cols...)
	return q
}

// Having appends a HAVING expression without positional args.
func (q *Query) Having(expr string) *Query {
	q.havings = append(q.havings, expr)
	return q
}

// HavingExpr appends a HAVING expression with positional ? args.
func (q *Query) HavingExpr(expr string, args ...any) *Query {
	q.havings = append(q.havings, expr)
	q.havingArgs = append(q.havingArgs, args...)
	return q
}

// OrderBy appends ORDER BY expressions.
func (q *Query) OrderBy(exprs ...string) *Query {
	q.orderBy = append(q.orderBy, exprs...)
	return q
}

// LimitBy keeps the first n rows, in ORDER BY's order, for each value of cols.
// Limit applies to what is left.
func (q *Query) LimitBy(n int64, cols ...string) *Query {
	q.limitBy, q.limitByN = cols, n
	return q
}

// Limit sets the LIMIT value.
func (q *Query) Limit(n int64) *Query {
	q.limit = &n
	return q
}

// WithQueryCache enables the ClickHouse query cache with the given TTL in seconds.
//
// Apply only to the outermost query. The Pug builder rejects SETTINGS on any
// non-outermost query (CTE sub-query, UNION branch, or any future nesting form);
// calling WithQueryCache on such a query causes the outer Build() to panic.
// Repeated calls overwrite the previous TTL; the SETTINGS clause always contains
// exactly one (use_query_cache, query_cache_ttl) pair.
//
// Panics if ttlSeconds is not positive.
func (q *Query) WithQueryCache(ttlSeconds int) *Query {
	if ttlSeconds <= 0 {
		panic(fmt.Sprintf("clickhouse: Query.WithQueryCache: ttlSeconds must be positive, got %d", ttlSeconds))
	}
	q.settings = upsertSetting(q.settings, intSetting("use_query_cache", 1))
	q.settings = upsertSetting(q.settings, intSetting("query_cache_ttl", ttlSeconds))
	return q
}

// DisableTopKDynamicFiltering disables ClickHouse's top-k dynamic filtering for
// ORDER BY ... LIMIT queries. ClickHouse 26.5 can build invalid __topKFilter
// predicates for mixed-type sort keys such as DateTime64 + UUID.
func (q *Query) DisableTopKDynamicFiltering() *Query {
	q.settings = upsertSetting(q.settings, intSetting("use_top_k_dynamic_filtering", 0))
	return q
}

// DisableReadInOrderBuffering stops a filtered read in key order from reading
// ahead. ClickHouse 26.5 buffers about 16 MiB of every part before it merges
// them, so a LIMIT 100 page can read millions of rows.
func (q *Query) DisableReadInOrderBuffering() *Query {
	q.settings = upsertSetting(q.settings, intSetting("read_in_order_use_buffering", 0))
	return q
}

// WithStandardGrouping pins force_grouping_standard_compatibility = 1, under
// which GROUPING(col) is 1 on a GROUPING SETS row that aggregates col away, as
// the SQL standard has it. That is ClickHouse's default; pinning it keeps a
// server profile that changes it from swapping a query's totals and its groups.
func (q *Query) WithStandardGrouping() *Query {
	q.settings = upsertSetting(q.settings, intSetting("force_grouping_standard_compatibility", 1))
	return q
}

// WithJoinDefaults pins join_use_nulls = 0, under which the unmatched side of
// an outer join reads as its columns' defaults: an empty string, a zero, an
// empty JSON object. That is ClickHouse's default; pinning it keeps a server
// profile that sets join_use_nulls from making those columns NULL, which
// clickhouse-go refuses to scan into a JSON destination. pug's connection sends
// it with every query (createConnection), so a new one needs no pin of its own.
func (q *Query) WithJoinDefaults() *Query {
	q.settings = upsertSetting(q.settings, intSetting("join_use_nulls", 0))
	return q
}

// WithJoinsAsWritten pins query_plan_join_swap_table = 'false', under which a
// join keeps its right side in memory and reads through its left one. By default
// ClickHouse picks the side, also by what it counted in an earlier run, so a
// query with a far larger left side can take many times the memory the second
// time. Apply only to the outermost query, same SETTINGS placement rule as
// WithQueryCache.
func (q *Query) WithJoinsAsWritten() *Query {
	q.settings = upsertSetting(q.settings, settingKV{key: "query_plan_join_swap_table", value: "'false'"})
	return q
}

// WithEagerBranches pins short_circuit_function_evaluation = 'disable'. By
// default ClickHouse works out what stands inside if, multiIf, AND and OR only
// for the rows that need it, but again for each place that uses it. Where the
// stages of a query build on each other, that multiplies its time and memory.
// With it every branch is worked out for every row, so none may count on its
// condition to keep it from failing. Apply only to the outermost query, same
// SETTINGS placement rule as WithQueryCache.
func (q *Query) WithEagerBranches() *Query {
	q.settings = upsertSetting(q.settings, settingKV{key: "short_circuit_function_evaluation", value: "'disable'"})
	return q
}

// WithAnalyzer pins enable_analyzer = 1. That is ClickHouse's default; pinning
// it keeps a server profile that turns the analyzer off from running the query
// on the old planner, which runs a LEFT JOIN on a constant condition as a cross
// join and so drops a row joined to an empty side.
func (q *Query) WithAnalyzer() *Query {
	q.settings = upsertSetting(q.settings, intSetting("enable_analyzer", 1))
	return q
}

// WithPrewhereIfFinal has ClickHouse filter by the sort key's columns before FINAL
// merges a row's versions (optimize_move_to_prewhere_if_final), so the merge holds
// less. Versions share their key, so that drops all of them or none. Conditions on
// other columns still wait for the merge: applied before it, one that the newest
// version fails would bring back an older version that passes. Apply only to the
// outermost query, same SETTINGS placement rule as WithQueryCache.
func (q *Query) WithPrewhereIfFinal() *Query {
	q.settings = upsertSetting(q.settings, intSetting("optimize_move_to_prewhere_if_final", 1))
	return q
}

// WithSpillThreshold makes aggregation and sorting spill to disk once their
// in-memory state exceeds thresholdBytes (max_bytes_before_external_group_by /
// max_bytes_before_external_sort, both 0 = disabled by default in ClickHouse).
// Use on queries whose GROUP BY or ORDER BY cardinality is data-dependent and
// unbounded (e.g. grouping by an arbitrary property or by user), so a
// high-cardinality dimension degrades to a slower spilling query instead of
// failing at the memory limit. Apply only to the outermost query, same
// SETTINGS placement rule as WithQueryCache.
//
// Panics if thresholdBytes is not positive (0 would silently disable spilling,
// the opposite of the caller's intent).
func (q *Query) WithSpillThreshold(thresholdBytes int) *Query {
	if thresholdBytes <= 0 {
		panic(fmt.Sprintf("clickhouse: Query.WithSpillThreshold: thresholdBytes must be positive, got %d", thresholdBytes))
	}
	q.settings = upsertSetting(q.settings, intSetting("max_bytes_before_external_group_by", thresholdBytes))
	q.settings = upsertSetting(q.settings, intSetting("max_bytes_before_external_sort", thresholdBytes))
	// At its default 0.5, a sort ignores its byte threshold until the query has
	// used half the memory available to it.
	q.settings = upsertSetting(q.settings, intSetting("max_bytes_ratio_before_external_sort", 0))
	return q
}

// WithMaxMemoryUsage caps the memory the query may use at bytes
// (max_memory_usage). Past it ClickHouse stops the query with
// MEMORY_LIMIT_EXCEEDED, where without a cap of its own it would take what the
// server's other queries need. Apply only to the outermost query, same SETTINGS
// placement rule as WithQueryCache.
//
// Panics if bytes is 0, which ClickHouse reads as no cap: the opposite of the
// caller's intent.
func (q *Query) WithMaxMemoryUsage(bytes uint64) *Query {
	if bytes == 0 {
		panic("clickhouse: Query.WithMaxMemoryUsage: bytes must be positive, got 0")
	}
	q.settings = upsertSetting(q.settings, settingKV{key: "max_memory_usage", value: strconv.FormatUint(bytes, 10)})
	return q
}

// WithMaxRowsToRead fails a query that would read more than rows rows, over all its tables
// together, with ClickHouse's code 158 (TOO_MANY_ROWS). It sets read_overflow_mode too, since
// under a profile's "break" the query would return what it had read by then, and no error.
// Apply only to the outermost query, same SETTINGS placement rule as WithQueryCache.
//
// Panics if rows is not positive: 0 is ClickHouse's word for no limit.
func (q *Query) WithMaxRowsToRead(rows int) *Query {
	if rows <= 0 {
		panic(fmt.Sprintf("clickhouse: Query.WithMaxRowsToRead: rows must be positive, got %d", rows))
	}
	q.settings = upsertSetting(q.settings, intSetting("max_rows_to_read", rows))
	q.settings = upsertSetting(q.settings, settingKV{key: "read_overflow_mode", value: "'throw'"})
	return q
}

// WithMaxBlockSize has the query work in blocks of at most rows rows, which is also how many arrive at once. The driver holds
// a whole block, so a result of wide rows, such as ones with arrays, needs smaller ones than ClickHouse's 65,409.
// Apply only to the outermost query, same SETTINGS placement rule as WithQueryCache.
//
// Panics if rows is not positive.
func (q *Query) WithMaxBlockSize(rows int) *Query {
	if rows <= 0 {
		panic(fmt.Sprintf("clickhouse: Query.WithMaxBlockSize: rows must be positive, got %d", rows))
	}
	q.settings = upsertSetting(q.settings, intSetting("max_block_size", rows))
	return q
}

// With adds a named CTE. The sub-query's args are emitted before the main query's args.
// Panics if sub is nil; pass a non-nil *Query or guard with a nil check before calling.
//
// The sub-query is held by reference; do not mutate it after passing it here. In
// particular, calling sub.WithQueryCache(...) after With() will cause this query's
// Build() to panic, since SETTINGS are only valid on the outermost query.
func (q *Query) With(name string, sub *Query) *Query {
	if sub == nil {
		panic("clickhouse: With called with nil sub-query for CTE " + name)
	}
	q.ctes = append(q.ctes, cte{name: name, sub: sub})
	return q
}

// WithUnion adds a named CTE whose body is a UNION ALL, under With's rules: its
// args come before the main query's, and it must not carry SETTINGS.
// Panics if u is nil.
func (q *Query) WithUnion(name string, u *UnionQuery) *Query {
	if u == nil {
		panic("clickhouse: WithUnion called with nil union for CTE " + name)
	}
	q.ctes = append(q.ctes, cte{name: name, union: u})
	return q
}

// Build assembles the SQL string and positional args.
// CTE args are emitted before main query args, matching ClickHouse document order.
func (q *Query) Build() (string, []any, error) {
	var sb strings.Builder
	var args []any

	// CTEs
	for i, c := range q.ctes {
		subSQL, subArgs, err := c.build()
		if err != nil {
			return "", nil, fmt.Errorf("cte %q: %w", c.name, err)
		}
		if i == 0 {
			sb.WriteString("WITH ")
		} else {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, "%s AS (\n%s\n)\n", c.name, subSQL)
		args = append(args, subArgs...)
	}

	// SELECT
	if len(q.selects) == 0 {
		return "", nil, errors.New("SELECT expressions are required")
	}
	sb.WriteString("SELECT ")
	sb.WriteString(strings.Join(q.selects, ",\n"))
	sb.WriteString("\n")
	args = append(args, q.selectArgs...)

	// FROM
	if q.from == "" {
		return "", nil, errors.New("FROM table is required")
	}
	sb.WriteString("FROM ")
	sb.WriteString(q.from)
	sb.WriteString("\n")

	// WHERE
	active := filterZero(q.wheres)
	for i, c := range active {
		if i == 0 {
			sb.WriteString("WHERE ")
		} else {
			sb.WriteString("AND ")
		}
		sb.WriteString(c.sql)
		sb.WriteString("\n")
		args = append(args, c.args...)
	}

	// GROUP BY
	if len(q.groupBy) > 0 {
		sb.WriteString("GROUP BY ")
		sb.WriteString(strings.Join(q.groupBy, ", "))
		sb.WriteString("\n")
	}

	// HAVING
	if len(q.havings) > 0 {
		sb.WriteString("HAVING ")
		sb.WriteString(strings.Join(q.havings, " AND "))
		sb.WriteString("\n")
		args = append(args, q.havingArgs...)
	}

	// ORDER BY
	if len(q.orderBy) > 0 {
		sb.WriteString("ORDER BY ")
		sb.WriteString(strings.Join(q.orderBy, ", "))
		sb.WriteString("\n")
	}

	// LIMIT BY
	if len(q.limitBy) > 0 {
		sb.WriteString("LIMIT ? BY ")
		sb.WriteString(strings.Join(q.limitBy, ", "))
		sb.WriteString("\n")
		args = append(args, q.limitByN)
	}

	// LIMIT
	if q.limit != nil {
		sb.WriteString("LIMIT ?")
		args = append(args, *q.limit)
	}

	sql := strings.TrimRight(sb.String(), "\n")

	if len(q.settings) > 0 {
		sql += "\nSETTINGS " + formatSettings(q.settings)
	}

	return sql, args, nil
}

func formatSettings(s []settingKV) string {
	parts := make([]string, len(s))
	for i, kv := range s {
		parts[i] = kv.format()
	}
	return strings.Join(parts, ", ")
}

// UnionQuery composes multiple Queries with UNION ALL.
type UnionQuery struct {
	queries  []*Query
	orderBy  []string
	settings []settingKV
}

// UnionAll creates a new UnionQuery from the given queries.
// Panics if any query is nil; pass non-nil *Query values or guard with a nil check before calling.
//
// Each query is held by reference; do not mutate one after passing it here. In particular,
// calling q.WithQueryCache(...) on an inner query after UnionAll() will cause Build() to panic,
// since SETTINGS are only valid on the outermost UnionQuery.
func UnionAll(queries ...*Query) *UnionQuery {
	for i, q := range queries {
		if q == nil {
			panic(fmt.Sprintf("clickhouse: UnionAll called with nil query at index %d", i))
		}
	}
	return &UnionQuery{queries: queries}
}

// OrderBy sorts every row of the union. ClickHouse applies an ORDER BY written
// after a union's last SELECT to that SELECT alone, so Build puts a union that
// has one in a subquery and sorts the subquery's rows.
func (u *UnionQuery) OrderBy(exprs ...string) *UnionQuery {
	u.orderBy = append(u.orderBy, exprs...)
	return u
}

// WithQueryCache enables the ClickHouse query cache with the given TTL in seconds.
//
// Apply only to the outermost UnionQuery. The Pug builder rejects SETTINGS on any
// non-outermost query; calling WithQueryCache on a Query passed to UnionAll(...) causes
// the outer Build() to panic. Repeated calls overwrite the previous TTL; the SETTINGS
// clause always contains exactly one (use_query_cache, query_cache_ttl) pair.
//
// Panics if ttlSeconds is not positive.
func (u *UnionQuery) WithQueryCache(ttlSeconds int) *UnionQuery {
	if ttlSeconds <= 0 {
		panic(fmt.Sprintf("clickhouse: UnionQuery.WithQueryCache: ttlSeconds must be positive, got %d", ttlSeconds))
	}
	u.settings = upsertSetting(u.settings, intSetting("use_query_cache", 1))
	u.settings = upsertSetting(u.settings, intSetting("query_cache_ttl", ttlSeconds))
	return u
}

// Build assembles the UNION ALL SQL and positional args.
func (u *UnionQuery) Build() (string, []any, error) {
	if len(u.queries) == 0 {
		return "", nil, errors.New("UnionAll requires at least one query")
	}

	parts := make([]string, len(u.queries))
	var args []any
	for i, q := range u.queries {
		if len(q.settings) > 0 {
			panic(fmt.Sprintf("clickhouse: query %d: SETTINGS is only allowed on the outermost UnionQuery; call WithQueryCache on the UnionQuery, not the inner Query", i))
		}
		sql, qArgs, err := q.Build()
		if err != nil {
			return "", nil, fmt.Errorf("query %d: %w", i, err)
		}
		parts[i] = sql
		args = append(args, qArgs...)
	}

	var sb strings.Builder
	union := strings.Join(parts, "\nUNION ALL\n")
	if len(u.orderBy) > 0 {
		sb.WriteString("SELECT *\nFROM (\n")
		sb.WriteString(union)
		sb.WriteString("\n)\nORDER BY ")
		sb.WriteString(strings.Join(u.orderBy, ", "))
	} else {
		sb.WriteString(union)
	}

	if len(u.settings) > 0 {
		sb.WriteString("\nSETTINGS ")
		sb.WriteString(formatSettings(u.settings))
	}

	return sb.String(), args, nil
}
