# A 30-minute rollup of numeric event properties

## Why

A dashboard tile that sums, averages, or takes the minimum or maximum of a custom
event property reads raw `events` on every load. No rollup holds property
values, so `rollupAggExpr` turns SUM, AVG, MIN and MAX away from both event
rollups.

On a busy project that read is the most expensive one a dashboard makes:

- `events` is ordered by project, then minute, then kind, so a tile over one kind
  still reads every event the project sent in its window.
- Each of those rows has its whole `custom_properties` map read to find one key,
  whose value is then parsed from text.
- The cost grows with the project's volume and with the window. A 30-day tile
  reads 30 days of the project's events, and a new project's tiles slow every day
  until their window is full.

The 60-second query cache can't help: the app ends a live window at the current
millisecond, so no two loads send the same query. A cache in front of it would
still pay the full scan on every first load.

Typical tiles: total time in the app (SUM of a duration property on one kind),
average duration by day (AVG), and average duration per kind (top K by event kind
with AVG).

## Goals

- Trends, segmentation and top K by event kind tiles that use SUM, AVG, MIN or
  MAX of a custom property, with no filters and no breakdown, read a 30-minute
  rollup in every zone that the 30-minute event rollup serves
  ([utc-rollup.md](utc-rollup.md)). Such a tile reads about two rows per
  30-minute bucket instead of every event in its window.
- A rollup-served tile returns what the raw path returns: exactly for integer
  values, and within floating-point rounding for fractional ones (section 5),
  apart from the documented duplicate over-count.
- No list of properties to keep. Every custom property whose value reads as a
  number is rolled up, history included, so a new tile on any property is fast
  from its first load.
- Rebuilding this rollup, and the event rollup once the second pull request
  lands (section 9), leaves `PUG_ROLLUP_30M_ENABLED` on and every reader on a
  complete table (section 6).

## Non-goals

- Top K by user. Ranking people needs a person in the key (see Later).
- `$` properties as the aggregated property. They read promoted columns and the
  auto map (`AutoPropertyProjectionFor`), and stay on raw events.
- Filters, breakdowns and minute granularity, as for the event rollup.
- A trends request that mixes SUM, AVG, MIN or MAX with a count metric. It stays
  on raw events.
- Exact parity under duplicate delivery (section 5).
- No proto change. No field or RPC is added or renamed.

## Anti-goals

- A tile whose number moves by more than float rounding or the duplicate caveat
  when it starts reading the rollup.
- An insert path made noticeably slower for every project.
- A table that one careless sender can grow without bound relative to what it
  sent.
- A rebuild that fails an insert into `events`, or lets a reader see a partial
  table.

## Approaches

1. **A new table beside the 30-minute event rollup. Chosen.** One row per
   project, 30-minute bucket, kind, property and bot flag, holding the count,
   sum, minimum and maximum of that property's values. It is built, switched on
   and cut at a window's edges the way the 30-minute event rollup is, and changes
   nothing that table serves.
2. **Numeric maps on the existing 30-minute rollup.** Sum, count, minimum and
   maximum maps keyed by property, on every row of `dashboard_event_rollup_30m`.
   Breakdowns by the materialized dimensions would come with it. But it means
   rebuilding or delta-backfilling the table every count tile reads, and storing
   each event's values once per dimension, 21 times. No tile needs a numeric
   breakdown today.

Ruled out:

- **Caching.** The cache never sees a repeated query (Why).
- **An aggregate projection on `events`.** A projection's GROUP BY can't range
  over a map's keys, so it would take one projection per property.
- **A column per property.** Every new property would need a migration before its
  tiles were fast.
- **Bucketed Map storage alone.** Storing the maps in key buckets, a separate
  change, about halves what such a tile reads from the map, but the tile still
  reads every event in its window.

## 1. What counts as a number

The raw aggregations read a property as `toFloat64OrNull(chq.PropertyExpr(key))`:
the value cast to text, then parsed. That is `aggregationExpr` and
`aggregationExprIf` for trends and segmentation, and `topKMetricPartsFor` for top
K. Numeric filters read the typed slots first (`propertyNumericExpr`), but the
aggregations don't. For a `Float64` the two can differ in the last bit where the
server parses text with `precise_float_parsing = 0`: 26.5's default (see the
comment on `propertyNumericExpr`), while 26.7 and later default it to 1. The
rollup reads each value the aggregations' way, so under one setting it agrees
with them value for value. Its view parses a value when the event is inserted,
though, and raw reads parse at query time. After an upgrade that changes the
setting, as one to 26.7 or later does, rows rolled up before it keep the old
reading while raw and the edge reads use the new one: MIN and MAX can then
differ from raw in the last bit, and SUM and AVG by the rounding that adds up.
`pug clickhouse rebuild-rollup --rollup numeric` after such an upgrade reads
every value again under the new setting.

Two functions in `internal/core/clickhouse` build that read, and both paths call
them, so the paths can't drift:

- the text of a map value, `ifNull(CAST(<value> AS Nullable(String)), '')`, which
  `mapPropertyExpr` already builds for a custom key over
  `custom_properties['<key>']`, and the view builds over each value of the map;
- the number in a text, `toFloat64OrNull(<text>)`, which the three aggregation
  sites apply to `PropertyExpr(key)`, and the view to the text above.

`PropertyExpr` reads `screenName` from its copied column, whose text is exactly
the map read's (migration 020), so it gives the same number. The build package
may import `internal/core/clickhouse`: `internal/testutil` already does, and only
`insights` has to stay out of the migrations' imports.

What reads as a number. Each row was checked against raw on 26.5 and
26.8.65.19, and the tests pin it (section 8):

| Stored as | Values | Read as |
|---|---|---|
| Int64 | `42`, `-7`, `0` | the integer as a double |
| Int64 | `9007199254740993` (2^53 + 1) | rounded: `9007199254740992` |
| Float64 | `0.1`, `12.5` | the number |
| Float64 | `1.7091` | `1.7091`; with `precise_float_parsing = 0`, `1.7090999999999998` |
| Float64 | `5e-324` | `5e-324`; with `precise_float_parsing = 0`, `0` |
| Float64 | NaN, Inf | NaN, Inf |
| String | `"12.5"`, `"1e3"`, `"+5"`, `"0012"`, `".5"`, `"5."`, `"98765"` | the number |
| String | `"nan"`, `"NaN"`, `"inf"`, `"Infinity"`, `"-inf"`, `"1e400"` | NaN or an infinity |
| String | `""`, `"abc"`, `" 42"`, `"42 "`, `"0x1A"`, `"1,5"`, `"1_000"` | not a number |
| Bool, DateTime64 | `true`, any date | not a number |

Ingest stores a property's value with the type it was sent as
(`propertyValueToVariant`), so text that looks like a number stays text and is
read through the String rows above.

A value that reads as NaN makes a raw SUM or AVG NaN over any window that holds
it, and the rollup's too; so do `+Inf` and `-Inf` in one window. MIN and MAX skip
NaN on both paths, in any order of rows, unless every value is NaN.

## 2. Schema

```sql
CREATE TABLE IF NOT EXISTS dashboard_numeric_rollup_30m (
    project_id String,
    bucket     DateTime('UTC'),
    kind       LowCardinality(String),
    property   LowCardinality(String),
    bot        UInt8,
    cnt        SimpleAggregateFunction(sum, UInt64),
    value_sum  SimpleAggregateFunction(sum, Float64),
    value_min  SimpleAggregateFunction(min, Float64),
    value_max  SimpleAggregateFunction(max, Float64)
) ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(bucket)
ORDER BY (project_id, kind, property, bucket, bot);
```

