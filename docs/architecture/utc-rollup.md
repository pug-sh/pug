# A 30-minute UTC rollup for every reporting timezone

## Why

The Overview's trends and segmentation tiles use the daily rollup
(`dashboard_event_rollup_daily`) only for a project whose reporting timezone is
`""` or `"UTC"` (`utcBucketing`). Every other project scans raw `events` for
every tile, so a busy project's Overview slows down as its data grows. Top K
uses the daily rollup for any project, but only when `from` is at UTC midnight.

The daily rollup also reads wrong at the day edges on a ClickHouse server whose
timezone isn't UTC: the rollup's `day` is a date in the server's zone, and the
query side reads it as a UTC date (section 1).

The aim:
- one rollup that serves every timezone with a whole-hour or half-hour offset;
- buckets that are UTC instants by construction, whatever the server's zone;
- the raw path kept as the exact fallback.

A project stored as UTC holds `Etc/UTC` (`tzx.StoredUTC`), which `utcBucketing`
refuses, so today the trends and segmentation rollup serves only projects with a
legacy `""` timezone.

## Goals

- Trends, segmentation and top K tiles with no filters and at most one
  materialized breakdown read a rollup in every zone whose offset is a multiple
  of 30 minutes. This covers day, week and month granularity, and hour too.
- Rollup buckets are UTC instants. No rollup expression depends on the
  ClickHouse server's zone.
- A rollup-served tile returns what the raw path returns, apart from the
  documented duplicate over-count.

## Non-goals

- Filtered tiles, funnels, retention, user flow, and breakdowns on
  non-materialized properties. They stay on raw `events`, and they keep slowing
  as a busy project grows. That is follow-up work.
- Exact parity under duplicate delivery. The over-count caveat of migration 006
  carries over unchanged.
- No proto change. No field or RPC is added or renamed.

## 1. The server-zone bug in the daily rollup

`events.occur_time` is `DateTime64(3)` with no zone, so every zone-less date
expression over it runs in the server's zone:

- The daily MV (migrations 006, 009, 011 and 012) computes
  `toDate(occur_time) AS day`, a date in the server's zone.
- `events` partitions by `toYYYYMM(occur_time)`, months in the server's zone.
- The query side reads `day` as a UTC date:
  - `rollupWindowAligned` requires `from` at UTC midnight;
  - `rollupDayBounds` formats `from` and `to - 1ns` as UTC dates.
  - So on a server at UTC+5:30, a window `[D 00:00Z, E 00:00Z)` reads local
    days D to E-1, which is `[D-1 18:30Z, E-1 18:30Z)`. It adds 5h30 of events
    before `from` and drops the last 5h30 before `to`.
  - This hits top K for any project whose window starts at UTC midnight, and
    trends and segmentation for `""` projects.
  - The test ClickHouse runs in UTC, where the two dates coincide, so no test
    could see it.

What is not affected:
- Raw builders for a named zone. `bucketExpr` wraps the column in
  `toTimeZone(column, tz)`, so an `Etc/UTC` project's charts are UTC and a
  Helsinki project's are Helsinki.
- Only a `""` project's raw charts bucket in the server's zone. Go already
  disagrees with that: `tzx.Load("")` returns `time.UTC`, so a `""` project's
  preset windows start at UTC midnight while its SQL buckets at the server's
  midnight. Decision 1 (below) ends the split.
- Retention already knows: it cuts the daily table with `day < toDate(?,
  timezone())`.

### Fix: name 'UTC' in every expression, leave the column alone

Two options:

- **(a) Name `'UTC'` explicitly** in every bucketing expression the new rollup
  uses: `toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC')`, cast to
  `DateTime('UTC')`. Its partition key is then a UTC month by construction.
  **Chosen.**
- **(b) `ALTER TABLE events MODIFY COLUMN occur_time DateTime64(3, 'UTC')`.**
  Not chosen:
  - `occur_time` is in the partition key (`toYYYYMM(occur_time)`) and the
    sorting key (`toStartOfMinute(occur_time)`). ClickHouse refuses to ALTER a
    key column unless the conversion is metadata-only. Even if it took this one
    without rewriting data, existing parts were partitioned by server-zone month
    while the expression would now mean UTC month. That leaves parts whose
    partition id no longer matches their rows, and pruning that is wrong at
    month edges.
  - It also changes the output of every zone-less query: a `""` project's charts
    and any time the server formats.

