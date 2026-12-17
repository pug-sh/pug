# Bucketed property maps on events

## Why

A tile that reads one event property, such as the sum of a numeric custom key or
a top K by one, reads the whole `custom_properties` map of every event in its
window. In the bench below, a sum of one custom key by day used 0.59
CPU-seconds where `count()` over the same rows used 0.05, and nearly all of the
difference is reading the map.

Recent ClickHouse can store a `Map` column in buckets. Each key is hashed to a
bucket, and each bucket is stored as its own set of streams, so a read of one
key reads only that key's bucket. This speeds every raw read of one key:
filtered tiles, top K by user, property filters, the value typeahead and
breakdowns on keys that have no column of their own. The numeric rollup
([numeric-rollup.md](numeric-rollup.md)) serves numeric tiles with no filter and
no breakdown from a table of its own; buckets speed up the reads it can't serve.

## Goals

- A read of one key, in either map, reads one bucket.
- Inserts cost what they cost today.
- A ClickHouse below the floor (see Version floor) is refused with a clear
  message, by `pug migrate` and at startup.
- Existing months convert by an operator step, never inside `pug migrate`.

## Non-goals

- No change to a query, a proto or an API. Pug reads properties as it does now.
- No new table.
- A self-hosted install doesn't have to convert old months. Months still being
  written convert by themselves (see Design).

## Anti-goals

- An erasure that slows past its time limit. A delete on a bucketed part takes
  about 2.5x as long, so buckets land after async erasure (see Order of
  landing).
- A ClickHouse rolled back below the floor failing with an error that never
  names the version.
- Converting every month into a layout ClickHouse has since fixed.

## What ClickHouse offers

- Bucketed `Map` serialization is ClickHouse #99200. It shipped in 26.4, and in
  the 26.3 line from 26.3.2.3; 26.3.1.896 refuses the setting as unknown. The
  settings are MergeTree table settings. ClickHouse refuses
  `map_serialization_version` as a column setting (checked on 26.3.77.6 and on
  26.5; only `min_compress_block_size` and `max_compress_block_size` are allowed
  per column), so both maps get buckets or neither does.
- The first releases store a map's keys in bucket order. That broke
  `ORDER BY`, `DISTINCT`, `GROUP BY`, `min`, `max` and equality on whole maps.
  #109178 fixed it by storing each pair's bucket in one more stream, which a
  read uses to restore the written order. It shipped in 26.8 and in patches of
  26.3, 26.5, 26.6 and 26.7, never 26.4. A part written before the fix keeps
  bucket order for good. #113047 then kept that stream in step when a read
  skips rows.
- Later fixes don't move the floor. #131182 fixed the same reordering in
  Compact parts written with `write_marks_for_substreams_in_compact_parts = 0`.
  It is in 26.11 and later only, but every accepted release defaults the
  setting to 1 and pug never sets it, so a merge that writes a small bucketed
  part as Compact keeps the order (the bench below checked both values). #132830
  makes a read of a damaged part fail with an error, and #130291 cuts the reads
  of a mutation's precheck on an `m['key']` predicate, which pug's deletes don't
  use. Fixes were still landing in November 2026, so the newest patch of a line
  is the safest.
- With `map_buckets_strategy = 'linear'`, a part gets
  `round(map_buckets_coefficient * average keys per row)` buckets per map,
  clamped to 1 and `max_buckets_in_map` (32 by default).
- `map_buckets_min_avg_size` (32 by default) gives one bucket to a map that
  averages fewer keys than it. Pug's maps average about 6 to 12 keys, so it is
  set to 1.
- `map_serialization_version_for_zero_level_parts = 'basic'` writes the parts an
  insert creates without buckets. Only a merge writes buckets.
- A part records its own layout. Plain and bucketed parts coexist, and both stay
  readable whatever the table setting says.
- Not checked on ClickHouse Cloud, whose tables are SharedMergeTree, though the
  docs site names it as an option.

## Approaches

1. **A table setting set by a migration, merges convert, an operator rewrites
   old months (chosen).** Inserts stay as cheap as today, the migration is
   metadata only, and the setting backs out with `RESET SETTING`.
2. Buckets on insert too (`map_serialization_version_for_zero_level_parts =
   'with_buckets'`). An earlier bench on a narrower table measured 1.7x the
   insert CPU, and every part is merged again anyway. Rejected.
3. A new bucketed table filled by a copy, then `EXCHANGE TABLES`. It needs twice
   the disk, a window in which inserts must reach both tables, and far more
   code. Rejected.
4. Buckets for `custom_properties` only. ClickHouse refuses the setting per
   column. A `map_buckets_min_avg_size` between the two maps' averages would
   split them by each part's average, which moves with the mix of projects in a
   part. Rejected.
5. Rewrite old months inside the migration. A month takes minutes to tens of
   minutes, `pug migrate` runs before every deploy, and the rewrite would hold
   erasure deletes for as long as it runs. Rejected.