- `bucket` is the event rollup's 30-minute UTC bucket, so `splitRollup30m`,
  `bucketExpr` and `tzx.OffsetsAligned` apply unchanged.
- **Property rows.** One per property that had a numeric value, per (project,
  bucket, kind, bot). `cnt` counts the events whose value read as a number, and
  `value_sum`, `value_min` and `value_max` aggregate those values.
- **Event rows.** One more per (project, bucket, kind, bot), with `property =
  '$__events__'`. Its `cnt` counts every event of the kind, and its value columns
  are 0. Raw trends return a point, 0, for a bucket whose events of the kind lack
  the property. Raw top K by kind likewise lists every kind in the window, at 0
  for one that lacks it. Reading these rows alongside the property's gives the
  rollup the same rows. `custom_properties` never holds a `$` key, so the name
  can't collide with a property.
- `bot` keeps `include_bots` on the fast path, as on the event rollup. There is
  no `cookieless` column: SUM, AVG, MIN and MAX count all traffic
  (`excludeCookielessForAgg`). Routing checks that rule (section 5), so if it
  ever changes, these tiles go raw instead of miscounting.
- The sort key puts `property` right after `kind`, so a tile reads only its
  property's rows and the event rows. `property` is `LowCardinality(String)` like
  `kind`, which the sender names too.
- The table is read without `FINAL`, as the event rollup is: every read
  aggregates its rows again, so unmerged parts give the same answer.

## 3. Build

The view runs over `events`:

```sql
SELECT
    project_id,
    toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC') AS bucket,
    kind,
    p.1 AS property,
    toUInt8(bot) AS bot,
    count() AS cnt,
    sum(p.2) AS value_sum,
    min(p.2) AS value_min,
    max(p.2) AS value_max
FROM events
ARRAY JOIN arrayConcat(
    [('$__events__', 0.)],
    arrayMap(kv -> (kv.1, assumeNotNull(kv.2)),
        arrayFilter(kv -> isNotNull(kv.2),
            arrayMap((k, v) -> (k, <the number read of v>),
                mapKeys(custom_properties), mapValues(custom_properties))))
) AS p
GROUP BY project_id, bucket, kind, property, bot
```

`<the number read of v>` is section 1's two functions applied to the map value.

It is built the way the event rollup is (utc-rollup.md, section 4):

1. The view is created under a building name, with a cutover on `insert_time` 30
   seconds ahead by ClickHouse's clock.
2. The build waits until that clock is 2 minutes past the cutover.
3. It backfills every event stamped before the cutover, one UTC month at a time.
4. It renames the view last, which marks the build finished. A build that loses
   ClickHouse's answer to the rename, its connection broken, can't tell whether
   it ran: its error says that the build may have finished, and which view to
   look for.

A `rollup30m.Rollup` value per table holds the table, the view's two names, the
SELECT, and the column and key lists, so both tables share one build and its
tests. Migration 019's rule carries over: a finished build is kept,
and an unfinished one is started over.

- **Migrations.** Two, as for 018 and 019: 021 creates the table, and 022, in
  Go, builds it.
- **Rebuilds.** `pug clickhouse rebuild-rollup` gains `--rollup numeric`;
  without it the command rebuilds the event rollup, as today. This rollup,
  once built, is rebuilt by swapping a copy in (section 6), and so is the event
  rollup once the second pull request lands (section 9). `--truncate` keeps
  its meaning for both: an in-place rebuild that empties the table first and
  needs `PUG_ROLLUP_30M_ENABLED` off on every server until it has finished. It
  is the fallback where a swap can't run, and the way to start an unfinished
  build over.
- **One run at a time.** Every build and rebuild of a table, by a migration or
  by `rebuild-rollup`, first takes its lock, `<t>_build_lock`: a Memory table
  holding the time the run started and a random id for the run, whose comment is
  the id of the ClickHouse server it was taken on (`serverUUID()`). A run
  creates that table under a name of its own, `<t>_build_lock_<run id>`, and
  renames it to the lock's. A rename onto a table that exists fails, where a
  create beside one reports success with ClickHouse's `create_if_not_exists`
  setting on, as a URL or a profile can set it. So a second run's rename fails,
  and that run drops its own table and refuses. Two runs at once would backfill
  one copy twice, and a swap would then serve it. How a run ends decides what
  happens to its lock:
  - finished, failed or stopped by a signal: the run drops its lock, retrying
    for 30 seconds while ClickHouse can't be reached. A run still cut off then
    from a ClickHouse that kept running leaves its lock as a killed run does,
    and its error names the drop to run;
  - cut off by a restart of ClickHouse: a Memory table keeps no rows across a
    restart, so the lock is left empty, and the next run takes an empty lock
    over (`DROP TABLE ... IF EMPTY`, then its own rename). A run that outlived
    the restart, waiting out its cutover, stops at its next step, since a run
    checks before each step and each month of its backfill that the lock still
    names it, and stops with `ErrLockLost` if not. A lock taken on another
    server only looks empty: in a service of several, such as ClickHouse Cloud,
    each shows the table, but a Memory table's rows stay on the server that
    wrote them. A run refuses such a lock, naming that server;
  - killed outright, its process gone: the lock stays with its row, and the
    next run refuses, naming when the dead run started. Drop the lock by hand
    once no run is going (section 9). A run killed between its create and its
    rename leaves its own table, `<t>_build_lock_<run id>`, instead. No run
    reads that table, so it blocks nothing, and it can be dropped.

  The down migrations take the lock too, and refuse while a run holds it: a
  build going on beside one could name its view after the down had dropped it,
  over a table the down had emptied. They drop every view and any copy a
  stopped swap left, so no view keeps writing after them.
- **One connection.** A run sends every statement over one connection
  (`*sql.Conn`), which `database/sql` never retries. Through the pool, a
  statement whose reply was lost is sent again: clickhouse-go reports a broken
  connection as `driver.ErrBadConn` even after ClickHouse ran the statement,
  so a month's backfill would be counted twice and an `EXCHANGE TABLES` undone.
  On one connection, the run stops at the break instead, and a restart of
  ClickHouse, which breaks it, stops a run that would have outlived it. Only the
  release of the lock, and a stopped rebuild's drop of its copy (section 6), go
  through the pool, since a broken connection can send neither, and each reads
  the lock and drops on one connection of it: through the pool itself, a drop of
  the lock whose reply was lost would be sent again, dropping a lock another run
  had taken since. That connection must reach the run's own server, since a URL
  can name several, and the lock would look lost on any other: a run tries new
  ones for up to 30 seconds. A run that fails only at that release says it
  finished.
- **The native protocol.** Over HTTP each statement is a request of its own, and
  a restart of ClickHouse between two stops nothing. So a run refuses with
  `ErrNotNative`, before it takes the lock, unless `system.processes` says its
  query came over the native protocol. For a user who may not read that table,
  the query's `Host` header tells instead (`getClientHTTPHeader`): every HTTP
  request carries one, and no native query does. A run that can read neither, as
  where the user's profile also locks the setting
  `allow_get_client_http_header`, refuses too, naming the grant and the setting,
  so none goes on over a protocol it doesn't know.