With (a), the daily table is retired rather than repaired (section 8).

## 2. Grain

The grain decides which zones' local midnights, and which hour boundaries, fall
on bucket boundaries.

Measured on a busy project's two days of data, with the MV's 21 dimensions and
the key (project, bucket, kind, dim_name, dim_value, cookieless, bot):
- a 30-minute rollup holds about 7.5x to 9x the rows of a daily one, and an
  hourly one about 5x;
- the raw source, array-joined, is about 100x the 30-minute rollup;
- a query reads one `dim_name`'s slice, since `dim_name` leads the sorting key
  after kind. `$__total__` holds one row per bucket per kind, so a 30-day trend
  with no breakdown reads a few thousand rows. The densest dimensions (`$device`,
  `$city`) hold tens of thousands of rows a day and remain far smaller than raw.

Which zones each grain serves:

| Grain | Serves | Misses |
|---|---|---|
| 1 hour | whole-hour offsets | half-hour zones such as Asia/Kolkata and Asia/Yangon |
| 30 min | whole-hour and half-hour offsets, including Lord Howe's 30-minute DST | 45-minute zones |
| 15 min | everything, including 45-minute offsets (Asia/Kathmandu, Pacific/Chatham) | none |

**Decision: 30 minutes.** 15 minutes would be close to 2x the rows for the dense
dimensions, for the few 45-minute zones. A 45-minute zone falls back to raw:
correct, just slower.

## 3. Schema

Migration 018 creates the table:

```sql
CREATE TABLE IF NOT EXISTS dashboard_event_rollup_30m (
    project_id  String,
    bucket      DateTime('UTC'),
    kind        LowCardinality(String),
    dim_name    LowCardinality(String),
    dim_value   String,
    cookieless  UInt8,
    bot         UInt8,
    cnt         SimpleAggregateFunction(sum, UInt64),
    uniq_state  AggregateFunction(uniq, String)
) ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(bucket)
ORDER BY (project_id, kind, dim_name, bucket, dim_value, cookieless, bot);
```

- `bucket` carries its zone, so `toYYYYMM(bucket)` is a UTC month and any
  zone-less read of it still means UTC.
- The sorting key is the daily table's with `bucket` for `day`. A query reads
  one project, kind and dim_name, over a bucket range.
- Monthly UTC partitions match retention's cut, the first of a UTC month
  (`retention.cut`). They also let a backfill or a repair replace one month at a
  time.

The MV mirrors the live daily MV, which is migration 012's final query with the
21 dimensions of 009 and the `cookieless` and `bot` keys of 011 and 012:

```sql
CREATE MATERIALIZED VIEW IF NOT EXISTS dashboard_event_rollup_30m_mv
TO dashboard_event_rollup_30m AS
SELECT
    project_id,
    toDateTime(toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC'), 'UTC') AS bucket,
    kind,
    dim.1 AS dim_name,
    dim.2 AS dim_value,
    toUInt8(startsWith(distinct_id, 'cookieless-')) AS cookieless,
    toUInt8(bot) AS bot,
    count() AS cnt,
    uniqState(distinct_id) AS uniq_state
FROM events
ARRAY JOIN [ /* the 21 (name, value) pairs of migration 012, verbatim */ ] AS dim
WHERE insert_time >= toDateTime64('<cutover>', 3, 'UTC')
GROUP BY project_id, bucket, kind, dim_name, dim_value, cookieless, bot;
```

- `TestRollup30mDimsMatchDailyMV` pins the MV's dimension list to the daily MV's.
  A dimension then can't be added to one rollup and not the other while both
  exist.
- The `WHERE insert_time >= <cutover>` is how the backfill avoids both a gap
  and a double count (section 4). Leaving it in afterwards costs nothing. A
  later `MODIFY QUERY` can drop it once the daily table is gone. A build over
  an empty `events` table with no insert running, as on a new install, has
  nothing to backfill and creates the MV without it.
- `lint/clickhouse.go`'s table list names the new table.

## 4. Backfill