6. A `pug clickhouse convert-maps` command in place of the runbook, with the
   checks built in. Considered. Converting is a one-time job per install, so a
   runbook was chosen.

The `sqrt` strategy gave about half of `linear`'s gain on one-key reads in the
earlier bench, so `linear` it is.

## Design

### The migration

A Go migration, 023 (`schema/clickhouse/migrations/023_events_map_buckets.go`),
registered in `migrations.Go()`:

1. Read `SELECT version()`, take its first four dot-separated numbers and
   ignore the rest (vendor builds append text), and compare them with the floor
   of the server's release line (see Version floor). Below it, it fails, naming
   the server's version, that line's floor and the fix: upgrade ClickHouse,
   26.8 LTS recommended, then run pug again. A version it can't parse
   logs a warning and lets the ALTER decide.
2. `ALTER TABLE events MODIFY SETTING map_serialization_version =
   'with_buckets', map_serialization_version_for_zero_level_parts = 'basic',
   map_buckets_strategy = 'linear', map_buckets_coefficient = 1,
   map_buckets_min_avg_size = 1`. Metadata only: it rewrites nothing and returns
   at once.

Down resets the five settings. Parts already written with buckets stay that way
and stay readable; merges write plain parts again.

From the migration on, every merge writes buckets. A month still taking inserts
converts as its parts merge. A month whose parts no longer merge stays plain
until the runbook rewrites it.

023 follows the numeric rollup's two, 021 and 022. If another ClickHouse
migration merges first, this one takes the next free number: its file name, its
`Go()` entry, `TestIntegration_Migration023`'s versions, the newest version
`TestIntegration_UpgradesADatabaseTheGlobalAPIMigrated` pins, and every mention
of the number.

### Startup check

`internal/deps/clickhouse`'s `createConnection` reads `version()` after its
`Ping`. Every process that opens ClickHouse goes through it, but for the three
below that open it through `database/sql`: the server, every worker, the cron
jobs but `pug cron rollups`, `pug seed` and the demo worker.

- A failed ping or a failed `version()` is today's connection error. The process
  exits and a restart tries again, so an unreachable ClickHouse recovers by
  itself.
