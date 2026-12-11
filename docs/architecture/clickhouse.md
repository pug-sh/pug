# ClickHouse

Detailed reference for ClickHouse query construction and storage (`internal/core/clickhouse`, `internal/deps/clickhouse`, `schema/clickhouse`). Linked from the root [`CLAUDE.md`](../../CLAUDE.md); read this when building ClickHouse queries, touching the events table, or adding materialized views.

## ClickHouse Query Builder

Use `internal/core/clickhouse/query.go` for building ClickHouse queries. It provides a type-safe query builder with parameterized arguments:

```go
import "github.com/pug-sh/pug/internal/core/clickhouse"

q := clickhouse.NewQuery().
    Select("project_id", "kind", "count() AS event_count").
    From("events").
    Where(clickhouse.Eq("project_id", projectID)).
    GroupBy("project_id", "kind").
    OrderBy("event_count DESC")

sql, args, err := q.Build()
```

Key types and functions:

- **`clickhouse.NewQuery()`**: creates a new query builder
- **`Condition`**: represents a WHERE clause with SQL + args; use builders like `Eq()`, `Neq()`, `Gt()`, `Lt()`, `Gte()`, `Lte()`, `RawCond()`
- **`And()`**, **`Or()`**: combine conditions (skip zero-value conditions)
- **`Query.Select()`**, **`Query.From()`**, **`Query.Where()`**, **`Query.GroupBy()`**, **`Query.OrderBy()`**, **`Query.Limit()`**: chain query parts
- **`Query.Build()`**: returns SQL string, args, and error

## ClickHouse Events Table