The MV sees only inserts made after it exists, so history is loaded once. The
split is on `events.insert_time` (DEFAULT `now64(3)`, set once per row at
insert). Each row then goes to exactly one side:
- the MV takes rows with `insert_time >= cutover`;
- the backfill takes rows with `insert_time < cutover`.

This holds whatever their `occur_time`, so a late event (an offline device
flushing old events) is neither lost nor counted twice. It also holds for an
insert that was in flight while the MV was created. ClickHouse stamps an
insert's rows and picks the views it writes to in the same moment: when the
insert starts, or for an async insert when ClickHouse flushes its buffer. So
with the MV in place before the cutover, an insert that began without it is
stamped before the cutover, and one stamped at or after the cutover began after
the MV existed. `TestIntegration_InsertsStampRowsWhenTheyPickTheirViews` pins
that on the tests' ClickHouse.

Migration 019 runs the build, so `pug migrate` builds the rollup on every
install, self-hosted ones included (decision 4). It is a Go migration
(`schema/clickhouse/migrations/019_event_rollup_30m_build.go`), because the
cutover comes from ClickHouse's clock when it runs, which a SQL file can't name
ahead of time. The steps are `rollup30m.Events.Build`
(`internal/core/insights/rollup30m`), which `pug clickhouse rebuild-rollup
--truncate` also runs on demand. A plain rebuild runs steps 3 and 4 into a copy
and swaps it in (section 8):

1. It takes the rollup's lock, `dashboard_event_rollup_30m_build_lock`, and
   refuses while another build or rebuild holds it ([numeric-rollup.md](numeric-rollup.md),
   section 3). Before that it refuses a `CLICKHOUSE_URL` over HTTP, or one whose
   protocol it can't tell (`ErrNotNative`): over HTTP a restart of ClickHouse
   doesn't stop a run that outlived its lock (same section). It then drops both
   MVs and any copy a stopped rebuild left, and truncates the table, past
   ClickHouse's limit on the size of a table it drops or empties
   ([numeric-rollup.md](numeric-rollup.md), section 3), so a failed
   build is redone by running it again. A server reading the table meanwhile
   would serve partial numbers, so it runs only where none does: migration 019
   runs it over a rollup with no finished MV, and `--truncate` with the setting
   off on every server.
2. If `events` is empty, there is nothing to backfill. It creates the MV with no
   cutover. The MV misses only an insert that picked its views before it
   existed, and `system.processes` lists such an insert until it has committed:
   as an INSERT, or for an async insert as its flush. The flush runs on its own
   once the insert is queued, in the server's default database, and its query
   names the table it writes; an insert still queued picks the MV when its
   flush begins. So if no INSERT or flush runs in the database or names it, and
   `events` is still empty, it goes to step 5. Otherwise it drops the MV and
   goes on to step 3, whose backfill counts that insert's rows. So does a user
   that can't read `system.processes`, a grant nothing else in the build needs.
3. It reads ClickHouse's clock (`now64(3)`, the clock that stamps
   `insert_time`) and takes a cutover 30 seconds after it, rounded up to a whole
   second. It creates the MV with that literal under a temporary name,
   `dashboard_event_rollup_30m_mv_building`, and reads the clock again. Past the
   cutover, the MV came too late: an insert that began in between is stamped
   after the cutover but never writes to the MV. It then drops the MV and takes
   a new cutover, and fails with `ErrCutoverPassed` after three tries. With the
   MV in place ahead of its cutover, it polls ClickHouse's clock until it reads
   2 minutes past the cutover, so inserts stamped before the cutover have landed
   before the backfill reads them. A skewed clock on the host
   running the build moves neither. The cutover needs no bucket alignment: a
   bucket it splits gets one part from the backfill and one from the MV, which
   the AggregatingMergeTree merges like any two inserts.