- **No limit but each month's.** Each month's INSERT runs under a deadline of its
  own, an hour unless `--max-execution-time` says otherwise: clickhouse-go
  bounds a statement otherwise only by the connection's read timeout, 300
  seconds by default, which it sets once as the statement starts and never
  renews, so a longer month would break the connection on every run. Nor does
  the connection expire, however long the run takes: clickhouse-go fails every
  statement on one once it is an hour old, or the URL's `conn_max_lifetime`, so
  `pug migrate`, whose runner holds a connection of its own for all its
  migrations, and `rebuild-rollup` open theirs with no such limit (`OpenDB` in
  `internal/deps/clickhouse`). Its memory cap, `max_memory_usage` (4 GiB unless
  `--max-memory-usage` says otherwise), bounds a month's keys less than it
  seems: the INSERT spills its GROUP BY to disk at half the cap, and writes its
  parts with `optimize_on_insert` off, since the merge on insert would copy
  each block and every read sums across parts anyway, so a month whose keys
  outgrow the cap still finishes, only slower. The spill point counts the
  whole query's memory, not only the GROUP BY's, so a month whose read alone
  passes half the cap spills too, and takes longer for the same rows; a larger
  `--max-memory-usage` raises the point.
- **The user's profile.** clickhouse-go sends a month's deadline on as
  `max_execution_time`, 5 seconds later, and the ClickHouse user's profile can
  refuse that. So before it changes anything, a run reads from `system.settings`
  what the profile lets the user set:
  - a cap on `max_execution_time` (a `max` constraint): the default hour drops
    to 6 seconds under the cap, and the run logs it. A `--max-execution-time`
    over that is refused, naming the cap, and so is a cap of 7 seconds or
    less, which leaves a month no time;
  - a minimum on `max_execution_time` (a `min` constraint): a default hour
    under it rises to it, and the run logs it. A `--max-execution-time` under
    it is refused, naming it, and so is a minimum over what the cap allows. A
    deadline at the minimum sends about 4 seconds more, which the minimum
    takes;
  - a `max_execution_time` the user can't change (a `readonly` constraint):
    the run refuses `--max-execution-time`. Where the profile fixes it at a
    whole number of seconds, 7 or more, each month runs under a deadline about
    4 seconds shorter, which clickhouse-go sends on as the profile's own
    value, the one value the profile takes, so a month can outlast the
    connection's read timeout. Where it fixes it at 0, no limit, or at a
    fraction of a second, which no deadline clickhouse-go sends can match, or
    under 7 seconds, a month runs under no deadline of its own, bounded by the
    profile's `max_execution_time` and by the connection's read timeout, 300
    seconds unless the URL sets `read_timeout`, as `?read_timeout=2h` does. A
    month whose connection breaks then fails, naming `read_timeout`;
  - values of `max_execution_time` it refuses (a `disallowed` constraint): a
    run whose months would send one, 4 seconds over their deadline, or either
    whole second 4 to 5 seconds over one with a fraction, is refused, naming
    it. It picks no other deadline, so the refusal names the value to take off
    the list, or a `--max-execution-time` to give.

  Every read a run acts on, each month's INSERT included, sets all eleven
  overflow modes (`timeout_overflow_mode`, `group_by_overflow_mode` and the
  rest) to `throw`. Under `break`, or `any` for a GROUP BY, a read that reached
  one of the profile's limits would return part of its answer and succeed: a
  month would pass as built, and a read of a rollup's floors would miss
  projects, which a rebuild would take for purged (section 6). The settings go
  in each statement's SETTINGS clause, since clickhouse-go's `WithSettings`
  replaces a context's settings rather than adding to them. The months' INSERTs,
  and a rebuild's reads of `events`' floors, also apply the deletes still
  running on `events`, which the run's other reads don't (section 6), and no
  read uses the query condition cache. Each month's INSERT sets
  `max_memory_usage` and `max_bytes_before_external_group_by` and turns
  `optimize_on_insert` off, and a rebuild queues its deletes with
  `mutations_sync = 0`. Every statement that drops or empties one of the
  rollup's tables sets `max_table_size_to_drop = 0`: ClickHouse refuses to drop
  or empty a MergeTree table past that size, 50 GB unless the server sets it,
  and a rollup's table can pass it. A run lifts the limit because it drops or
  empties only the rollup's own tables, a rebuild's copy and the table it
  swapped out, and the table a build starts over, and so do the down steps of
  migrations 018, 019, 021 and 022, which drop the rollups. A profile with no
  limit on the setting, ClickHouse's default, sees no change.

  A profile can limit each of these settings: fix it (`readonly`), set a `min`
  or a `max`, or refuse values (`disallowed`). Before it changes anything, a
  run reads each limit from `system.settings` and refuses a profile that
  refuses a value the run sends, naming every such value, the setting and the
  limit, and how to allow the value for the run's user: for the memory cap and
  the spill, the `--max-memory-usage` that meets the limits on both, or that
  none does. An
  overflow mode compares by its name, as ClickHouse compares it, and the rest
  as numbers. ClickHouse checks no limit on a value that is the setting's
  own, so a profile that already sets a setting to the value a run sends takes
  the run whatever its limits, as a mode at `throw`, the default, does under a
  `max` of `break`. A build checks no limit on `mutations_sync`, which only a
  rebuild sends. Migration 022's build refuses the same way, before it changes
  anything, and its down step and 019's read the limits on
  `max_table_size_to_drop` alone and refuse the same way, before they drop
  anything. The down steps of 018 and 021 are SQL, which reads no limit: under a
  profile that refuses the setting, each fails at its first table's drop, after
  its views went.

  A caller's deadline reaches no statement: a run hides it from clickhouse-go,
  which would send it on as `max_execution_time`, and stops at it all the same.
  Only the months' INSERTs carry `max_execution_time`, from their own deadline.

## 4. Size

Each 30-minute bucket holds, per project, kind and bot state, one event row plus
one row per distinct property name that had a numeric value in that bucket. A
property's values don't add rows: an id stored as text, such as `"98765"`, makes
its property one more row per bucket whatever the id.

The worst case is property names that embed ids, such as `price_98765`, where
rows grow with the distinct names. Even then:

- the table never holds more rows than the events and the numeric values in them
  that ingest accepted, so it can't outgrow what it was sent;
- a tile still reads only its own property's rows and the event rows, so other
  properties, however many, don't slow it.

So there is no guard. A cap per event would drop properties silently and make
their tiles wrong. A cap per bucket can't be enforced in a view, which sees one
insert block at a time. If property counts ever need a bound, ingest is the place
for it.

Measured on ClickHouse 26.5 with a synthetic project: 5 million events over 8
days in 5 kinds, each kind from 5% to 39% of the events. An event has 7 to 13
custom properties, about nine on average. Two or three of them are numeric
(durations in milliseconds, ids and small counters); the rest are text.

| | Raw `events` | Rollup |
|---|---|---|
| Storage | 452 MiB | 6,750 rows, 41 KiB |
| Rows a tile reads over 8 days | 5,000,000 | 6,750 |
| Bytes a tile reads | 116 to 118 MiB | 119 to 172 KiB |
| Peak memory of a tile's query | 170 to 173 MiB | under 1 MiB |
| Median time of a tile's query | 275 to 377 ms | 6 to 10 ms |

The tiles were SUM by day, AVG by day and top K by kind, and each answer was
identical on both paths. The whole rollup is 6,750 rows, under one 8,192-row
granule, so each tile read all of it. That a tile skips other properties' rows
comes from the sort key (section 2), and shows only once a project's rows span
many granules.

Inserting the same 5 million events in 50 batches of 100,000:

| Per million events | Rows written | Written to disk | CPU-seconds |
|---|---|---|---|
| `events`, no view | 1,000,000 | 113 MiB | 3.9 |
| added by this rollup's view | 67,500 | 0.5 MiB | 1.0 |
| added by the 30-minute event rollup's view | 1,400,000 | 79 MiB | 8.7 |