- **Engine:** `ReplacingMergeTree(insert_time)`: on merge, keeps the row with the highest `insert_time` per dedup key. Avoid `SELECT ... FINAL`: it forces synchronous deduplication at query time and is expensive. Background merges provide eventual consistency, which is sufficient for all current queries including per-user event history. Only use `FINAL` if a query has a hard correctness requirement that cannot tolerate transient duplicates.
- **Dedup key (ORDER BY):** `(project_id, toStartOfMinute(occur_time), kind, event_id)`; minute granularity matches the finest time resolution dashboards use (per-minute charts). Full-precision `occur_time` is stored in the column.
- **A time order reads in key order only when the key's minute leads it.** `toStartOfMinute(occur_time) DESC, occur_time DESC, event_id DESC` lists the same rows as `occur_time DESC, event_id DESC` from 1970 to 2106-02-07 06:28:15 UTC, since the minute keeps `occur_time`'s order there, but ClickHouse reads it in key order (`ReadType: InReverseOrder`, or `InOrder` ascending), where the plain order sorts every event in the range. On 30M events over a year, a 1000-event page took 47 ms at the median against 153 ms. `GetEventExplorer`'s time order is led this way (pinned by `TestExplorerTimeOrderReadsInKeyOrder`); `GetActivityFeed`, which reads one person's events, keeps the plain order. Read in key order, every part the range touches is a stream of its own, and the merge reads the newest chunk of each before it returns a row. `GetEventExplorer` turns off `read_in_order_use_buffering`, which ClickHouse 26.5 turns on for any filtered read: it buffers about 16 MiB of every part before the merge, so a 100-event page over 30 days of 43M events in 59 parts read 13.5M rows with it and 1.3M without (pinned by `TestExplorerTimeOrderDoesNotReadAhead`). `toStartOfMinute` returns a `DateTime`, which wraps outside that span: an event from 1969 would lead a newest-first page and end paging. So an explorer read with no time range keeps to the span, as a time range does, since it binds as a `DateTime` (`TestGetEventExplorer_AllTimeKeepsToTheMinuteKey`).
- **Event explorer sorts rely on lazy materialization.** Ordered by event name or by a property, the explorer ranks every event in the range, so it returns one page (at most 200 events, a proto rule) and no token. ClickHouse 26.5 reads the sort key for every event and the other columns, `auto_properties` and `custom_properties` among them, only for the rows that survive the `LIMIT` (on by default, up to `query_plan_max_limit_for_lazy_materialization`, 10000 rows); `TestExplorerSortedOrdersReadMapsLazily` pins it on the plan. That is why a property sort takes only one of the 28 promoted columns, and why the seven plain `String` columns among them (`$url`, `$pathname`, `$referrer`, `$pageTitle`, `$browserVersion`, `$city`, `$osVersion`; the rest are `LowCardinality`, `Bool` or numbers) need a range of at most 361 hours: the last 14 days counted from a local midnight, when they include the day the clocks go back. The query reads 16 rows past the page and lists each `event_id` once, since a redelivered event has a row per delivery until a merge folds them. A page holding more than 16 copies comes back short.
- **Partitioning:** `PARTITION BY toYYYYMM(occur_time)`; ReplacingMergeTree **never** deduplicates across partitions.
- **occur_time stability:** `occur_time` is required (enforced by proto validation). Clients must send a stable value on retries: a different value that crosses a minute boundary lands in a different sort-key bucket (dedup fails); if it crosses a month boundary it lands in a different partition (permanent duplicate).
- **A PropertyValue variant the worker predates sends the whole batch to the DLQ.** The worker validates each `EventBatch` before translating it, and a case it predates arrives as an unknown field with the oneof unset, so the batch fails `oneof.required`. Roll the events worker out no later than the server when adding a case. Past that check, the proto-to-Variant translator maps each `*commonv1.PropertyValue` oneof case to its typed `chcol.Variant` slot; a variant it cannot map drops only that key, counted by `events.property_dropped_total{reason}` (enrichment's parse failures use the same metric with `stage="enrichment"`). The SDK is not signalled either way; it still sees `accepted=N` for the batch.

## ClickHouse Materialized Views

Pure ClickHouse-to-ClickHouse aggregation work (read from CH, aggregate, write to a CH rollup table, no external side effects) belongs in a materialized view, not a Go cron worker. CH-native scheduling, lifecycle, and refresh history (`system.view_refreshes`) come for free, and refreshable MVs read `FROM ... FINAL` once per refresh instead of forcing every dashboard query to pay that cost.

Pick the MV flavor based on whether aggregates are mergeable and whether the source needs dedup:

| Flavor                                              | When to use                                                                                              | Mechanics                                                                                                                                |
| --------------------------------------------------- | -------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------- |
| Incremental (`TO target`, no `REFRESH`)             | Source is append-only and aggregates are partial-state-mergeable (`countState`, `maxState`, `sumState`)  | Runs as an insert trigger. Rollup uses `AggregatingMergeTree` with `*State`/`*Merge` aggregates. No staleness, no watermark, no `FINAL`. |
| Refreshable rebuild (`REFRESH EVERY ... TO target`) | Whole-table rebuild from a current-state source (e.g. `profiles`) where late-binding `FINAL` matters     | Replaces the entire target on every refresh. Bounded staleness equal to the refresh interval.                                            |
| Refreshable APPEND (`REFRESH EVERY ... APPEND TO`)  | Need `FROM events FINAL` for dedup and prefer incremental scan to full rebuild                           | Requires a closed-bucket watermark (below). Rollup engine should dedup on bucket key, e.g. `ReplacingMergeTree(last_seen)`.              |

Default to incremental when both conditions hold; refreshable MVs trade refresh-interval staleness and watermark complexity for `FINAL`, only worth it when you actually need it. Concrete examples in `schema/clickhouse/migrations/004_create_filter_schema_mvs.sql`: `event_names_mv` is incremental, `property_keys_profile_current_mv` is refreshable rebuild. No view is refreshable APPEND today. 004's `property_keys_event_buckets_mv` was, until migration 016 moved event property keys to the incremental `property_keys_event_monthly_mv`, because the APPEND view's window never read an event that landed more than 10 to 15 minutes after its `occur_time`. Migration 017 dropped the old view and its table.

**Property keys backfill (016).** The incremental view counts only events inserted after 016 runs, so a key seen only in older events is missing from the picker until this runs once, by hand, after migrating. A second run counts the older events twice, and so does a re-run after a failure that wrote some rows. Its cutoff is goose's whole-second timestamp for 016, so an event inserted within that second can be missed or counted twice. Its `SETTINGS` line lifts ClickHouse's cap of 100 partitions per insert block, since history can span more than 100 UTC months.

```sql
INSERT INTO property_keys_event_monthly
SELECT project_id, map_type, kind, month, key, value_type, event_count, first_seen, last_seen
FROM (
    SELECT project_id, 'auto' AS map_type, kind, toYYYYMM(occur_time, 'UTC') AS month,
        tupleElement(kv, 1) AS key, variantType(tupleElement(kv, 2)) AS value_type,
        count() AS event_count, min(occur_time) AS first_seen, max(occur_time) AS last_seen
    FROM events FINAL
    ARRAY JOIN arrayZip(mapKeys(auto_properties), mapValues(auto_properties)) AS kv
    WHERE notEmpty(auto_properties)
      AND insert_time < (SELECT toDateTime64(max(tstamp), 3) FROM goose_db_version WHERE version_id = 16 AND is_applied)
    GROUP BY project_id, map_type, kind, month, key, value_type
    UNION ALL
    SELECT project_id, 'custom' AS map_type, kind, toYYYYMM(occur_time, 'UTC') AS month,
        tupleElement(kv, 1) AS key, variantType(tupleElement(kv, 2)) AS value_type,
        count() AS event_count, min(occur_time) AS first_seen, max(occur_time) AS last_seen
    FROM events FINAL
    ARRAY JOIN arrayZip(mapKeys(custom_properties), mapValues(custom_properties)) AS kv
    WHERE notEmpty(custom_properties)
      AND insert_time < (SELECT toDateTime64(max(tstamp), 3) FROM goose_db_version WHERE version_id = 16 AND is_applied)
    GROUP BY project_id, map_type, kind, month, key, value_type
)
SETTINGS max_partitions_per_insert_block = 0;
```

**Dashboard dimensional rollup (incremental, EAV).** `dashboard_event_rollup_daily` (migration 006, extended by 009) is an `AggregatingMergeTree` keyed by `(project_id, kind, dim_name, day, dim_value, cookieless, bot)` (migration 011 appended the `cookieless` key column, 012 the `bot` one) storing `SimpleAggregateFunction(sum, UInt64)` event counts and `AggregateFunction(uniq, String)` distinct-user state. Its incremental MV `ARRAY JOIN`s every event into one row per materialized auto-property dimension (twenty since 009) plus a synthetic `$__total__` row (21 rows/event), so a single table answers both breakdown and total trends/segmentation. **Dimension values must read promoted auto-property columns** (`country`, `browser`, `pathname`, `channel`, and so on), not `auto_properties['$...']` map keys, because ingest strips promoted keys into dedicated columns at write time. The **latest** MV definition (012's `MODIFY QUERY`) is the one pinned against the Go list and `PropertyExpr` / `AutoPropertyProjectionFor` (`TestMaterializedDimsMatchMigration`, `TestMigration012PromotedDimExprsMatch`); migrations 006, 009 and 011 are frozen at their historical content (`TestMigration006Frozen`, `TestMigration009Frozen`, `TestMigration011Frozen`). Reads re-aggregate the partial states with `sum(cnt)` / `uniqMerge(uniq_state)` (no `FINAL`): trends `GROUP BY` the derived time bucket (`granularityFunc(toDateTime(day))`), `kind`, and the top-N-bucketed breakdown value; segmentation is a single scalar aggregate over the window with no `GROUP BY`. The routing predicate and rollup query builders live in `internal/core/insights/rollup.go`.

**30-minute UTC rollup.** `dashboard_event_rollup_30m` (migration 018) has the daily rollup's columns and dimensions with `bucket DateTime('UTC')`, a 30-minute UTC bucket, in place of the server-local `day`, partitioned by its UTC month. Migration 018 creates the table, and 019, a Go migration, builds it: an MV with a cutover on `insert_time` read from ClickHouse's clock, then a backfill of every row stamped before it, one UTC month at a time, so each event lands once. The MV gets its final name last, which marks the build finished; `pug clickhouse rebuild-rollup` runs the same build on demand. Reads switch to it with `PUG_ROLLUP_30M_ENABLED`. See [utc-rollup.md](utc-rollup.md).

**Accepted accuracy tradeoff (incremental rollup vs. dedup).** The rollup key omits `event_id` and the incremental MV sums `count()` at insert time, so it cannot dedup the at-least-once retries/redeliveries that the raw `events` `ReplacingMergeTree(insert_time)` collapses on merge. Consequently `TOTAL` and `PER_USER_AVG` served from the rollup over-count vs. the raw builders by the pipeline's redelivery rate, permanent and monotonic (the raw side converges to truth post-merge; the rollup never does). `UNIQUE_USERS` is immune (`uniqState` on `distinct_id` is idempotent). Accepted as a bounded inaccuracy for dashboard visualization; the divergence emerges only after the raw side merges, so a parity test must force a merge (or read raw `FINAL`) to observe it. For exact reconciliation with the raw insights path, switch to the refreshable-`APPEND` + `FROM events FINAL` + closed-bucket-watermark flavor above.

**Dashboard session rollup (dropped).** Migration 014 dropped `dashboard_session_rollup` (migration 007) and its MV, the MV first. Session insights always run on raw `events` ([insights.md](insights.md#session-insights)).

**Extending a live rollup (the migration-008/009/010 pattern).** The app is live, so rollup schema changes must never lose or double history. Three rules, each load-bearing:

1. **`MODIFY QUERY`, never DROP then CREATE.** `ALTER TABLE <mv> MODIFY QUERY` swaps a TO-table MV's SELECT atomically (supported on ClickHouse 26.5); dropping and recreating would lose *all* dims (including `$__total__`) for events inserted in the gap, permanently (rollups never reconcile).
2. **EAV rollup: delta backfill restricted to the NEW `dim_name`s.** New EAV key rows are disjoint from every existing row (`dim_name` is in the ORDER BY key), so there is no merge hazard; and existing dims must NOT be re-inserted (a full-list backfill would double their `cnt`). The sub-second overlap between MODIFY and INSERT can double-count new-dim `cnt` only (`uniq_state` is idempotent). Accepted, same class as the redelivery over-count; a cutoff can't fully close it because an insert in flight during MODIFY is ambiguous either way.
3. **State-column rollup: partial-column backfill INSERT.** List ONLY the key columns + the new `AggregateFunction` states; omitted state columns take their implicit default (the **empty aggregate state, which is the merge identity**), so existing counts/durations/entry-exit states are untouched. This is the one backfill that is silently catastrophic if done naively (re-inserting `countState()` doubles every session's event count). The argMin/argMax states are idempotent under duplicate merge, so the overlap between MODIFY and INSERT is harmless here.

When the new dims derive from new columns (008), the derivation mutation lives in the **column** migration only and the rollup migration assumes an already-derived table; both run in the same PreSync job, so a copy of the mutation in the rollup migration would be a guaranteed no-op full-table rewrite, plus a second copy of the hairiest SQL in the repo to keep in sync. The rows that miss the mutation (ingested by old binaries between the migrate job and the last old pod draining) are recovered by re-running the mutation, the DELETE and the backfill by hand, which is the one repair path for every such gap (see [web-analytics.md](web-analytics.md)'s deploy runbook). The mutation is pinned against the Go deriver by `TestIntegrationWebAnalytics/mutation_008_matches_attribution_derive`, over a corpus, not totally: since issue #81 the two deliberately diverge on google product hosts and webmail, and `TestMutationCorpusStaysWithin008Semantics` keeps the corpus clear of them (see [web-analytics.md](web-analytics.md)). Shipped migrations are never edited; the frozen-content tests enforce that the extension lands as a new migration.

**Adding a key column to a live rollup (the migration-011 pattern).** Migration 011 gave `dashboard_event_rollup_daily` a `cookieless` key column (computed in the MV as `toUInt8(startsWith(distinct_id, 'cookieless-'))`) so user-count reads exclude with `WHERE cookieless = 0` while TOTAL reads merge both key values. The `uniq_state` rows *are* split by the new key; correctness comes from `uniqMerge` being merge-safe across both values, so an unpredicated read is exact and both toggle states stay fast-path. Two constraints discovered the hard way, now load-bearing: (a) the column must join the ORDER BY **in the same ALTER that adds it** (`ADD COLUMN ..., MODIFY ORDER BY (...)`, the only position ClickHouse accepts for a new key column), and (b) it must carry **no DEFAULT expression**: ClickHouse rejects defaulted columns joining a sorting key (code 36); a bare `UInt8` reads the type default 0 on pre-011 rows, which is historically exact since no cookieless rows predate the migration, so there is **nothing to backfill**. 011 also `MODIFY QUERY`s the 005 activity-states MV with `WHERE NOT startsWith(distinct_id, 'cookieless-')` (cookieless visitors must not mint derived persons: [profiles.md](profiles.md)). The prefix literal is pinned to `cookieless.IDPrefix` by `TestMigration011CookielessPrefixMatchesGo`; 009 is frozen by `TestMigration009Frozen` now that 011 restates the MV. Migration 012 repeats the pattern for `bot` (`toUInt8(bot)` from the promoted events column) on **both** rollups and freezes 011 in turn; `TestMigration012BotKeyColumns` pins the event rollup's half, including that the restated event MV keeps the `cookieless` key. The `include_bots` toggle predicates on the event rollup's key (`WHERE bot = 0`, inclusion = no predicate), so both toggle states stay fast-path; `TestIntegrationBotTagging` proves rollup and raw parity in both.

**Closed-bucket watermark pattern (refreshable APPEND).** To keep refreshes idempotent and avoid double-counting, scope the source filter to closed buckets keyed off **event time**, not insert time:

```sql
WHERE occur_time >= toDateTime64(toStartOfFiveMinutes(now() - INTERVAL 15 MINUTE), 3)
  AND occur_time <  toDateTime64(toStartOfFiveMinutes(now() - INTERVAL 5 MINUTE) + INTERVAL 5 MINUTE, 3)
```

Bound the raw column. On ClickHouse 26.5, `FINAL` turns off partition and min-max pruning, so the sort key is the only index a refresh gets. The events sort key holds `toStartOfMinute(occur_time)`. A filter on `toStartOfFiveMinutes(occur_time)` can't use it and reads every granule. Raw bounds let the key skip most granules, but the refresh still touches every part. The bounds are `DateTime64`. Under `FINAL` that changes nothing. Without it, a `DateTime` upper bound can skip a part (see the `time.Time` bind note under ClickHouse Query Builder Conventions).

The trailing 5-minute lag ensures the most recent bucket is closed before it's read; the 15-minute window covers retries and slightly-late events. Late-arriving rows still bucket by their original `occur_time`, and the rollup's `ReplacingMergeTree(last_seen)` collapses retried bucket rows on background merge. An event that lands later than the window is never read.

**Use a Go worker, not an MV, when** the work has external side effects (NATS publish, API calls, Postgres writes; e.g. the campaign scheduler at `internal/app/workers/scheduler/scheduler.go`), needs multi-step orchestration, or reads from non-CH sources.

**Version requirement.** Refreshable MVs went stable in ClickHouse 24.10. Pug's dev infra pins `clickhouse/clickhouse-server:26.5` (`infra/dev/docker-compose.yaml`), so the requirement is satisfied; verify before relying on the feature in any new environment.

New MVs go in `schema/clickhouse/migrations/` as goose migrations; pair the rollup table DDL and the `CREATE MATERIALIZED VIEW` statement in the same migration file.

**Migration editing rule.** If a migration has **never** been applied in any environment whose state must be preserved (for example production, staging, or a shared dev DB), it is acceptable to edit that migration in place. Once a migration has been applied anywhere that matters, treat it as immutable and add a new forward migration instead. Do not create a follow-up migration solely to rewrite an unapplied migration.

## ClickHouse Query Builder Conventions

- Prefer `internal/core/clickhouse` query builder for ClickHouse query construction in core packages (`insights`, `events`, filters-related query helpers).
- Use parameterized limits (`LIMIT ?`) through `Query.Limit(...)` and pass `int64` values consistently.
- Use `RawCond(...)` only for expression-level fragments that are awkward to model otherwise (for example `occur_time >= now() - INTERVAL 30 DAY` or `IN ?` tuple bindings). Keep full query structure (`SELECT/FROM/WHERE/GROUP/ORDER/LIMIT`) in the builder.
- For property-values query helpers, query builder methods now return build errors; callers must propagate those errors instead of relying on raw-SQL fallbacks.
- **Top-k crash on mixed fixed-length sort keys (CH 26.5+).** A wide-table `ORDER BY <DateTime64> DESC, <UUID> DESC LIMIT n` crashes with `TYPE_MISMATCH` in `__topKFilter` (the events pagination shape: `occur_time` + `event_id`), but only when lazy materialization defers wide `Map(Variant)`/`JSON` columns past the `LIMIT`. Call `Query.DisableTopKDynamicFiltering()` on such queries (see `GetEventExplorer`, `GetActivityFeed`). A sort key containing a variable-length column (`String`) is auto-exempt by ClickHouse; profiles pagination (an epoch-millis `Int64` + `id String`) needs no opt-out (verified on 26.5.1 with `create_time` + `id String`; the `String` is what exempts it). Remove the opt-out once upstream fixes the mis-typing.
- **A `time.Time` bound to `?` is formatted to whole seconds.** clickhouse-go's client-side bind formats every positional time argument at second precision (`format(tz, Seconds, v)`), so a comparison against a `DateTime64(3)` column loses the milliseconds. The bound is also a `DateTime`. Compared strictly (`<` or `>`) with one, ClickHouse 26.5's min-max index skips a part whose rows all fall in the boundary second, until that part merges. So `Gte`, `Gt`, `Lte` and `Lt` bind a `time.Time` as epoch milliseconds instead: `col < fromUnixTimestamp64Milli(toInt64(?), 'UTC')` with an `int64`. A time finer than a millisecond rounds the way that keeps the comparison: up for `>=` and `<`, down for `>` and `<=`. Converting the value leaves the column bare, so partition, min-max and primary-key pruning all still apply (`EXPLAIN indexes = 1` shows the min-max condition as the exact open bound). Every window on a raw read goes through them, so `[from, to)` holds to the millisecond at both ends (`TestIntegration_RawWindowEndsKeepTheirMilliseconds`, `TestGetEventExplorer_WindowEndsKeepTheirMilliseconds`). A raw SQL string with a `?` gets none of this: bind the `int64` and convert it the same way, as the explorer's keyset seek (`afterCursor`) and audience rules do. Retention's events cut binds `toDateTime64(?, 3)`, which is exact because a cut is always a month's first midnight. A keyset seek needs the milliseconds as much as a window does: seeking from the start of the boundary row's second skips every row after it in the same second. Order and seek on `toUnixTimestamp64Milli(col)` against an `int64`, as `GetProfileSessions` and profiles `List` do, or compare the bare column with the converted bound, as the explorer and feed do. `TestEventPaging_WithinOneSecond` pages events from one second, one at a time, in both directions.