4. For each UTC month of `occur_time`, oldest first, it inserts the month's rows
   with `insert_time < cutover`, through the same SELECT as the MV. One INSERT
   per month keeps each statement small. Each runs with `max_memory_usage`,
   4 GiB unless `--max-memory-usage` says otherwise, spills its GROUP BY to disk
   at half that, and writes its parts without the merge on insert, which would
   copy each block, while every read sums across parts anyway, so a month whose
   keys outgrow the cap still finishes, only slower. A month that needs more even so fails the
   build, and its error names the flag: `pug migrate` can't raise the cap, so
   past such a failure run `pug clickhouse rebuild-rollup --truncate
   --max-memory-usage <bytes>` (with `--rollup numeric` for migration 022's
   rollup), and `pug migrate` then keeps the built rollup. Each month also runs
   under a deadline of its own, an hour unless `--max-execution-time` says
   otherwise, and one past it fails the same way, naming that flag. Without it,
   clickhouse-go bounds a statement only by its connection's read timeout, 300
   seconds by default, which it sets once as the statement starts and never
   renews, so a longer month would fail every build. clickhouse-go sends the
   deadline on as `max_execution_time`, a few seconds later, so ClickHouse stops
   the INSERT too. Where the ClickHouse user's profile caps
   `max_execution_time` under that, the deadline fits under the cap, where it
   sets a minimum over it, the deadline rises to the minimum, and where the
   user can't change it, the deadline is about 4 seconds under the profile's
   value, which it then sends, or, at 0, a fraction of a second or under 7
   seconds, a month runs with no deadline of its own, and `read_timeout` in
   `CLICKHOUSE_URL` bounds it, and where it refuses the value a month would
   send, the build is refused before it changes anything
   ([numeric-rollup.md](numeric-rollup.md), section
   3). Each month sets every overflow mode to `throw`, as every read the build
   acts on does, so one stopped at a limit fails rather than inserting part of
   its rows. It reads `events` with the deletes still running on them applied
   (`apply_mutations_on_fly = 1`), so a row that purge, retention or erasure
   queued a delete of never reaches the table, and leaves the query condition
   cache alone, which such a read would fill with granules it read as empty. A
   profile whose limits refuse a value the build sends, as one that fixes an
   overflow mode to another than `throw` or `max_table_size_to_drop` at a
   limit, or sets a maximum on `max_memory_usage` under the memory cap, is
   refused before the build changes anything
   ([numeric-rollup.md](numeric-rollup.md), section 3). A caller's
   deadline reaches no statement, but still stops the build. The month bounds
   compare as `DateTime64`: ClickHouse prunes parts by a whole-second
   `toDateTime` bound on `occur_time` as if it were a second earlier, which
   would drop a part whose rows all sit in a month's last second.
5. It renames the MV to `dashboard_event_rollup_30m_mv`. Only that name marks a
   finished build: the server's startup check (`RollupBuilt`) and migration
   019 (`rollup30m.Events.Built`) look for it alone, so a build cut off part way is
   never taken for a finished one. Its MV, still under the temporary name, keeps
   writing into the table until a rerun with `--truncate`, or migration 019's,
   drops it. A build that loses ClickHouse's answer to the rename says that it
   may have finished: if the MV has that name, it did, and a rerun with
   `--truncate` would only empty it again.

Migration 019 skips a rollup that is already built, such as one built before
the deploy, and otherwise builds as `--truncate` does, clearing what an
unfinished build left, unless a run killed outright left the lock, which it
refuses until the lock is dropped. Its down takes the same lock, then drops both
MVs and empties the table.

On a database with events, a build takes the cutover's 30 seconds and the 2
minutes after it, then a read of every event. Run it when the server is least
busy, and ahead of the deploy where migrations run under a deadline (section 8).

The numeric property rollup, `dashboard_numeric_rollup_30m`, is built the same
way by migration 022, and rebuilt by swapping a copy in: see
[numeric-rollup.md](numeric-rollup.md).

## 5. Query side

All in `internal/core/insights`:

- **The setting is the gate.** `PUG_ROLLUP_30M_ENABLED` decides which rollup
  serves:
  - **Off**, the default: routing is exactly as before this change. The daily
    table serves trends and segmentation for `""` and `"UTC"`, and top K for
    any project, when the window starts at UTC midnight.
  - **On:** the 30-minute table serves every trends, segmentation and top K
    read a rollup can serve, and the daily table serves none of them.
  - **On, but not built:** before migration 019 has run, while a build runs,
    or after one was cut off, the table is empty or partial. A server checks at
    start that the finished MV exists (`RollupBuilt`). Without it, the server
    logs a warning and routes as with the setting off, until a restart after the
    build. The check runs only at start, so a server already running reads
    whatever a rebuild with `--truncate` leaves (section 8).
  - Either way, the filter picker's counts of promoted dimensions
    (`BuildPromotedAutoPropertyKeysQuery`) read the daily table.