Each batch spanned all 8 days, so the view wrote rows for every bucket each
time; a live batch covers minutes and writes far fewer. Rows and bytes don't
depend on load. Times and CPU are provisional: the runner is shared, and other
processes used about 2 of its 16 cores on average through both runs. Within each
run, a table's five rounds were within 14% of each other, and the two runs'
totals within 3%.

So the view adds about a quarter to a bare insert's CPU, and about an eighth of
what the event rollup's view already adds. With that view running, an insert
costs about 8% more, which meets the insert-path anti-goal. Events with more
numeric properties than the two or three here give the view more rows to group.

## 5. Query side

**Routing.** A request reads the numeric rollup when all of these hold:

- the server found the table's view built at start, with
  `PUG_ROLLUP_30M_ENABLED` on (section 6);
- it is trends, segmentation, or top K with the `DIMENSION_EVENT_KIND` dimension;
- its metric is SUM, AVG, MIN or MAX of a property with no `$`: every event's
  aggregation for trends, the request's aggregation for segmentation (with the
  first event's property, as on raw), the metric for top K;
- `excludeCookielessForAgg` is false for that metric;
- it has no filter groups, no event filters and no breakdown, and a top K scope
  names at most a kind;
- trends name each kind once: raw gives each event its own point in each
  bucket, under its kind's one series, and the zero fill
  (`fillMultiEventTrendZeros`) gives a bucket with no events one per kind;