- A version below its line's floor is an error of its own that names the
  version, the floor and the fix, and the process exits. A write-only worker
  exits too. A server without bucketed `Map` refuses to attach a table whose
  metadata carries `map_serialization_version` ("Unknown setting ... Cannot
  attach table"), even when every part is plain, as seen going from a 26.5
  build down to 26.2. `events` is then missing, and every query and insert on
  it fails with an error that never names the version. A server below the
  floor that has bucketed `Map` attaches the table and serves it with keys
  reordered (see Version floor), and only this check stops it.
- A version string it can't parse logs a warning, and startup goes on.

The goose runner (`internal/app/migrate/clickhouse`),
`pug clickhouse rebuild-rollup` and `pug cron rollups` open ClickHouse through
`database/sql` with `OpenDB`, which skips the check, so they run it themselves.
The runner checks before it applies any ClickHouse migration, every time: once
023 is applied nothing is pending, so a ClickHouse rolled back after it would
otherwise meet no check. `pug migrate` runs it last, after Postgres and NATS, so
a refused run has already migrated those two. A rollback doesn't check, since
023's down only takes the settings off. It rewrites no part, so it is no way
back below the floor (see To back out, in the runbook). `pug migrate` only goes
up; the rollback is `pug clickhouse migrate --direction down --num N`, which
undoes the newest N migrations (`--num 1` undoes 023 while it is the newest),
and without `--num` undoes them all. `pug seed` checks through
`createConnection` before its reset. The reset drops Postgres, then runs the
runner's down, which doesn't check, and its up, whose refusal would come after
both stores were dropped and leave ClickHouse without its tables.

Each check reads the version of the server that answers it. A process checks
once, when it connects; the runner, `pug clickhouse rebuild-rollup` and each run
of `pug cron rollups` check before they start; and 023 checks the server its
`ALTER` changes, on the same connection. Pug runs against one ClickHouse server.
Behind a proxy or a failover that can send a connection, or over HTTP a single
request, to another server, every server it can reach must be at or above the
floor, from before 023 runs for as long as pug runs: a running process never
checks a server its later connections reach, and one below the floor serves
bucketed months with their keys reordered, or can't attach `events`.

### Version floor

The floor is the fixed layout: on each release line, the first release with
both #109178 and #113047.

| Release line | Oldest release accepted |
|---|---|
| 26.3 (LTS) | 26.3.18.32 |
| 26.4 | none, it never got the fix |
| 26.5 | 26.5.7.64, its last |
| 26.6 | 26.6.3.62 |
| 26.7 | 26.7.4.58 |
| 26.8 (LTS) and later | every release |

Accepting each line's fixed release costs nothing, but the docs recommend 26.8
LTS, or 26.3.18.32 or later for an install staying on the 26.3 LTS. 26.5 to 26.7
get no more patches, while 26.8 and 26.3 are long-term lines, and bucketed `Map`
was still being fixed in November 2026.

A floor at the feature itself (26.3.2.3 on the 26.3 line, 26.4 and later
otherwise, checked by the setting's presence in `system.merge_tree_settings`)
was considered. It would need no server upgrade, but a month converted on a
build without the fix keeps its keys in bucket order for good, so it was
rejected.

With the floor:

- `docs/architecture/clickhouse.md`'s "Version requirement" paragraph states the
  floor, and so does the docs site's self-hosting requirements page (a companion
  change in the docs repository). The paragraph also says that a server before
  26.11 keeps `write_marks_for_substreams_in_compact_parts` at its default.
- The test image (`internal/testutil`) and the dev compose file move to a 26.8
  build in a pull request of their own (#293), merged first. It checked the
  backward-incompatible changes of 26.6, 26.7 and 26.8 against the defaults pug
  relies on, such as `async_insert`, `precise_float_parsing` and
  `use_top_k_dynamic_filtering`, ran the full test suite on 26.8, and moves
  every branch's tests onto 26.8. 26.7 turns `precise_float_parsing` on, so
  `propertyNumericExpr`'s integration test runs its queries with the setting
  off, the default through 26.6, and the comments say a text read goes wrong
  only there; the typed-slot read stays for such a server. The suite also found
  that from 26.7 `EXPLAIN PLAN` prints a read's order as `Read type:`, where
  one test looked for `ReadType:`.
- Going back a release line was seen to fail for one pair. From a 26.5 build
  to 26.2, after `RESET SETTING` and a remerge the table attached, but 26.2
  marked every part the 26.5 build had written as broken on start, even in a
  table of only `String` and `Map(String, String)`.
- Going back below the floor, to a release that has bucketed `Map`, was seen to
  serve reordered maps without an error. From 26.8.65.19 to 26.5.1.882, with
  one month merged into a bucketed Wide part and another into a bucketed
  Compact part, 26.5.1.882 started, `events` attached, nothing was detached,
  and a `SELECT` and an `INSERT` worked, but both parts read their keys in
  bucket order, not in the order 26.8 had returned. Nothing in the server stops
  that rollback; pug's check does.

## What changes for reads, merges and deletes

Bench: ClickHouse 26.8.65.19 on a 16-CPU machine shared with other work, so the
times are provisional; plain and bucketed runs alternate, so the ratios hold
better than the times. Pug's full `events` schema after migration 020. 18M
synthetic app events over three months, about 6M a month, across 5 event kinds
with 7 to 12 custom keys and 6 auto keys each; 1% of them carry 35 more keys of
every Variant type, and 0.5% an empty custom map. Each month was inserted in
batches, then merged to one part, plain or bucketed. Medians of 5 rounds with
the query cache and the query condition cache off.

| Read of one key, over 8 days | Plain | Buckets |
|---|---|---|
| Sum of a custom key by day | 100 ms, 0.59 CPU-s | 35 ms, 0.16 CPU-s |
| The same over 30 days | 220 ms, 2.54 CPU-s | 65 ms, 0.62 CPU-s |
| Average of a custom key by day | 111 ms | 30 ms |
| Top 100 users by the sum of a custom key | 121 ms | 52 ms |
| Count by day, filtered on a custom key | 114 ms, 396 MiB | 24 ms, 14 MiB |
| Values of one custom key (typeahead) | 122 ms, 341 MiB | 27 ms, 14 MiB |
| Top 10 of one auto key | 63 ms | 52 ms |
| `count()` over the same rows | 13 ms | 12 ms |

A read of a whole map reads every bucket's streams: 102 for `custom_properties`
in the bench against 10 plain, and 62 for `auto_properties`. Pug reads whole
maps to show events, in the explorer and a person's activity feed, and to
rebuild the numeric rollup.

| Read of whole events | Plain | Buckets |
|---|---|---|
| Explorer, newest 100 | 19 ms | 31 ms |
| Explorer by event name, 216 | 29 ms | 36 ms |
| Events of one 5-minute window, 101 | 13 ms | 20 ms |
| One session's 40 events, stored together | 22 ms | 37 ms |
| Feed of a person with 300 events over three months, 20 | 49 ms | 82 ms |
| The same feed, 101 | 85 ms | 172 ms |
| Feed of a person with 100 events spread evenly over three months, 20 | 37 ms | 57 ms |
| The same feed, 101 | 74 ms | 158 ms |

The feed is the worst case: about +85 ms, 2x, for a page of 101. Its cost
follows the number of granules the page's events fall in, at most one per event
shown, so it grows with the page size and how spread out the person's events
are, not with the project's volume.

Nothing reads whole maps in the background. Migration 016 fills the property
keys from each inserted block, which is in memory and never a stored part, and
017 dropped the refreshable view that scanned `events`. Every view over `events`
fires on insert, so none reads a stored part.

An operator's rebuild of the numeric rollup does read them: `pug clickhouse
rebuild-rollup --rollup numeric` reads the whole `custom_properties` of every
stored event. Migration 022 builds that table before 023 sets the buckets, so
only a later rebuild meets bucketed parts. It writes the same rows from them, in
1.5 to 1.6x the time and with 2 to 2.5x the memory. One month's insert, with the
settings a rebuild sends it, from one part, on 4 CPUs:

| A month of | Plain | Buckets |
|---|---|---|
| 5.9M events of about 10 keys, 10 buckets | 1.7 s, 6.3 CPU-s | 2.7 s, 9.7 CPU-s |
| Its peak memory with 16, 32 and 64 threads | 230 MiB, 423 MiB, 821 MiB | 448 MiB, 844 MiB, 1.62 GiB |
| 2M events of about 40 keys, 32 buckets | 3.5 s, 12.7 CPU-s | 5.5 s, 20.7 CPU-s |
| Its peak memory with 16, 32 and 64 threads | 477 MiB, 869 MiB, 1.15 GiB | 1.14 GiB, 2.12 GiB, 2.80 GiB |

A map gets at most 32 buckets. The second month uses them all, and at 32 and 64
threads its insert passed half its memory cap, 2 GiB under the default
`--max-memory-usage` of 4 GiB, where a month's GROUP BY spills to disk. It still
finished under the cap, with the same rows, but the spill didn't lower its peak:
a spill frees only the GROUP BY's memory, and it is the bucketed read that takes
the peak to more than twice the plain month's. The spill made it slower: at 64
threads it took about 26 s, where without one it took about 9 s. A larger
`--max-memory-usage` raises the point where it spills.

A month fails when it needs more memory than the cap or more time than
`--max-execution-time`, an hour by default, and its error says which to raise.
A swap, the default rebuild, then leaves the live table serving, so prefer it.
It drops its copy too; where that fails, it logs the drops to run, and until
they run, or a rerun drops the copy first, the copy's view goes on writing
every insert into `events` into it ([numeric-rollup.md](numeric-rollup.md),
section 6). A `--truncate` rebuild has emptied the table before its first
month, so the numeric rollup stays unfinished, with
`PUG_ROLLUP_30M_ENABLED` off on every server as `--truncate` requires, until a
rerun with `--truncate` and larger limits finishes. Use `--truncate` only where
that setting can stay off until then. Before a `--truncate` rebuild over
bucketed parts, size both limits:

- The cap at more than twice the largest month's peak memory on bucketed
  parts, so that no month spills. The peaks in the table above are the
  bench's: a month whose events carry more keys, or that sums into more
  groups, needs more. A build or rebuild leaves each month's peak in
  `system.query_log`, as the `memory_usage` of the month's INSERT into the
  rollup, the measure of the table above. Where it read plain parts, expect up
  to 2.5 times that peak from bucketed ones, as in the bench. The table's
  peaks were measured with `max_threads_min_free_memory_per_thread` off, so
  that every thread ran; by default ClickHouse starts fewer when memory is
  short.
- The time limit at least twice the longest month's time on plain parts. A
  build logs each month's time as it finishes it: "backfilled a month of the
  30-minute numeric rollup", with `took`. Buckets made the bench's months take
  1.5 to 1.6 times as long on 4 CPUs, up to 1.9 times in its runs at 32 and 64
  threads, and a spill longer still. Where the ClickHouse user's profile caps
  or fixes `max_execution_time` below that, have it raised first. Where it
  fixes it at 0, no limit, or at a fraction of a second, a month has no
  deadline of its own, and the connection's read timeout bounds it, 300
  seconds unless `CLICKHOUSE_URL` sets `read_timeout`: size that the same way
  ([numeric-rollup.md](numeric-rollup.md), section 3).

Merges and deletes, with each one's peak memory:

| Background work | Plain | Buckets |
|---|---|---|
| Merge of 6 inserted parts, 1.8M rows, as on a live table | 2.7 s, 109 MiB | 6.2 s, 304 MiB |
| `ALTER TABLE events DELETE` of one person, 5.9M-row part | 9.7 s, 250 MiB | 24.9 s, 580 MiB |
| Insert of 100,000 events | 0.5 s | 0.5 s (written plain) |
| Disk, three months | 1.44 GiB | 1.44 GiB (custom -6%, auto +15%) |

A month's `OPTIMIZE FINAL`, about 6M rows, by how many parts the month holds.
Merges were held, so each month kept the parts it was inserted as:

| A month of | Plain to plain | Plain to buckets | Buckets to buckets |
|---|---|---|---|
| 1 part | 8.1 s, 64 MiB | 19.5 s, 258 MiB | |
| 20 parts | 9.2 s, 254 MiB | 20.4 s, 450 MiB | |
| 60 parts | 9.0 s, 656 MiB | 19.7 s, 855 MiB | 26.0 s, 1.28 GiB |
| 4 parts of the same 6M rows | 32.6 s, 103 MiB | | 59.8 s, 359 MiB |

Peak memory grows with the number of parts merged at once, since a merge reads
every part's streams side by side, and a bucketed part has about ten times as
many. The runbook's case is the middle column: old months hold plain parts.

Erasure, retention and project purge all delete with `ALTER TABLE events
DELETE`, which rewrites every part that holds a matching row, so each takes
about 2.5x as long on bucketed parts. None of them waits: each queues its
deletes (`mutations_sync = 0`), and a later pass finds them done or still
running. So a slower delete times nothing out, it only takes more passes, and
a month's rewrite waits on a delete like on any other mutation. Before async
erasure, the compliance worker waited for its deletes, hence the order of
landing.

On 26.8 a bucketed map reads back in the order its keys were written. Every
bucketed month equalled its plain copy as stored, keys unsorted, whether it was
converted from plain parts, merged from bucketed ones or merged as on a live
table, and `=` on whole maps held on every row of a 1% sample. A Compact part
keeps the order too with `write_marks_for_substreams_in_compact_parts = 1`, the
default; set to 0, every row of the bench's Compact part came back reordered.
Parts written before the key-order fix keep bucket order, and a check that
compares maps from them must sort keys first (`mapSort`). Every whole-map read
in pug becomes a Go map, so nothing it serves depends on the order.

## Order of landing

Each step is an item on the pull request's checklist:

1. Async erasure (#291) merged and released. The compliance worker it
   replaced deleted synchronously under a 5-minute timeout, and a delete on a
   bucketed part takes about 2.5x as long, so erasure's pass runs before the
   runbook converts any month.
2. The test image and the dev compose file on 26.8, in their own pull
   request (#293), merged first, with the full test suite passing there.
3. The numeric rollup (#292) and its swap rebuild (#296), which this pull
   request is stacked on, merged first. #292 adds migrations 021 and 022, so
   this one is 023.
4. Every ClickHouse the release will run against upgraded to an accepted build,
   26.8 LTS recommended, before the release, and its version checked after.
5. The docs site's self-hosting requirements page lists the floor and
   recommends 26.8 LTS, in a companion pull request to the docs repository,
   merged when the release ships.
6. The release starts a new minor line, the next v0.N.0 after the last release,
   never a patch on an existing line (see Release). `pug migrate` applies the
   migration.
7. Existing months converted by the runbook below, newest first, while no delete
   is pending.

## Release

This change raises pug's minimum ClickHouse to the floor above. That breaks any
install on an older server, so the release that carries it starts a new minor
line: the next v0.N.0 after the last release, never a patch on an existing line.

- `release.yaml` tags each release `:X.Y.Z` and `:X.Y`, and a release that isn't
  a prerelease `:latest` too. A patch on an existing line, v0.N.x, would move
  `:0.N`, and every install that follows it, onto a release that needs a newer
  ClickHouse. As the first release of a new line, it leaves every existing
  `:X.Y` where it is.
- `:latest` moves with any release, so the release notes lead with the floor
  and the order: upgrade ClickHouse first, 26.8 LTS recommended, then upgrade
  pug as usual, `pug migrate` and then the new server and workers.
- An install below the floor that upgrades pug anyway is refused, with its
  ClickHouse untouched: `pug migrate` refuses before it applies any ClickHouse
  migration, and the new server and workers exit at startup, each naming the
  version, its line's floor and the fix. By then `pug migrate` has already
  migrated Postgres and NATS, which stay migrated, so the way forward is to
  upgrade ClickHouse and run `pug migrate` again. Don't count on the previous
  release running against them: that depends on the release's other
  migrations.

## Runbook: converting existing months

Run on the ClickHouse host, in `tmux` or `screen`, one month at a time, newest
first, since dashboards read recent windows most. Partition ids are
`toYYYYMM(occur_time)` in the server's timezone. Skip the current month: its
inserts always write plain parts, and its merges convert it. Once it ends,
convert whatever plain parts it still holds.

1. Check that nothing is pending on `events`. A delete and a month's rewrite on
   the same part wait for each other. An erasure's delete only waits its turn,
   but start a month only when this is 0:

   ```sql
   SELECT count() FROM system.mutations
   WHERE database = currentDatabase() AND table = 'events' AND NOT is_done;
   ```

2. List the months that still hold plain parts, with their size. The rewrite
   writes the new part before it drops the old ones, so the disk needs free
   space at least the month's size:

   ```sql
   SELECT partition, count() AS parts,
          countIf(has(substreams, 'custom_properties.buckets_info')) AS bucketed,
          formatReadableSize(sum(bytes_on_disk)) AS size
   FROM system.parts_columns
   WHERE database = currentDatabase() AND table = 'events' AND active
     AND column = 'custom_properties'
   GROUP BY partition ORDER BY partition DESC;

   SELECT formatReadableSize(free_space) FROM system.disks;
   ```

3. Rewrite the month, with a `receive_timeout` longer than the rewrite. With
   the default 300 seconds, a longer rewrite makes the client report "Timeout
   exceeded while receiving data from server" while the server carries on and
   finishes it (checked on 26.5 with a 3-second timeout):

   ```sh
   clickhouse-client --receive_timeout 86400 --database <db> \
     --query "OPTIMIZE TABLE events PARTITION <YYYYMM> FINAL
              SETTINGS optimize_skip_merged_partitions = 0"
   ```

   `optimize_skip_merged_partitions` is off by default. A profile that turns it
   on makes `FINAL` skip a month already merged into one part, without an
   error, so the month stays plain; the clause turns it off for this query
   only (checked on 26.5 and 26.8).

4. Rerun step 2, whatever the client printed: every part of the month shows as
   bucketed.

`FINAL` also folds duplicate deliveries that merges hadn't folded yet. The
month's raw totals drop to the true count, while the rollups keep their
over-count of redelivered events (the caveat of migration 006), so raw-served
and rollup-served tiles differ by the month's redelivery rate.

In the bench, rewriting a merged month of 5.9M rows into buckets took 19.5 s on
one core, about 3.3 microseconds a row, with a peak of 258 MiB.

To back out: `ALTER TABLE events RESET SETTING map_serialization_version,
map_serialization_version_for_zero_level_parts, map_buckets_strategy,
map_buckets_coefficient, map_buckets_min_avg_size`, or the migration's Down.
Merges then write plain parts. A converted month stays bucketed, and readable,
until step 3's `OPTIMIZE`, run after the reset, rewrites it plain.

Back out on a server at or above the floor. Neither way rewrites a part, and
neither makes a server below the floor usable: pug refuses one whether 023 is
applied or not; one without bucketed `Map` doesn't attach `events`, so the
reset can't run there; and one with it reads converted months with their keys
reordered (see Version floor). Going back a release line failed even after the
reset and a remerge, from 26.5 to 26.2. From below the floor, the way back is
up, to a server at or above it.

### Dry run, before the first month

Optional. It rewrites a copy of one month and compares it with the original,
without touching `events`. `ATTACH PARTITION ... FROM` copies by hard links, so
only the rewritten part takes disk, about the month's size. Pick a month whose
parts are all plain, with `bucketed` at 0 in step 2's list above: the copy
keeps the parts as they are and the reset rewrites none, so a month that merges
have already bucketed, even in part, would compare buckets with buckets. Run
the `OPTIMIZE` with the `receive_timeout` of step 3 above. Its `SETTINGS`
clause matters here too: a skipped rewrite would compare two plain copies and
return 1.

The copy holds the month's events where erasure, project deletion and
retention don't reach. A request that completed while it existed would leave
its rows in `map_buckets_check`, though pug reported it done, and a retention
pass would leave the rows it deleted from `events`. Only the passes of
`pug cron erasure` and `pug cron purge` complete a request, and only those of
`pug cron retention` delete rows past an org's retention, so hold all three
for the whole sitting. Hold the deployment's ClickHouse backups too: a backup
taken while the copy exists keeps it for as long as the backup lives. The hold
has to be the sitting's own. Suspending what is suspended already changes
nothing, so a sitting that started during another would share its hold, and the
other's step 6 would resume the passes and the backups while this sitting's copy
exists. So a sitting starts by creating the database `map_buckets_hold`, which
only one `CREATE` can make, and drops it last, after it has resumed what it
held: while it exists, no other sitting can start. Everything a sitting makes
carries its name, the `<who>, <when>` of its hold, so that it undoes only its
own: the hold and the copy in their comments, and each schedule it suspends in a
mark on it. Suspending doesn't stop a run by hand, so from step 1 to step 6 and
through the recovery below, even while a restore has taken `map_buckets_hold`
away, nobody takes a backup or runs `pug cron erasure`, `pug cron purge` or
`pug cron retention` by hand. One operator runs a sitting, from step 1 to
step 6.

1. Take the hold, with your name and the time as its comment. If the `CREATE`
   fails because the database exists, don't go on, and leave it alone: its
   comment, in `system.databases`, says who took it and when. A sitting still
   running drops it at its step 6: start again after that. One that stopped part
   way left it, or a restore brought it back: whoever ran the sitting or the
   restore finishes it with the recovery below.

   ```sql
   CREATE DATABASE map_buckets_hold COMMENT '<who>, <when>';
   ```

   Then check that none of these is suspended already: the three CronJobs, or
   whatever else schedules the passes, and whatever schedules the backups. One
   that is belongs to whoever's mark it carries, or to an operator, such as one
   who keeps erasure's deletes off a table: wait until they have resumed it.
   Then suspend them all, each in the same change as a mark with the sitting's
   name, such as an annotation on a CronJob or a note beside whatever else
   schedules it. Suspending stops new runs only, so wait until a pass or a
   backup already running has ended: an erasure or purge pass stops at its
   3-minute timeout at the latest, a retention pass at its 30-minute one.

2. Check with this Postgres query that no request or deletion is open: it
   returns 0. The held passes won't complete one that is, so if it doesn't, end
   the sitting as step 6 does, and start again once the passes have.

   ```sql
   SELECT (SELECT count(*) FROM compliance_requests
           WHERE kind = 'erase' AND status IN ('pending', 'processing'))
        + (SELECT count(*) FROM project_deletions WHERE status <> 'done');
   ```

   Then wait until step 1's query in the runbook above returns 0. The copy
   keeps the rows that a delete still running on `events` goes on to remove
   (checked on 26.8), and the Postgres query doesn't see retention's deletes.

3. In ClickHouse, copy the month, under the sitting's name, and check the copy.
   Every drop of the copy sends `max_table_size_to_drop = 0`, since ClickHouse
   refuses to drop a table past that setting, 50 GB unless the server sets it,
   and each of the copy's tables is about the month's size: run the sitting as a
   user whose profile allows that value. The check returns 1 when the copy has
   parts and none is bucketed. Go on to step 4 only at 1: at 0 the month holds
   buckets already, such as from a merge since it was listed, so drop the copy
   as after a sitting that stopped part way, below, and start this step again
   with another month.

   ```sql
   CREATE DATABASE map_buckets_check COMMENT '<who>, <when>';
   CREATE TABLE map_buckets_check.plain AS events;
   ALTER TABLE map_buckets_check.plain RESET SETTING map_serialization_version,
       map_serialization_version_for_zero_level_parts, map_buckets_strategy,
       map_buckets_coefficient, map_buckets_min_avg_size;
   CREATE TABLE map_buckets_check.bucketed AS events;
   ALTER TABLE map_buckets_check.plain ATTACH PARTITION <YYYYMM> FROM events;

   SELECT count() > 0
          AND countIf(has(substreams, 'custom_properties.buckets_info')) = 0
   FROM system.parts_columns
   WHERE database = 'map_buckets_check' AND table = 'plain' AND active
     AND column = 'custom_properties';
   ```

4. Rewrite the copy, check it, compare, and drop the database with `SYNC`,
   which waits until its data is deleted. `optimize_throw_if_noop` makes the
   `OPTIMIZE` fail where it would otherwise skip the rewrite without an error:
   on a month with no parts, such as a mistyped one, or when a merge already
   running on the copy holds its parts past the 120 seconds `OPTIMIZE FINAL`
   waits for one (`lock_acquire_timeout_for_background_operations`). The check
   returns 1 when the rewritten copy has parts and every one is bucketed, and 0
   while a rewrite whose client stopped waiting still runs: compare only once
   it returns 1. The comparison returns 1 when every row matches, keys in the
   order written:

   ```sql
   ALTER TABLE map_buckets_check.bucketed
       ATTACH PARTITION <YYYYMM> FROM map_buckets_check.plain;
   OPTIMIZE TABLE map_buckets_check.bucketed PARTITION <YYYYMM> FINAL
       SETTINGS optimize_skip_merged_partitions = 0,
                optimize_throw_if_noop = 1;

   SELECT count() > 0
          AND countIf(has(substreams, 'custom_properties.buckets_info'))
              = count()
   FROM system.parts_columns
   WHERE database = 'map_buckets_check' AND table = 'bucketed' AND active
     AND column = 'custom_properties';

   SELECT
       (SELECT (count(), sum(sipHash64(toString(tuple(event_id, insert_time,
            auto_properties, custom_properties)))))
        FROM map_buckets_check.plain FINAL)
     = (SELECT (count(), sum(sipHash64(toString(tuple(event_id, insert_time,
            auto_properties, custom_properties)))))
        FROM map_buckets_check.bucketed);

   DROP DATABASE map_buckets_check SYNC SETTINGS max_table_size_to_drop = 0;
   ```

5. Check that the copy is gone, which returns 0. A drop without `SYNC` takes
   the database out of `system.databases` at once, but leaves its tables in
   `system.dropped_tables`, their data on disk, until ClickHouse deletes them
   8 minutes later by default (`database_atomic_delay_before_drop_table_sec`).
   If it doesn't return 0, wait and run it again:

   ```sql
   SELECT (SELECT count() FROM system.databases
           WHERE name = 'map_buckets_check')
        + (SELECT count() FROM system.dropped_tables
           WHERE database = 'map_buckets_check');
   ```

6. Resume each schedule that carries the sitting's name, taking the mark off in
   the same change, and only then drop the hold, if it carries it:

   ```sql
   DROP DATABASE map_buckets_hold;
   ```

The hold delays requests and deletions made during the sitting, retention's
deletes and any backup due, until step 6. If the sitting runs past an hour, a
server that starts during it can log that erasure requests have been pending
for over an hour: one made since the hold began is waiting, which is expected.
Keep the run to one sitting. After a sitting that stopped part way, at an error
or an interruption, whoever ran it, or whoever they hand it over to, undoes what
carries its name. Read the comments, and the marks on the schedules:

```sql
SELECT name, comment FROM system.databases
WHERE name IN ('map_buckets_hold', 'map_buckets_check');
```

If the copy carries the sitting's name, drop it with the statement below. Unless
it carries another name, wait until step 5's check returns 0, even if no copy
was listed: a drop cut short can leave its data on disk. Then resume each
schedule that carries the sitting's name, taking the mark off in the same
change, and drop the hold if it carries it. What carries another name is another
sitting's: leave it.

```sql
DROP DATABASE IF EXISTS map_buckets_check SYNC
    SETTINGS max_table_size_to_drop = 0;
```

A backup that ran despite the hold keeps the copy, so leave `map_buckets_check`
and `map_buckets_hold` out of any restore. One that can't leave them out, such
as one of a whole disk, may bring both back. Before such a restore, take the
hold and suspend as in step 1, or only suspend if the server is down, so that no
sitting runs and the passes and backups have ended. After it, count a copy or a
hold whose comment is from before the restore as the restore's own, since the
restore brought it back. Then undo what is its own as above, in that order: the
copy goes before any schedule resumes.

## Tests

- The migration (`TestIntegration_Migration023`): Down to the migration before
  it removes the settings and Up adds them; with its version check refusing,
  Up changes nothing; parts written before it stay plain and readable; after
  `OPTIMIZE FINAL` every part is bucketed and its rows equal the plain rows,
  keys in the order written; after Down and another merge every part is plain
  again, with the same rows.
- Reads over bucketed parts (`TestIntegrationBucketedMaps`). Inserts stay plain
  and tests insert small batches, so no test would otherwise read a bucketed
  part. One integration test inserts maps holding all five Variant types, an
  empty map and a map of 40 keys, forces `OPTIMIZE FINAL`, asserts the parts
  are bucketed, and checks against the same data read before the merge: a
  one-key insight, an explorer page, the activity feed, an erasure delete, and
  whole maps compared as in the migration test. On 26.5.1.882, with the version
  check stubbed out, it fails at the whole-maps read after the merge, and only
  there.
- Where the refusals run, in CI:
  `TestIntegrationConnectionRefusesBelowTheFloor` raises the test server's
  line floor above it and checks that opening a connection refuses it,
  `TestIntegration_UpRefusesBeforeApplyingAnything` checks that the ClickHouse
  migration runner refuses before applying anything, on an empty database and
  on one with nothing pending, when its check refuses, and
  `TestRunChecksClickHouseBeforeTheReset` checks that `pug seed` opens
  ClickHouse before its reset drops Postgres.
- Both refusals against a real server below the floor (`TestOldServerRefused`):
  it starts 26.5.1.882 and checks that opening a connection fails and that the
  ClickHouse migration runner applies nothing. It starts a server of its own,
  so it runs only with `-old-server`, which CI never passes.
- The version check (`TestCheckVersion`): on each line, the build just below
  the floor fails and the floor passes (26.3.18.31 and 26.3.18.32, 26.5.7.63
  and 26.5.7.64, 26.6.3.61 and 26.6.3.62, 26.7.4.57 and 26.7.4.58); 26.4.5.143
  fails; 26.8.1.2041, 26.10.1.1 and 27.1.1.1 pass, compared as numbers, not
  text; 26.5.1.882, 26.3.1.896 and 25.12.3.1 fail. A vendor suffix parses; an
  empty or garbled string, or a negative field, is unparseable. The error names
  the line's floor.
- The test harness replays `create_table_query`, so every test database
  carries the settings; `TestReplayedEventsTableHasMapBuckets` asserts it on
  one.

## Decided in the build

- The version check is `CheckVersion` in `internal/deps/clickhouse/version.go`,
  which `createConnection`, the migration runner's `Up`, migration 023,
  rebuild-rollup and the rollups job call. Its error reads, for example,
  "ClickHouse 26.5.1.882 is too old for this release of pug: on the 26.5 line it
  needs 26.5.7.64 or later. Upgrade ClickHouse, 26.8 LTS recommended, then run
  pug again". A server before 26.3 is told 26.3.18.32, and a 26.4 server that no
  26.4 release has the fixes.
- The forced-merge test lives in `internal/core/clickhouse` and reads through
  the events reader and the insights executor. Merges are held until its first
  reads are done, so those reads are over the parts as inserted, and each
  insight read sets its own `query_cache_tag`, since the insight asks for the
  query cache.
- `docs/architecture/clickhouse.md` states the floor under "Version
  requirement", and its events table section points here.