- **Alignment at the bucket grain.** A window with `from` on a 30-minute UTC
  boundary, and `to` on one too, or live, reads the table alone:
  `splitRollup30m` finds no edges. A local midnight is on that grid in every
  zone whose offset is a multiple of 30 minutes. Any other window reads its
  edges from raw events (below).
  - The window is a `bucket >= from AND bucket < to` instant range, with a live
    `to` rounded up to the next boundary.
  - A live `to` is the browser's clock, which the server's `now` has passed by
    the request's flight time. A `to` at or after `now` minus 2 minutes
    (`rollup30mLiveSlack`) counts as live. The rollup then also counts what lies
    between `to` and the next boundary: the flight time's events, and any dated
    ahead of the clock by device clock skew. Raw stops at `to`. A `to` one
    millisecond before a whole minute is never live (`closedEnd`): the app ends
    a closed preset or a custom range there, and a closed window must read
    alike at any `now`. A live `to` lands there once in 60,000 requests, and
    its last bucket is then read from events, which is still exact.
  - A closed preset (Yesterday, Last week) ends at 23:59:59.999 local. With the
    setting on and this rollup's MV built, `ExecuteQuery` moves a `to` one
    millisecond before a boundary onto it (`normalizeInclusiveEnd`) before
    routing, so raw and rollup read the same window, the last millisecond
    included.
  - The app floors `from` to the bucket boundary in the reporting zone
    (`alignRangeStart`) before it sends a query, so its windows start on the
    grid: Last 24 hours at HOUR granularity starts at the top of a local hour.
    A query whose `from` is off the grid, such as an API caller's unfloored
    `now - 24h`, reads its first partial bucket from raw events.
  - A browser in a 45-minute zone sends an unaligned `from`. Its top K reads the
    edges from raw; its trends and segmentation go raw, as the zone's hours are
    off the grid.
- **Edges off the grid.** The app's previous-period comparison shifts a live
  window back by its own length, so it ends on the grid and starts at an
  arbitrary millisecond; a calendar slice ("Today" at 09:17 against yesterday
  00:00 to 09:17) ends in the past off the grid. Such a window is split
  (`rollup30mSplit`):
  - **Body:** the whole buckets from the first boundary at or after `from` to
    the last at or before `to`, or the boundary after a live `to`, read from the
    table.
  - **Edges:** `[from, first boundary)` and, for a past `to`, `[last boundary,
    to)`, each shorter than a bucket, read from `events` for the project and
    the edge's instants through `rollup30m.DimColumns`: the MV's expressions
    for the request's one dimension, built from the same list as the MV's
    `ARRAY JOIN` (`TestDimColumnsMatchSelect`). An edge row then has the
    table's columns and values by construction. It reads no `ARRAY JOIN`:
    ClickHouse 26.5's analyzer loses an `ARRAY JOIN`'s columns when a query
    tests them with `IN` over a CTE, which a breakdown's top N does.
  - The builders read a CTE that unions the two where they would read the
    table: `rollup_src` in segmentation and top K, and in trends
    `rollup_src_<i>` on each event's `UNION ALL` branch, which keeps the
    branch's args together. Counts add, and an edge's `uniqState(distinct_id)`
    merges with the table's, so the edges add no error of their own: totals,
    unique users and top N equal raw's, apart from what a live `to` adds (above)
    and the duplicate over-count (Goals).
  - An edge row carries the 30-minute bucket its events fall in, so the local
    hour, day, week and month bucketing it gets equals raw's for every zone the
    route admits.
  - A window with no whole bucket goes raw: there is nothing for the table to
    serve. A live `to` counts as the boundary at or after it, so a live window
    reads the table once a boundary lies inside it. A window already on the
    grid builds the SQL it built before.
- **Bucket with the shared expression.** The rollup's bucket is
  `bucketExpr(granularity, "bucket", tz)`, the same function the raw builders
  call with `occur_time`. Day, week, month and hour buckets are then computed in
  the project's zone from UTC instants, byte-identical to the raw path.
  `""` and `"UTC"` bucket in a named `'UTC'` on both paths (decision 1).