- for trends and segmentation, the event rollup's window and zone checks pass
  (`rollup30mWindowServes`: hour or coarser, a whole bucket in the window, the
  zone's offsets on the grid); for top K, the window holds a whole bucket.

Trends and segmentation try the event rollup first, whose routing is
unchanged, and then this table; top K tries this table first. The two take
disjoint metrics, SUM, AVG, MIN and MAX here and TOTAL, UNIQUE_USERS and
PER_USER_AVG there, so the order decides no route. A request that neither
table can serve reads raw events.

**Reads.** Every read takes the rows with `property IN ('$__events__', p)`,
grouped the way raw groups (`bucketExpr` buckets for trends, kinds for top K),
and computes:

| Metric | Value |
|---|---|
| SUM | `sumIf(value_sum, property = p)` |
| AVG | `if(sumIf(cnt, property = p) = 0, 0, sumIf(value_sum, property = p) / sumIf(cnt, property = p))` |
| MIN | `ifNull(minIfOrNull(value_min, property = p), 0)` |
| MAX | `ifNull(maxIfOrNull(value_max, property = p), 0)` |

These equal raw's `ifNull(sum(...), 0)`, `ifNull(avg(...), 0)`, `ifNull(min(...),
0)` and `ifNull(max(...), 0)` over the same events. Top K keeps
`topKMetricParts`' rank and merge expressions and changes only the partials:
`sum_num`, `cnt_num`, `min_num` and `max_num` become `sumIf(value_sum, property
= p)`, `sumIf(cnt, property = p)`, `minIfOrNull(value_min, property = p)` and
`maxIfOrNull(value_max, property = p)`, the reads above without their `ifNull`.
A kind with no value then has NULL `min_num` and `max_num`, which the `$others`
merge skips, as on raw.

Multi-event trends read one branch per event, each with its own property, as the
event rollup's builder does, and `fillMultiEventTrendZeros` fills the cells one
kind lacks.

**Window edges.** `splitRollup30m` cuts the window, as for the event rollup. A
partial bucket at either end is read from `events` and unioned with the table's
rows. The edge read produces the two rows a query needs, the event row and the
property's, from the view's expressions. ClickHouse 26.5's analyzer loses an
ARRAY JOIN's columns when a query tests them with IN over a CTE (see
`rollup30m.DimColumns`), so the edge read builds both rows without ARRAY JOIN.
`normalizeInclusiveEnd` runs only with the 30-minute event rollup on
(`rollupChoice.queryWindow`), as before this rollup: an end it moved to midnight
would let the daily table serve a count over a closed UTC preset, which reads raw
events with the setting off. With the event rollup's MV unbuilt, this rollup
reads a closed preset's last partial bucket from `events`, as at any end off the
grid.

**Duplicates.** The events worker leaves out events already stored
([`ingestion.md`](ingestion.md#events-worker-events-already-stored)), so a
re-sent event's value reaches this table once. A copy that still gets in, above
all a redelivered message's, adds its value here once more, as it counts once
more in both event rollups, while raw `events` drops it when parts merge. So a
rollup-served SUM adds such a value once per copy, and AVG moves toward it, up
or down. Neither error is bounded by the rate of copies: with 99 events of 0 and
one of 100, one copy of the 100 takes AVG from 1 to about 1.98. MIN and MAX
can't change. A test pins it, as `rollup_duplicate_overcount_documented` pins
the event rollup's.

**Rounding.** The rollup adds values within each bucket, then adds the buckets;
raw adds them in scan order. For fractional values the two can differ in the last
bits: 20,000 random values over 89 buckets differed by 2e-16 relative. Integer
values add exactly either way only while every partial sum stays below 2^53 in
magnitude. A sum of nanosecond durations passes that after about 104 days of
total duration; a sum of millisecond durations would need about 285,000 years.

## 6. Switch, startup and rebuilds

**Switch.** No new setting. The table serves when `PUG_ROLLUP_30M_ENABLED` is on
and the server found its view built at start, checked by `RollupBuilt` as the
event rollup's is, by its view's final name. With the setting
on and the view missing, the server warns and serves these tiles from raw until a
restart after a build. A rebuild of this table never turns the setting off, so
count tiles never change routing because of it.

**Rebuilds swap a copy in.** A rebuild builds a second table beside the live one
and swaps the two, so servers keep reading a complete table under the same name
throughout. With `<t>` the table:

1. Take the table's lock (section 3), and refuse while another run holds it.
   Refuse unless the database's engine is Atomic (`system.databases`): an
   Ordinary one can't run `EXCHANGE TABLES`, and a Replicated one runs it on
   every replica, while the copy's rows are on the one that backfilled it.
   Refuse while `<t>_mv` is missing: a first build or a `--truncate` rebuild is
   unfinished, and its migration or `--truncate` starts it over. Refuse unless
   the user holds
   `ALTER VIEW MODIFY QUERY` on `<t>_mv` (`CHECK GRANT`, which needs no grant of
   its own), which step 5 needs after the whole backfill. Refuse when the disk
   holding `<t>` has less free space than twice `<t>`'s size on disk
   (`system.disks`, `system.parts`): the copy takes about as much, and its
   merges need room on top. These refusals name `--truncate` as the way left; the grant's names the
   grant too.
   Refuse when `<t>`'s columns differ from the code's (section 2), compared by
   name and type in any order. A change of columns is a migration's job: it
   alters `<t>` to the code's columns, then swaps. An added column is an
   `ADD COLUMN`, a dropped one a `DROP COLUMN`, and a retype a `MODIFY COLUMN`
   on the live rollup, a mutation that rewrites the whole table.
   Refuse while a mutation on `<t>` is failing (`system.mutations`,
   `latest_fail_reason`), which step 6 would wait on after the whole backfill.
   The refusal names the mutation and the `KILL MUTATION` that drops it.
2. Drop what an earlier rebuild left: `<t>_next_mv`, then `<t>_next`.
3. Create `<t>_next` as `<t>` (`CREATE TABLE <t>_next AS <t>`), which copies
   its columns, the code's since step 1, and its engine, ORDER BY and
   PARTITION BY, and its view `<t>_next_mv TO <t>_next` with a cutover on
   `insert_time`, as section 3's build does.
4. Wait until ClickHouse's clock is 2 minutes past the cutover, then read
   `<t>`'s floors, each project's lowest bucket (F0), and backfill `<t>_next`
   from the events stamped before the cutover, a UTC month at a time. The
   backfill reads `events` with the deletes still running on them applied
   (`apply_mutations_on_fly = 1`), so a row that purge, retention or erasure
   queued a delete of never reaches the copy. It leaves the query condition
   cache alone (`use_query_condition_cache = 0`): a read that applies deletes on
   the fly fills it with granules it read as empty, which would hide their rows
   from a later read of the same condition until the deletes finish.
5. `ALTER TABLE <t>_mv MODIFY QUERY` with the code's SELECT, so the live view
   writes what the copy was built with. Its cutover can be the copy's or none,
   since every insert from then on is stamped past it. When the query is
   unchanged, this changes nothing.
6. Floor the copy. Wait until `<t>` has no unfinished mutation, at most 10
   minutes, stopping at once at one that fails; read its floors again (F1); and
   delete from `<t>_next` what purge and retention deleted from `<t>` since F0
   and `events` no longer holds (section 7, "During a rebuild"). Then wait for
   those deletes, at most 10 minutes too, so readers of the copy never see their
   rows.
7. `EXCHANGE TABLES <t> AND <t>_next`. Readers now see the copy, and `<t>_mv`
   writes into it.
8. Catch up. Drop `<t>_next_mv`, which now writes into the old table. Wait for
   the old table's mutations, at most 10 minutes: a delete queued on `<t>`
   before the swap went with the old table. Read its floors (F2), and delete
   from `<t>` what was deleted from the old table since F1, as step 6 does,
   without waiting for it: on the live table, it is purge's and retention's to
   see from then on.
9. Drop `<t>_next`, the old table, without `SYNC`: `DROP TABLE ... SYNC` waits
   for every read of the table to finish.

It rests on how ClickHouse binds a view to its target, the same on every build
tested (26.3.77.6, 26.5.1.882 and 26.8.65.19):

- **By name.** A view writes into whichever table holds its target's name, and
  its metadata stores the name, so a restart at any step changes nothing. After
  step 7, `<t>_mv` writes into the copy and `<t>_next_mv` into the old table.
  Exchanging the two views' names instead would leave each writing where it did,
  so the procedure never renames a view.
- **A missing target breaks every insert.** While any view's target is missing,
  every insert into `events` fails with `UNKNOWN_TABLE`. Async inserts queued
  without waiting are lost when their flush fails. So step 8 drops the view
  before step 9 drops its table, and no step leaves a view without its target.
- **An insert already running keeps its tables.** It writes through the views
  and tables it started with: an insert running across step 7 reaches the copy
  once, through `<t>_next_mv`. Async inserts queued across the swap are written
  by the views that hold the names when they flush, also once. An insert, or a
  flush, that starts while step 7 runs can resolve one view's target before the
  exchange and the other's after it (section 7, "During a rebuild").
- **A read already running keeps the old table** and finishes on it.
- **A delete queued before the swap stays with the old table**, since a mutation
  follows the data, not the name (section 7), which is why step 8 waits on the
  old table. So does `SYSTEM STOP MERGES`, which ClickHouse keeps per table.

On each of those builds, five rebuilds in a row under steady sync and async
inserts, changing the view's query each time, failed no insert. The table matched
its source exactly, batch for batch, and every row had been written by the last
query.

On 26.5 and 26.8.65.19, a rebuild whose code adds a column failed no insert,
with `<t>` altered first or not, and its table matched its source, the new column
included. Without the alteration, the live view's query had a column its target
lacked from step 5 to step 7, and the view left that column out; with it, the old
query lacked a column its target had until step 5. Step 1 refuses the unaltered
case anyway: a retype wasn't tested, and one rule for every change of columns is
simpler to hold.

**Stopping partway.** A stop is the command killed, its connection lost, or a
statement failing. A run that stops once step 3 has begun drops `<t>_next_mv`,
then `<t>_next`, on its way out, before it drops its lock: the view would
otherwise write every insert into `events` a second time until a rerun, into
the copy or, after step 7, into the old table. It drops only while the lock
still names it, since a run that lost the lock may hold another run's copy, and
it checks the lock and drops on one connection of the pool: the run's own
may have broken, and a restart of ClickHouse between the check and the drops,
which empties the lock for another run to take, breaks that connection too,
where the pool would send a drop again on the next. Before step 7 the copy
drops with `SYNC`, freeing its room for a rerun's step 1; after it, the old
table drops without, since reads may still hold it. A run that lost its lock,
or whose drops fail, logs the drops to run once no run is going. A rerun never
resumes a copy, so it never has to tell a finished copy from a half-built one:
step 2 drops what such a run, or one killed outright, left, the view first, and
the rerun starts over. A view's target name never changes, so that is right
after a stop at any step:

| Stopped | Readers see | The rerun's step 2 drops |
|---|---|---|
| before step 5 took effect | the live table, untouched | the copy, finished or not, and its view |
| after step 5, before step 7 | the live table, which the live view writes with the code's query from step 5 | the finished copy and its view |
| after step 7 | the finished copy | the old table, and its view if step 8 hadn't dropped it |

After a stop between steps 5 and 7, the live table holds the old query's rows and
the code's side by side until the rerun's swap lands, which matters only when the
query changed. A run killed after step 7 leaves the old table and its view
taking writes beside the live one until a rerun drops them; the rerun then
builds once more, for nothing only if step 8 had finished.

A run that stops once its copy is the live table returns `ErrSwapped` and logs
the stop as an error. Unless step 8 finished, the rows purge and retention
deleted from the old table after step 6 read its floors stay in the live one
until a rerun swaps in a copy without them, or their next pass deletes them
again, which retention's does only for an org whose retention length hasn't
grown (section 7). A run whose exchange fails reads `<t>`'s UUID, which an
exchange carries with the rows, to tell whether the swap ran, whatever the
error: a lost reply says nothing, and ClickHouse can answer with an exception
once the rename committed, from the catalog work after it. One that can't read
the UUID logs that the answer is unknown. MODIFY QUERY runs before EXCHANGE so
that the step likeliest to fail, on its new grant, fails before readers see any
change. A stopped run drops its lock on the way out, so the rerun can take it,
unless ClickHouse stays out of its reach for the 30 seconds its release tries; a
restart of ClickHouse leaves the lock empty, for the rerun to take over. So only
a run killed outright, or one cut off from a ClickHouse that kept running,
leaves a lock that refuses the rerun (sections 3 and 9).

A rerun that step 1 refuses never gets to step 2, so a copy that a run killed
outright left stays, and its view keeps writing every insert into `events` into
it. Step 1's room check counts that copy's bytes as freed, so a disk short even
with them refuses the rerun this way. Once no run is going, drop them by hand,
`DROP VIEW IF EXISTS <t>_next_mv`, then `DROP TABLE IF EXISTS <t>_next
SETTINGS max_table_size_to_drop = 0`, or rebuild with `--truncate`, which drops
them first.

The first build's marker is unchanged: section 3's build renames its view last,
and a swap never renames `<t>_mv`, so the startup check's answer holds
throughout.

**Grants.** On 26.5 and 26.8.65.19 alike, `EXCHANGE TABLES` needs what the
build's rename of its view already needs: SELECT and DROP TABLE on one name,
CREATE TABLE and INSERT on the other. `MODIFY QUERY` needs `ALTER VIEW MODIFY
QUERY`, which no build needed before. Step 1 checks it with `CHECK GRANT`, on
26.3 and 26.8 alike, so a rebuild without it refuses before it backfills.

**Cost.** Both views write on every insert while a rebuild runs, and the copy
takes as much disk as the table. For this table both are small next to `events`
(section 4); for the event rollup, see below.

**The event rollup** moves to the same swap in the second pull request
(section 9): the same code and the same checks, and no server turns
`PUG_ROLLUP_30M_ENABLED` off. Until then its rebuild needs that, with
`--truncate`, which stays as the fallback. Three things differ in size, not in
kind:

- Its table can approach `events` in size when buckets hold many dimension
  combinations. Step 1 measures the stored table rather than assuming a size,
  and stops a copy that wouldn't fit; such a database rebuilds with
  `--truncate`, setting off, as before.
- Both of its views run on every insert for the whole rebuild, and its backfill
  covers every month of history. In section 4's bench, inserts cost about 70%
  more CPU meanwhile.
- Its `uniq_state` columns are sketches, so its tests compare finalized values
  per key (`uniqMerge(uniq_state)`, `sum(cnt)`), not stored bytes.

Erasure doesn't touch it, since it has no per-person key ([`erasure.md`](erasure.md)),
and its rebuild applies purge's and retention's deletes as this table's does
(section 7). Migration 019 is unchanged: it builds only a rollup with no
finished view.

A rebuilt table is backfilled from `events` as they are now: merges have dropped
redelivered copies, and completed erasures have removed people. So after a
rebuild, past TOTAL and PER_USER_AVG tiles can drop slightly toward raw, and
erased people leave `uniq_state`. That is within the duplicate caveat, and
expected when comparing a tile before and after a rebuild. A rebuild of this
table moves past tiles toward raw the same way: SUM and AVG lose redelivered
copies, and all four metrics lose the values of people whose erasure completed
before it started, which the table keeps until then. A bucket whose only value
was an erased person's reads that value as its MIN and MAX, where raw reads 0.

## 7. Deletion

- **Purge.** `purge.tables` (`internal/core/purge/stage.go`) names the table.
- **Retention.** `{name: "dashboard_numeric_rollup_30m", before: "bucket <
  toDateTime(?, 'UTC')"}`, as for the event rollup: the cut is the first of a UTC
  month, a bucket boundary.
  A pass that skips the table while a delete on it is unfinished still cuts
  `events`, so if the org's length grows before a later pass cuts the table,
  that pass cuts below the rows, and tiles read the exact values of events
  `events` no longer holds until a rebuild drops them or a later cut reaches
  them ([`data-retention.md`](data-retention.md)).
- **Erasure.** Nothing. The key holds no person and, unlike the event rollup's
  `uniq_state`, no per-person token: a row is the count, sum, minimum and maximum
  of one property's values over a kind's events in 30 minutes. The values are
  exact, though, and erasure leaves them: `value_min` and `value_max` keep the
  extremes an erased person's events set, and a bucket holding one event keeps
  that event's value as its sum, minimum and maximum, under the property's name.
  Tiles read them until a rebuild that starts after the erasure request
  completes (section 6). A rebuild that starts earlier can copy them from events
  the erasure has yet to delete, and keeps them until the next one.
  [`erasure.md`](erasure.md) names the table.
- `internal/lint`'s `tenantTables` names it, so every read must filter on
  `project_id`.
- **During a rebuild.** Purge and retention delete from the live table, not from
  the copy, and a delete reaches only the rows it finds when queued, so the
  rebuild applies theirs itself (section 6):
  - its backfill reads `events` with the deletes still running on them applied;
  - step 6 finds the projects whose floor, their lowest bucket, rose across the
    first of a UTC month since the backfill began, and the projects gone, and
    deletes from the copy each one's rows below the start of its new floor's
    month, or all of them, never past the cutover's bucket, where the rows of
    events inserted during the rebuild begin. It reads `events` first, with the
    deletes still running on it applied, from the start of the month of the
    project's lowest bucket in the copy, which holds every month the backfill
    copied: where `events` still holds a row of the project below where the
    delete would reach, it deletes only below the start of that row's month, and
    a project the copy holds no row of gets no delete;
  - step 8 does the same on the live table for what was deleted from the old one
    between step 6's read and the swap, reading `events` from the month of the
    project's lowest bucket in the live table.

  A floor that fell, as a late event lowers it, or rose within a month, deletes
  nothing, and the rebuild deletes no row that `events` holds: a cut or a purge
  deletes from `events` too, first unless another delete keeps it busy, so the
  read finds none of the rows it took, and the read starts at or below every row
  of the project in the table the rebuild deletes from, so each row it deletes
  is below the month of the first row the read finds, where `events` holds none
  of the project's. The read so finds what the live table lacked though `events`
  held it, as rows a delete that skipped a busy `events` left there, or an
  INSERT straddling the exchange wrote to the old table (below): the copy keeps
  every row `events` still holds, and retention's or purge's next pass deletes
  from both the ones it cuts or purges. This rests on purge and retention being
  the only deletes from the table, purge deleting every row of a project and
  retention every row below the first of a UTC month, and the table's engine
  dropping no row in a merge (AggregatingMergeTree with no TTL): a floor then
  rises only past a cut, and a project leaves only by purge. A new way of
  deleting from the table, or an engine or TTL that drops rows in a merge, needs
  `floor.go` revisited; both jobs' table lists say so.

  Purge and retention catch what a rebuild leaves on their next pass:
  - purge checks every finished project deletion for 30 days, and its next
    pass, 5 minutes away at most, reopens one whose rows came back
    (`ListOpenProjectDeletions`);
  - retention counts every table's rows before each org's cut on every daily
    pass, and deletes what it finds.

  That covers a rebuild stopped after the swap before step 8 finished, which
  leaves the rows deleted from the old table after step 6 read its floors; a
  project purged during a rebuild, whose rows at or past the cutover's bucket,
  of events dated past it or inserted during the rebuild, stay, since the cap
  keeps the rows of a project's new events from a delete that took it for gone;
  a cut or a purge during a rebuild that skipped a busy `events`, whose rows the
  rebuild keeps, since `events` still holds them; a retention pass that cut
  this table while it skipped a busy `events`, whose cut on a later pass came
  after the backfill read the month, so the copy holds what `events` still
  held, as the live table did; and a late event older than a cut, landing
  during a rebuild that overlaps it. One case goes the other way: a late event
  that reaches the table step 6 or step 8 deletes from after that step read
  `events`, older than its project's bound, goes with the rows below it, though
  `events` holds it: the read can't see it, and a delete reaches every row the
  table holds when it is queued. The two are milliseconds apart, and the next
  rebuild restores the event.

  Meanwhile a deleted project has no dashboards, so no tile reads its rows. A
  tile whose window starts before retention's cut does read the rows a rebuild
  left, until retention's next pass deletes them: up to a day in which tiles
  show history the org no longer keeps. That holds while the org's retention
  length doesn't grow: a longer length takes effect at the next pass, where a
  shorter one waits 30 days, and that pass then cuts below the rows a rebuild
  left whose events `events` no longer holds, which stay until a rebuild. A
  rerun of one that stopped after its swap clears them, since it builds its
  copy from `events`.

  An INSERT into `events` that runs while step 7's exchange does can write its
  numeric rows twice, or not at all. ClickHouse resolves each view's target by
  name while it builds the INSERT, one view after another, and the exchange
  waits for no INSERT: one that resolves the live view's target before the
  exchange and the copy's view's after writes both into one table. Measured on
  26.5 and 26.8 with seven views on one table, as `events` has during a
  rebuild, the window is 45 to 250 microseconds of each INSERT, or of each
  async insert's flush, so at one INSERT a second a rebuild meets it about once
  in 4,000 to 22,000 runs. The batch's rows then stay doubled or missing in
  their buckets until the next rebuild.

## 8. Tests

- **Values.** A parity case for each row of section 1's table, and for a key that
  is absent, through `ExecuteQuery` on both paths. Fixtures write each value with
  an explicit Variant type, as ingest does: a SQL `CAST` of text to the Variant
  infers a type (`cast_string_to_variant_use_inference`), so `"12.5"` would be
  stored as a Float64 and the String rows would go untested.
- **Parity, raw against rollup.** Through `ExecuteQuery` with the setting on, on
  the non-UTC test server, in utc-rollup.md's zones:
  - trends at hour, day, week and month, with SUM, AVG, MIN and MAX, for one
    event and for two;
  - segmentation;
  - top K by event kind, with and without a kind scope, with and without
    `$others`;
  - a bucket whose events lack the property (a 0 point on both paths), and a kind
    that lacks it (listed at 0 in top K);
  - bot events with `include_bots` both ways;
  - a live window, an inclusive end, and windows off the grid at either end.

  Integer fixtures compare exactly. Fractional fixtures compare with a relative
  tolerance of 1e-9, which the summation order needs; the event rollup's tests
  never did.
- **Routing.** The served cases, and each fallback: a `$` property, a filter, a
  breakdown, the user dimension, minute granularity, a request mixing metrics,
  Asia/Kathmandu trends, a window with no whole bucket, the setting off, and the
  view missing.
- **Build.** The shared build tests run for both tables.
- **Swap.** Through `rebuild-rollup`'s code, in a test database, for this
  rollup, and for the event rollup with the second pull request:
  - a rebuild whose code changes a column is refused until `<t>` has the code's
    columns; after an `ADD COLUMN` it fills the new column for every month;
  - what a view does when its query gains a column its target lacks, pinned so
    an upgrade that changes it is noticed;
  - after a rebuild the table equals a fresh build's, and the view's query is
    the code's, including after a query change;
  - inserts into `events` running before, during and after the swap, sync and
    async, all reach the table once;
  - a rebuild stopped after each step, or failing in its backfill, leaves no
    copy, view or lock, says from step 7 on that its copy is live
    (`ErrSwapped`), and run again leaves a correct table, and inserts into
    `events` succeed at every stop;
  - a cut or a purge of `events` and the live table during a rebuild, once the
    backfill read the rows or once the copy is floored, leaves the table equal
    to a fresh build, keeping a project new since; a cut still running on
    `events` never reaches the copy, and one still running on the live table,
    over a URL that applies deletes on the fly, is seen once it finishes;
  - the rebuild deletes no row `events` holds: a cut at November of a project
    whose November the live table had lost, a cut or a purge of the live table
    alone, and a cut of it alone at December of a project whose October it had
    lost before the rebuild, alone and beside the end of a purge that reached
    `events` first, whose project the copy lacks and gets no delete, during a
    rebuild, leave the table equal to a fresh build, on a server in Asia/Kolkata
    too, where the project's one November row is already December; a cut and a
    purge still running on `events` once the backfill read their rows leave none
    of them in the table; the read of `events` finds a row in a month's last
    millisecond and prunes the other months' parts, on both servers
    (`EXPLAIN indexes = 1`);
  - a mutation failing on the live table is refused at step 1, and one that
    starts failing after the backfill stops the rebuild at once at step 6; one
    held unfinished stops it at its bound, before the swap at step 6, or at
    step 8 with the copy live, logged as an error;
  - over a URL that caps GROUP BY and has a read past the cap return part of its
    answer, the floor read and a month's backfill throw;
  - under a caller's deadline only the months' INSERTs send
    `max_execution_time`, from their own; the INSERTs send on-the-fly deletes on
    and the condition cache off, the reads the run acts on send both off, and
    all of them send every overflow mode as `throw` (`system.query_log`); both
    drops of the copy lift the size limit, and every setting a statement sends
    beyond the connection's own is one whose limits the run reads from the
    profile; the caller's deadline still stops the run;
  - a month whose INSERT outlives the connection's read timeout runs once and
    finishes, and one past `--max-execution-time` fails, naming the month, the
    limit and the flag;
  - a month whose GROUP BY needs more than its memory cap spills to disk and
    finishes, on either rollup (`ExternalAggregationWritePart` in
    `system.query_log`);
  - `pug migrate` and `rebuild-rollup` finish over a URL whose
    `conn_max_lifetime` is shorter than their run;
  - an Ordinary database (`allow_deprecated_database_ordinary`) is refused, and
    so are a Replicated one, a first build still unfinished and a disk without
    room for a copy, each naming `--truncate`, which builds in the Ordinary one;
  - a build whose rename ran but whose reply was lost says that it may have
    finished, and one whose rename ClickHouse refused doesn't;
  - for the event rollup, with the second pull request, the swapped table's
    `uniqMerge(uniq_state)` and `sum(cnt)` per key equal a fresh build's;
  - `--truncate` still rebuilds either rollup in place;
  - a held lock refuses a rebuild, a build and the down migration's drop, with
    `create_if_not_exists` on too, and every stop releases it, a cancellation
    included;
  - a run takes its lock by renaming a table of its own into place, and one a
    killed run created and never renamed blocks no run;
  - an emptied lock is taken over, but one taken on another server is refused,
    and a build, a rebuild or the down migration's drop whose lock is taken
    stops before its next change, leaving the lock to the run that took it, and
    a rebuild its copy too, logging the drops to run;
  - a profile that caps `max_execution_time` under the time asked for, or so low
    no month has time, that sets a minimum over the time asked for or over what
    its cap allows, that doesn't let the user change it while a time is asked
    for, that refuses the value a month sends, or that fixes an overflow mode
    to another than `throw`,
    `apply_mutations_on_fly` either way, `use_query_condition_cache` or
    `optimize_on_insert` on, `max_table_size_to_drop` at a limit, or
    `max_bytes_before_external_group_by` to another than half the memory cap, is
    refused before anything changes, and one that fixes each to what the run
    sends is taken. So is one whose minimum, maximum, maximum under its minimum
    or refused values exclude a value a run sends, naming the setting, the limit
    and the value, and for the memory cap and the spill, the
    `--max-memory-usage` that meets the limits on both, or that none does; one
    whose limits each value meets is taken. A ClickHouse user whose profile sets
    such limits has a run refused naming each, but not a maximum the run's value
    is exempt from, since the profile already sets that value. A limit on
    `mutations_sync` refuses a rebuild and not a build, which sends none. Under
    a `max_execution_time` fixed at a whole number of seconds a month's INSERT
    sends that value and outlasts the URL's `read_timeout`, and one past its
    deadline fails, naming the profile; under one fixed at 0 a month past the
    URL's `read_timeout` fails, naming it;
  - the down migration's drop leaves no view, copy or lock behind;
  - over a connection that sets `max_table_size_to_drop` to 1, a rebuild drops
    the old table, an earlier rebuild's copy and the copy of a rebuild stopped
    part way, a build in place and the down migration's drop empty the table,
    and both down migrations clear a rollup that holds rows; the down
    migration's drop refuses a profile that fixes the setting or sets a minimum
    over 0 on it, and leaves the rollup built;
  - a run whose connection breaks, at its lock, a month, the exchange or a read
    of the clock, sends nothing more but the drops of a rebuild's copy and the
    lock's release, and a rerun builds what a fresh build would; one whose
    reply to the exchange was lost first reads which table is live, and says
    its copy is (`ErrSwapped`), even where the drop of its copy then fails;
  - a rebuild whose exchange answers with a server's exception reads which
    table is live: once the exchange ran, it says its copy is (`ErrSwapped`),
    and where it didn't, that the old table still is;
  - a release whose drop ran but whose reply was lost leaves the lock another
    run took since;
  - a run whose connection breaks, and whose next one reaches another server,
    drops its lock, and a rebuild its copy, once one reaches its own again, and
    names the lock left when none does;
  - a build, a rebuild and a drop over HTTP refuse before they take the lock,
    leaving the rollup's view the one they found, where the URL names a session,
    where the user may not read `system.processes`, and where both hold; so do
    those that can't tell their protocol, over the native one too, naming the
    grant and the setting that would let them.
- **Pins.**
  - The view's per-value expression is the aggregations': a test compares the
    rendered SQL.
  - The edge reads produce the view's rows for their property.
  - The table's column list follows the view's order.
  - The purge, retention and lint lists name the table.
  - The duplicate over-count.

## 9. Rollout

| Step | Change | Effect |
|---|---|---|
| 1 | Deploy. The new migrations create and build the table. Servers that start after the build, with `PUG_ROLLUP_30M_ENABLED` on, read it. | Read load while the backfill runs; `pug migrate` lasts as long as the build. Numeric tiles read the rollup. |
| 2 | For a busy project, compare per UTC day the count and SUM of one property, rollup against raw. | Nothing. |

If step 2 finds a difference, a wrong table is rebuilt with the swap, with no
change for readers until it lands. A wrong read is rolled back with the release:
the release before doesn't read the table, and its inserts feed the view like
any others.

Purge and retention name the table from this release on, and the release before
doesn't. While that release runs them, during the deploy or after a rollback,
purge can finish a project deletion with the project's rows still in this table,
and retention leaves the rows here that it deletes from `events`. This
release's jobs catch both on their first pass: purge counts this table too for
every deletion done in the last 30 days, and reopens one whose rows remain, and
retention counts every table on every pass, though below each org's cut at that
pass, so the rows of an org whose retention length grew meanwhile stay until a
rebuild (section 7). After a rollback longer than 30 days, once this release is
back, run `pug projects delete <project-id> --actor <who>` for each
`project_deletions` row whose `done_at` falls between the rollback and the
return, which reopens it.

Before a rebuild on a ClickHouse user with fewer than all grants on the
database, grant it `ALTER VIEW MODIFY QUERY` (section 6).

Before the down step of migration 022, or of 019 for the 30-minute event
rollup, turn `PUG_ROLLUP_30M_ENABLED` off on every server, or restart every
server once it ran: a server keeps the routing it chose at start, and would go
on reading a rollup the down step emptied. The down steps of 022 and 019 also
refuse, before they change anything, a ClickHouse user whose profile doesn't
allow `max_table_size_to_drop` at 0, however small the table, and those of 021
and 018 fail at their first table's drop (section 3): check the user the
migrations run as beforehand, or run them as one whose profile allows 0.

As for migration 019: where `pug migrate` runs under a deadline, such as a
deploy's pre-sync job, run `pug clickhouse migrate` from the new release once
beforehand, with no deadline.

A migrate or rebuild that fails naming `<t>_build_lock` found a lock a build
died holding, most likely through the loss of its node, or left when it
couldn't reach ClickHouse for the 30 seconds its release tries, as its own
error said: a stop by signal drops it, and a restart of ClickHouse leaves it
empty, which the next run takes over. The refusal says when that build
started, or, for a lock taken on another server of a service of several, names
that server. Once no build is running, drop the lock and run it again. A rebuild
killed outright also leaves its copy, `<t>_next`, and the copy's view writing
every insert into it. A rerun drops them at its step 2, but one that step 1
refuses doesn't get that far: drop them by hand, view first, once no build is
running (section 6). Until then, a project deletion whose rows the copy holds
waits on it, and the purge job's alarm names the copy a day on
([project-deletion.md](project-deletion.md)). Retention deletes from the live
table alone, so the copy also keeps rows past retention until it is dropped. A
table named `<t>_build_lock_<id>` is one a run created to rename into the lock
and never did, killed in between: it blocks nothing, and can be dropped.

A month that fails naming `read_timeout` ran on a ClickHouse user whose profile
fixes `max_execution_time` at 0, no limit, or at a fraction of a second, which
no deadline clickhouse-go sends can match, so nothing but the connection's read
timeout bounds it. Raise it in `CLICKHOUSE_URL`, as `?read_timeout=2h`, and run
again. One that fails naming the profile ran under a `max_execution_time` the
profile fixes at a whole number of seconds, less about 4: raise it in the
profile.

A build that fails on the rename to `<t>_mv`, saying that it may have finished,
lost its connection there. If `<t>_mv` exists, it did finish. Run a
`pug migrate` that failed so again, since it keeps a finished build, but not a
rebuild with `--truncate`, which would empty the rollup and start over.

If bucketed Map storage has landed by then, the backfill reads whole maps from
bucketed parts, which costs more than reading plain ones, so the build takes
longer. The view itself reads each insert's block in memory, so the storage
format doesn't change its cost.

The view runs on every install, setting on or off, so each insert into `events`
also writes this table (section 4).

The second pull request's swap of the event rollup changes only
`rebuild-rollup`: no deploy runs it, and nothing about the event rollup changes
until an operator does.

**Delivery.** Two stacked pull requests. The first, against main, holds the
shared swap code and everything in this document about the numeric rollup:
the table, its build and rebuild, its deletion, the tile reads and their tests.
The second, on the first's branch, moves the event rollup's rebuild to the swap,
with its tests and utc-rollup.md's rebuild text.

Docs to update with the code: [insights.md](insights.md),
[clickhouse.md](clickhouse.md), [data-retention.md](data-retention.md),
[project-deletion.md](project-deletion.md), and in [utc-rollup.md](utc-rollup.md)
a pointer here and its rebuild text, which no longer turns the setting off.

## Later

- **Top K by user.** Bucketed Map storage speeds up its scan. Beyond that, a
  small table of each person's daily sums would serve it, and erasure would have
  to delete from it.
- **Numeric breakdowns.** A variant keyed by the materialized dimensions, if a
  tile needs one.
- **`$` properties,** if a numeric auto property earns a tile.

## Decisions

1. A separate table (Approaches, 1).
2. Every custom property with a numeric value is rolled up, with no list to keep.
3. A value is read the way the aggregations read it, through the same functions,
   not the way filters read it.
4. Event rows, so that buckets and kinds without the property match raw.
5. No new setting: the table rides `PUG_ROLLUP_30M_ENABLED`, with its own startup
   check. A rebuild swaps a copy in and never turns the setting off (section 6).
6. The event rollup's rebuild moves to the same swap, in the second pull
   request; `--truncate` stays as the in-place fallback for both rollups
   (section 6).
7. No cap on property names (section 4).
8. No `cookieless` key; routing checks the rule instead.

## As built

What this document left to the builder:

- `rollup30m.Rollup` holds each table, `rollup30m.Events` and
  `rollup30m.Numeric`, with the build in `rollup30m.go` and the swap in
  `swap.go`. The reads are in `internal/core/insights/numeric_rollup.go`.
- Migration 021 creates the table in SQL, and 022, in Go, builds it.
- The edge reads take the view's expressions from
  `rollup30m.NumericEdgeColumns`: one select of events gives the event rows, and
  a second the property's.
- The executor takes the table as its own option, `WithNumericRollup30m`, a
  second bit of `rollupChoice` beside the event rollup's, and the server checks
  each view at start (`rollupUsable`).
- The copy is `<t>_next`, and its view `<t>_next_mv`.
- Step 1 compares twice the bytes on disk of `<t>`'s active parts with the free
  space summed over every disk of its storage policy.