- **Hour granularity.** The 30-minute route admits `GRANULARITY_HOUR` when,
  over the whole window, the zone's offset is a multiple of 30 minutes and every
  change of offset falls on the 30-minute UTC grid (`tzx.OffsetsAligned`, which
  walks the zone's transitions). Day, week and month need the same. Minute
  granularity stays raw.
- **DST.** A DST shift of an hour, or Lord Howe's 30 minutes, keeps boundaries
  on the grid through a transition. A day bucketed in the zone is 23 or 25
  hours from the same rows, as on the raw path. A change off the grid would
  split a bucket between two local days: St. John's changed at 00:01 local
  until 2011 (02:31 UTC in November 2010), so a window holding such a change
  goes raw.
- **Top K** reads the new table through the same split, edges included, in any
  zone: it has no time buckets.

## 6. Deletion

- **Purge.** Purge deletes by `project_id` from an explicit list
  (`purge.tables` in `internal/core/purge/stage.go`), which names the new table.
- **Retention.** `{name: "dashboard_event_rollup_30m", before: "bucket <
  toDateTime(?, 'UTC')"}`. The cut is the first of a UTC month, which is a
  bucket boundary, so no bucket straddles it, and the comparison is between UTC
  instants whatever the server's zone. The daily entry stays until that table is
  dropped.
- **Erasure.** Nothing. As with the daily table, the key has no person:
  `uniq_state` holds hashed distinct ids inside an aggregate state, and there is
  no row to delete for one person. `pug cron rollups` rebuilds the table from
  `events` while a completed request waits, which drops the erased ids' hashes
  ([`rollup-erasure.md`](rollup-erasure.md)). [`erasure.md`](erasure.md) names
  the new table.
- **During a rebuild.** A rebuild swaps a copy in as the numeric rollup's does,
  through the same code, and applies the deletes purge and retention make while
  it runs the same way, with the same cases left for their next pass or a rerun
  ([numeric-rollup.md](numeric-rollup.md), section 7, "During a rebuild").

  An INSERT into `events` that runs while the swap's exchange does can write its
  rows twice, or not at all. ClickHouse resolves each view's target by name
  while it builds the INSERT, one view after another, and the exchange waits
  for no INSERT: one that resolves the live view's target before the exchange
  and the copy's view's after writes both into one table. Measured on 26.5 and
  26.8 with seven views on one table, as `events` has during a rebuild, the
  window is 45 to 250 microseconds of each INSERT, or of each async insert's
  flush, so at one INSERT a second a rebuild meets it about once in 4,000 to
  22,000 runs. The batch's rows then stay doubled or missing in their buckets
  until the next rebuild; a double leaves unique users as they were, since
  `uniq_state` takes an id once however often it is merged.

## 7. Tests

- **A non-UTC server.** `testutil.SetupClickHouseIST` starts a second test
  ClickHouse in Asia/Kolkata, set through its server config (`<timezone>`). The
  tests that depend on the server's zone run on it.
  - `session_timezone` can't stand in: on the harness image it moves `now()`,
    literals and `timezone()`, but a zone-less `DateTime64` column such as
    `occur_time` is still read in the server's zone.
  - The default container stays in UTC, so the daily-path tests keep reaching
    the daily table, and need nothing until the daily table is dropped.
- **Parity, raw against rollup**, through `ExecuteQuery` with the setting on,
  on the non-UTC server. Events sit within a minute either side of each local
  midnight and hour boundary, for Asia/Kolkata (+5:30), Europe/Helsinki (+2),
  America/New_York across 2026-03-08 and 2026-11-01, Australia/Lord_Howe across
  its 30-minute DST shift, `Etc/UTC` and `""`. Each covers day, week, month and
  hour trends, segmentation and top K, with and without a materialized
  breakdown, both cookieless and bot states, a live window whose `to` trails
  `now`, and an inclusive end whose last millisecond holds an event, counted
  exactly on both paths. Each case first checks the 30-minute table serves it.
- **Routing.** The setting on and off; the app's windows (a live `to` behind
  `now`, an inclusive end, local midnights, Last 24 hours floored to a local
  hour); windows off the grid at either end, where every read of the table
  comes with a read of its edges from raw events; and the fallbacks:
  Asia/Kathmandu trends, St. John's across its 2010 change, a window with no
  whole bucket, and minute granularity go to raw. `splitRollup30m`'s cuts are
  pinned on each side of the live slack.
- **Edges.** Parity cases whose window starts off the grid (the app's
  previous-period comparison), ends in the past off the grid, or both, with
  events of both kinds seeded inside each edge and just outside the window:
  hour and day trends of one event and of two, unique users, a `$country`
  breakdown, segmentation, and top K by events and by users, with and without
  `$others`, each first checked to be served by the 30-minute route. In one
  more, an edge alone decides the top value of a top K and of a breakdown's
  top N.
- **`""` is UTC.** A `""` project's buckets equal an `Etc/UTC` project's on the
  non-UTC server, and the profile heatmap's days are UTC dates there.
- **Build.** On the non-UTC server, rows inserted on both sides of a cutover,
  including a late event whose `occur_time` is before the cutover but whose
  `insert_time` is after it, are counted exactly once, a rebuild swaps a fresh
  copy in, and a build rebuilds it in place. With no stand-in for the wait, the
  cutover and the wait follow ClickHouse's clock. An empty `events` table gets
  an MV with no cutover and no wait, unless an insert or an async insert's flush
  is under way, which a cutover's backfill then counts, or `system.processes`
  can't be read. A build cut off part way leaves the rollup unbuilt, and the
  next build starts it over. An event in a month's last millisecond, in a part
  of its own, is backfilled. An insert stamps its rows when it picks its views:
  at its start, or at an async insert's flush. A build whose MV appears only
  after its cutover tries a new one, and gives up after three.
- **Migration 019.** It keeps a rollup that is already built and starts over an
  unfinished one, and its down empties the table. The harness migrates every
  test database through it, over an empty `events` table, so every event a test
  inserts reaches the rollup. The ClickHouse runner, which now takes the Go
  migrations through a goose provider, upgrades a database that goose's global
  API migrated through 017: it applies 018 and 019 once each, leaves the earlier
  version rows alone, and applies nothing on a second run.
- **Startup check.** `RollupBuilt` is true on a migrated database and false
  while a build runs. A server with the setting on and no MV warns and routes as
  with the setting off.
- **Pins.** The 30-minute MV's dimension list equals the daily MV's. The purge,
  retention and lint lists name the new table. `rollup30m.Columns` is in the
  MV's column order, and `DimColumns` covers every dimension a builder reads.

## 8. Rollout

| Step | Change | Effect |
|---|---|---|
| 1 | Deploy. Migration 018 creates `dashboard_event_rollup_30m`, and 019 builds it: MV with cutover, then the monthly backfill. | Read load for a few minutes. `pug migrate` lasts as long as the build. |
| 2 | Check per-project `$__total__` from the new table against `events` by UTC day, within the over-count. | Nothing. |
| 3 | Set `PUG_ROLLUP_30M_ENABLED`. | Trends, segmentation and top K tiles with no filters and at most one materialized breakdown read the rollup, flat as their data grows. |
| 4 | After a release with the setting on, and the two changes below: drop the daily MV and table; the setting becomes the default, then goes. | Nothing. |

Step 4 needs two changes first:
- The filter picker's counts of promoted dimensions
  (`BuildPromotedAutoPropertyKeysQuery`) read the daily table whatever the
  setting, so they move to the 30-minute table.
- A server that finds no finished MV at start routes as with the setting off,
  which reads the daily table. Without that table, that fallback becomes raw
  events.

Before step 1:
- An operator whose ClickHouse server isn't in UTC and who has projects with a
  `""` timezone sets those projects' timezone to the zone they chart in today:
  from this release `""` buckets in UTC, and their charts would otherwise shift
  at the day edges.
- Where `pug migrate` runs under a deadline, such as a deploy's pre-sync job,
  run `pug clickhouse migrate` from the new release once beforehand, with no
  deadline. The deploy's own run then finds 019 applied and does nothing. The
  release before keeps running meanwhile: it reads neither the table nor the
  MV, and its inserts feed the MV like any others.

A rebuild on demand, `pug clickhouse rebuild-rollup`, swaps a fresh copy in
with the setting on, through the same code and checks as the numeric rollup
([numeric-rollup.md](numeric-rollup.md), section 6). One killed outright leaves
its lock and its copy, which keeps rows past retention until it is dropped
([numeric-rollup.md](numeric-rollup.md), section 9). `--truncate` rebuilds in
place instead, for a database the swap refuses: it starts by dropping the MV and
emptying the table, and a server checks for the MV only at start. So:
1. turn `PUG_ROLLUP_30M_ENABLED` off on every server, or they serve partial
   numbers until the rebuild ends;
2. run the rebuild, while no `pug migrate` runs; the rollup's lock refuses it
   while another build or rebuild runs, a migration's included, and the down of
   019 takes the lock too;
3. turn the setting back on.

The down step of migration 019, or of 022 for the numeric rollup, drops the MV
and empties the table as well: before it, turn `PUG_ROLLUP_30M_ENABLED` off on
every server, or restart every server once it ran, since a server keeps the
routing it chose at start. Either down step also refuses, before it changes
anything, a ClickHouse user whose profile doesn't allow `max_table_size_to_drop`
at 0, however small the table ([numeric-rollup.md](numeric-rollup.md), section
3): check the user the migration runs as beforehand.

A self-hosted server builds the rollup at its next `pug migrate` and keeps its
current routing until its operator turns the setting on. Turning the setting on
before 019 has run changes nothing but a warning at start. From this release the
MV runs on every install, setting on or off: each insert into `events` also
writes the 30-minute table, which takes disk beside the daily one.

## Decisions

1. **An empty reporting timezone means UTC.**
   - `bucketExpr` names `'UTC'` for `""` and `"UTC"` instead of emitting
     zone-less SQL that follows the server's zone. Every reporting timezone then
     renders SQL that names its zone.
   - `tzx.Load("")` already returns `time.UTC`, so the Go side of window
     alignment needs no change. The change ends a split in which a `""`
     project's windows were UTC while its buckets were the server's zone.
   - `events.Reader.queryHeatmap` grouped a profile's activity by
     `toDate(occur_time)`, zone-less: the same class of bug. It names `'UTC'`.
   - `tzx`'s package doc says `""` and `"UTC"` are UTC.
2. **The setting is the gate, not the server's zone.** With the setting off,
   routing is unchanged, wrong edges on a non-UTC server included; with it on,
   the daily table serves no trends, segmentation or top K read. So:
   - there is no server-zone check at startup;
   - `tzx.IsUTC` keeps its meaning, which the setting-off route uses. Accepting
     `Etc/UTC` there would send UTC projects to the daily table's server-zone
     days while the setting is off.

   With the setting off, a `""` project buckets raw in UTC while the daily table
   buckets in the server's zone. That matters only on a non-UTC server with a
   `""` project.
3. **Raw-path growth is separate.** Filtered tiles, funnels, retention and user
   flow on a busy project get their own design.
4. **The build is a migration.** An upgrade step outside `pug migrate` is one a
   self-hosted install misses, and its servers would then warn and stay on the
   daily rollup for good.
   - The cutover comes from ClickHouse's clock at run time, so 019 is a Go
     migration. The Go migrations are passed to goose explicitly
     (`migrations.Go()` into `goose.WithGoMigrations`), never registered
     globally: goose's global API, which runs the Postgres migrations, takes in
     every globally registered Go migration, and the two stores' version
     numbers overlap.
   - The MV is built under a temporary name and renamed last, so an interrupted
     build is redone, never skipped.
   - On a database with history, the build makes `pug migrate` take minutes. A
     deployment whose migrations run under a deadline builds ahead of the
     deploy (section 8).
   - `pug clickhouse rebuild-rollup` stays, for a rebuild on demand.
5. **Edges come from raw events, not from snapping the window.** The app could
   round its previous-period window onto the grid, but then the two periods
   differ in length by up to a bucket, which early in a day is most of the
   window. Reading the partial buckets from raw keeps every window as sent, and
   serves API callers' unaligned windows too, at the cost of scanning under a
   bucket of raw events at each edge.
