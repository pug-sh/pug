# Clearing erased people from the 30-minute rollups

Design for a scheduled rebuild that takes erased people's contributions out of
`dashboard_numeric_rollup_30m` and `dashboard_event_rollup_30m`.

## Why

Erasure ([erasure.md](erasure.md)) deletes a person's events, profile and
activity states, and completes a request once those rows are gone. It leaves the
rollups alone. They have no per-person key, and an AggregatingMergeTree can't take
one person's share back out: a `min` or `max` can't be undone, and a `uniq` state
can't drop an id. So after a request completes, the 30-minute rollups still hold
the person (erasure.md, "What erasure leaves"):

- `dashboard_numeric_rollup_30m` keeps exact values. `value_min` and `value_max`
  keep the extremes the person's events set, and a bucket holding one event keeps
  that event's value as its sum, minimum and maximum. SUM, AVG, MIN and MAX tiles
  read them.
- `dashboard_event_rollup_30m` keeps each dimension's value as it was sent, such
  as a pathname, a city or a campaign tag, with its count. Its `uniq_state` keeps
  a hash of each `distinct_id`, or past 65,536 ids a sample of them. Top K and
  breakdown tiles show the values. With direct ClickHouse access, a state can be
  tested for an id.

Only a rebuild from `events` takes them out. Today that is an operator's
`pug clickhouse rebuild-rollup`, which nothing schedules. This design schedules
it: a cron job rebuilds both 30-minute rollups when an erasure is waiting, once
30 days have passed since a run last cleared any, and records on each request
when its values left them.

A request is **waiting** when it is a completed erasure that no rebuild has
cleared yet, whether or not it found events (section 2 says why).

## Goals

- A waiting request leaves both 30-minute rollups within the interval after it
  completes, plus the rebuild's own time and a day for each failed run. The
  interval is a setting, 30 days by default.
- Each request records when: `compliance_requests.rollups_cleared_at`.
- A request is marked only by a rebuild that could not have copied its erased
  rows (section 4).
- One rebuild path: the job calls `Rollup.Rebuild`, the swap `rebuild-rollup`
  runs (numeric-rollup.md, section 6).
- A run with nothing to do reads Postgres and nothing else.

## Non-goals

- `dashboard_event_rollup_daily`. It keeps the same kind of values and the same
  `uniq_state` hashes, and it serves top K and breakdown tiles while
  `PUG_ROLLUP_30M_ENABLED` is off, the default. It has no rebuild to call
  (Later).
- Clearing within a day by default. A deployment can shorten the interval.
- Changing reads. No tile leaves a rollup because a request is waiting.
- Changing erasure's pass. It completes requests as it does now.
- Rebuilding part of a table (Approaches).
- An API field. `GetDeletionRequest` doesn't return `rollups_cleared_at` (Later).
- Late writes. Events that arrive after a request's cut survive erasure by
  design (erasure.md), and a rebuilt rollup counts them like any others.

## Anti-goals

- A rebuild that brings back what retention or purge deleted. `Rebuild` owns
  that (numeric-rollup.md, section 6); the job adds no swap logic of its own.
- A request marked while the copy that went live could still hold its rows.
- A rebuild when nothing is waiting, or a second one inside the interval after a
  run that cleared requests (section 6).
- A failure that goes quiet. A request that has waited past the interval and two
  days fails every run that takes the job's lock until it is cleared.

## Approaches

1. **Rebuild whole tables through `Rollup.Rebuild` on a schedule. Chosen.** A
   cron job lists the waiting requests and, once an interval has passed since a
   run last cleared any, rebuilds each 30-minute rollup with the swap that
   already exists, then marks the requests it listed. The swap already keeps
   retention's and purge's deletes, so nothing about deletes is new here.
2. **Rebuild only the months the waiting people's events fell in.** It costs
   the touched months' share of a full rebuild (section 6). ClickHouse has no way
   to replace one month of a table that views keep writing without losing or
   doubling some inserts, so it would need a swap of its own beside `Rebuild`'s,
   which `Rebuild`'s handling of deletes doesn't cover. And a person who used a
   product over many months touched most of them, so it would save little.
3. **Read raw events for a project with a waiting request.** Its tiles would be
   exact at once, but slower, and every rollup read would first look for waiting
   requests. A bounded wait was preferred to changing reads.

Ruled out:

- **A daily rebuild.** It bounds the wait at about a day, at the cost of a
  rebuild on every day an erasure completes. A bound of 30 days was chosen
  instead; the interval setting still allows a day.
- **A "cleared through" time per rollup instead of a mark per request.**
  `completed_at` is `now()` in the transaction that completes the request
  (`schema/postgres/queries/write/erasure.sql`), which is when that transaction
  started, not when it committed. A request can commit after a run read the time
  it covers and still carry an earlier `completed_at`, and the next run would
  skip it. Marking exactly the requests a run listed leaves no such gap, and keeps
  a record per request.

## 1. The job

- `pug cron rollups`: one pass, then it exits, like the other cron jobs.
  `cmd/cron/rollups` builds image `cron-rollups`; `internal/app/cron/rollups`
  holds `Run`. Deployed as a daily CronJob (section 9).
- It runs under its own advisory lock, `cron.LockRollups` (`cron.JobRollups`,
  named `rollups`). A pass that finds it held exits 0, as the other jobs do.
- Settings, read with envconfig:
  - `PUG_ROLLUPS_INTERVAL`, default `720h`: the least time between the
    listings of two runs that clear anything, less the tolerance (section 2).
  - `PUG_ROLLUPS_PASS_TIMEOUT`, default `4h`: the pass's own bound.
  - `PUG_ROLLUPS_MAX_MEMORY_USAGE` and `PUG_ROLLUPS_MAX_EXECUTION_TIME`: the
    per-month caps `rebuild-rollup` takes as flags. Unset keeps `Rebuild`'s
    defaults, 4 GiB and an hour.
- It needs the Postgres writer pool, which it reads through too, so the
  listing's `now()` is the clock `completed_at` came from, and a ClickHouse
  handle opened with `chdep.OpenDB`, as `rebuild-rollup` opens one. `Rebuild`
  refuses one that isn't on the native port. `OpenDB` skips
  `createConnection`'s version check, so the job runs it before its pass, as
  `rebuild-rollup` does: a ClickHouse below pug's floor
  ([`map-buckets.md`](map-buckets.md), "Version floor") fails the run before it
  drops, rebuilds or marks anything. The version is read without the pass's
  deadline, which clickhouse-go would send on as `max_execution_time`
  (section 3).
- Every run first drops what a rebuild left of its copy, whether a request
  waits or not (section 3, **Left copies**).
- `PUG_ROLLUP_30M_ENABLED` doesn't gate it. Both tables' views write on every
  install, setting on or off (numeric-rollup.md, section 9, and utc-rollup.md),
  so both tables hold erased values either way, and turning the setting on would
  serve them.
- Nothing else schedules it. Without it, erased values stay in the 30-minute
  rollups until an operator rebuilds them.

## 2. Deciding

Reads from Postgres, nothing from ClickHouse:

- the waiting requests' ids and `completed_at`, oldest first, with Postgres's
  `now()`: the listing time;
- `last`: the listing time of the last run that cleared anything, from
  `cron_state` (task `rebuild` under the job's name), or none if none has.

Then:

- nothing waiting: exit 0;
- now is before `last` plus the interval, less a tolerance of an hour: log when
  the next rebuild may run, check for an overdue request, and exit;
- otherwise, no `last` included, rebuild (section 3).

`last` is when a run listed, not when its rebuilds finished. A daily run at
03:00 whose rebuilds end at 05:00 stamps 03:00, so the 03:00 run 30 days later
is due, not the one a day after it. The tolerance covers a CronJob that starts a
few minutes early. Every time the job compares comes from Postgres's clock, the
one `completed_at` comes from.

`last` isn't `max(rollups_cleared_at)`. Purging a project deletes its row and,
through the foreign key, its requests, so the newest marks could vanish and the
job would rebuild early. `cron_state` is also where the other jobs keep a
cadence.

On an install with erasures from before the job existed, the first run finds
them waiting and no `last`, so it rebuilds at once.

A request with `events_affected = 0` waits too. The count is read at the freeze,
but the delete removes whatever the frozen ids match when its mutation is
created: an event that arrives in between is deleted from `events` and stays in
both rollups. A retention pass that cut the person's last raw month but skipped
a rollup with a delete unfinished leaves the same gap, until its next pass cuts
the rollup too. The count can't show that the rollups hold nothing of the
person's, so the job doesn't read it.

**Overdue.** A request still waiting at the end of a pass, whose
`completed_at` is older than the interval plus two days. The pass logs it with
`ErrorContext` and `RecordError` and exits non-zero, whatever else it did, until
a rebuild clears it. One failed run can't make a request overdue: the next
day's run clears it within the interval plus a day and the rebuild, which ends
inside its pass timeout. Two failed runs in a row can. The check is for what
fails without failing a run: a build lock that stays held (`ErrBuildRunning`
exits 0), or a stamp or an interval that keeps the job from rebuilding. A
failed rebuild exits non-zero on its own. A schedule that stopped running the
job goes unnoticed (Later).

The decision reads Postgres only. A ClickHouse read added to it later must send
the overflow modes as `throw`, so that a profile that cuts reads short can't make
the job skip a rebuild it owes.

## 3. Rebuilding

- The numeric rollup first, then the 30-minute event rollup, one after the other.
  Two rebuilds at once would put both copies' views on every insert.
- Each is `Rebuild(ctx, db, opts)` on `rollup30m.Numeric`, then on
  `rollup30m.Events`, under the pass's context. `Rebuild` drops the context's
  deadline and keeps its cancellation (numeric-rollup.md, section 3), so the
  pass timeout stops a rebuild without reaching any statement as
  `max_execution_time`.

Checked in this order, with `errors.Is`:

| `Rebuild` returns | The copy is live | The job |
|---|---|---|
| nil | yes | goes on to the next rollup |
| an error wrapping `ErrSwapped` | yes, but the catch-up or the old table's drop stopped | counts the rollup as rebuilt and exits non-zero at the end, without logging it again: `Rebuild` has. After the numeric rollup it goes on only while the pass's context is live. After the event rollup it marks even when the pass timed out, on a context detached from the pass and bounded by 30 seconds, since both swaps happened |
| `ErrBuildRunning` | no | stops; logs at WARN; exits 0 unless a request is overdue |
| a refusal: `ErrNotBuilt`, `ErrNoRoom`, `ErrNotAtomic`, `ErrNoModifyQuery`, `ErrColumnsDiffer` | no | stops; exits non-zero, since each needs an operator (an unfinished build, for one, needs `rebuild-rollup --truncate`) |
| anything else | no | stops; exits non-zero |

- **Marking.** Once both rollups have returned nil or `ErrSwapped`, one statement
  sets `rollups_cleared_at = now()` on exactly the requests section 2 listed,
  then the job stamps `last` with the listing time. A request that completed
  after the listing stays waiting, even if this rebuild covered it.
- A pass whose rebuilds went live but whose marking failed exits non-zero.
  Nothing moved, so the next run lists the same requests and rebuilds again. A
  stamp that fails after the marking exits non-zero too; at worst it lets the
  next rebuild come early.
- A pass that stops after the first rollup went live marks nothing, and the next
  run rebuilds both again. A rebuild that stops is rare enough that keeping
  progress per rollup isn't worth a second column. While the event rollup keeps
  refusing, though, each run rebuilds the numeric rollup again before the
  refusal, repeating that rebuild's cost every day and exiting non-zero, until
  an operator clears the cause.
- **Left copies.** A rebuild leaves its copy, or once it swapped, the old table
  under the copy's name, where its own drop failed or ran without the lock, or
  its process was killed. The old table keeps the values the rebuild cleared,
  and a purge waits on a copy that holds a deleted project's rows
  ([`project-deletion.md`](project-deletion.md)). So every run starts with
  `DropLeftCopy` on each rollup, whatever waits:
  - Where neither the copy nor its view is in `system.tables`, it changes
    nothing.
  - Otherwise it takes the rollup's lock and drops them as `Rebuild`'s step 2
    does: the view first, since a view whose target is gone fails every insert
    into `events`, then the table with `SYNC`, so its parts leave the disk at
    once.
  - While another build holds the lock it leaves them, since they may be that
    build's, and the job logs the copy at WARN. A lock a killed run left shows
    there every day.
  - A drop that fails is logged and fails the run, every run until the copy is
    gone.
  - All of it, the read of `system.tables` included, runs under the pass's
    context with its deadline hidden, as a rebuild does: clickhouse-go sends a
    deadline on as `max_execution_time`, which a profile that caps or fixes it
    refuses.

  Marking doesn't wait for it: `rollups_cleared_at` says the live tables lost
  the request's values, and the old table goes at the next run.

## 4. Why a marked request's values are gone

- A request reaches `completed` only once each table showed its deletes done, or
  held none of its rows at its cut (erasure.md). When section 2 lists it,
  `events` holds none of its erased rows.
- `Rebuild` starts after the listing. Its backfill reads `events` only after the
  cutover and its settle, at least 2.5 minutes after it starts, so it can't copy
  those rows. It also reads each month with `apply_mutations_on_fly = 1`
  (numeric-rollup.md, section 6), so a delete still running when a month is
  read doesn't reach the copy either.
- The copy's view writes only events inserted after the cutover, so none of the
  request's erased rows. Late writes after its cut count, as everywhere else.
- After the swap the live tables are the copies. Both rollups hold nothing of the
  listed requests' erased events. The old tables are dropped by `Rebuild`, or by
  the next run if that drop failed (section 3, **Left copies**), and nothing
  reads them meanwhile. So `rollups_cleared_at` certifies the live tables, not
  the old ones' disk.

## 5. Schema

A Postgres migration, numbered when the branch is cut from main's next free
number, and renumbered if another lands first:

```sql
alter table compliance_requests add column rollups_cleared_at timestamptz;

alter table compliance_requests add constraint compliance_requests_rollups_cleared_check
  check (rollups_cleared_at is null or (kind = 'erase' and status = 'completed'));

create index compliance_requests_rollups_waiting on compliance_requests (completed_at)
  where kind = 'erase' and status = 'completed' and rollups_cleared_at is null;
```

The column's comment says when it is set: once a rebuild that started after the
request completed made both 30-minute rollups live without its erased events.
It stays null while the request waits, and for every request that never needs
it: an export or a failed erasure.

Queries:

- read: the waiting requests' `id` and `completed_at`, oldest first, with
  `now()`;
- write: set `rollups_cleared_at = now()` where `id = any(@ids)` and
  `rollups_cleared_at is null`.

`last` uses the existing `cron_state` queries through `cron.State`.

## 6. Cost

Most runs read Postgres, and `system.tables` for a copy a rebuild left, then
exit. A run that rebuilds costs this:

- **Per month of history,** each rollup's backfill reads that month's events
  once, one statement per month:
  - numeric, from map-buckets.md's bench ("What changes for reads, merges and
    deletes"), one month's insert on 4 CPUs: 2.9 s and 10.9 CPU-seconds for 5.9
    million events of about 10 keys in bucketed parts, 1.8 s in plain ones; 6.1
    s for 2 million events of about 40 keys in 32 buckets, with a peak of 2.80
    GiB at 64 threads;
  - event: about 18 s and 35 CPU-seconds for a month of 2.0 million events of
    demo data, with a peak of 3.77 GiB, at 18 threads on a 16-core machine.
    With its GROUP BY spilling at 1 GiB, the same month took 19 s and 45
    CPU-seconds, with a peak of 1.34 GiB. The backfill spills at half its
    memory cap (utc-rollup.md, section 4). Demo data held 2.8 distinct keys per
    event, and before spilling, memory followed the keys (about 0.7 KB each),
    not the threads.

  Time grows with the months a table holds. Memory doesn't, since each month is
  its own statement.
- **Per rebuild:** the cutover and its settle, about 2.5 minutes. In a bad case,
  `Rebuild`'s waits on pending deletes add up to about 30 minutes.
- **Inserts while a copy fills.** The copy's view runs on every insert beside
  the live one. In numeric-rollup.md's insert bench (section 4), a million
  events cost 3.9 CPU-seconds in `events`, plus 1.0 in the numeric view and 8.7
  in the 30-minute event view: 13.6 in all. A copy's view adds as much again as
  its live view, so inserts cost about 7% more CPU while the numeric copy fills,
  and up to about 64% more while the event copy does. That bench's batches each
  spanned eight days. A live batch covers minutes, and the event view writes far
  fewer rows for it.
- **Disk:** `Rebuild` refuses up front unless the disk has twice the table's
  size free (`ErrNoRoom`), which fails the run.
- **How often:** only while a request waits, and at most once per interval after
  a run that cleared requests and stamped `last`. A run that stops before the
  stamp, as when the event rebuild refuses for disk space (`ErrNoRoom`), leaves
  `last` as it was, so each later daily run starts over with the numeric rebuild
  until one clears the requests (section 3). Rebuilding only the touched months
  would cost their share of the per-month figures instead (Approaches, 2).

## 7. What it leaves

- **Up to the interval, plus the rebuild's own time and a day for each failed
  run.** A request completed just after a listing waits for the next one.
- **The daily rollup** keeps erased people's values and `uniq_state` hashes
  (Non-goals).
- **`Rebuild`'s residuals** (numeric-rollup.md, section 7, "During a rebuild")
  apply to every rebuild. This job makes a rebuild happen up to once per
  interval while requests wait, or daily while its runs keep stopping before
  they clear them (section 6), where before one happened only when an operator
  ran it:
  - a rollup cut that retention made on a pass that skipped a busy `events`
    comes back until retention's next pass, while `events` still holds the rows;
  - a query change together with a cut inside one rebuild, or a late event that
    reached the copy before the live table at the floor read, can lose a
    project's rows from the cut to the start of its new floor's month, until the
    next rebuild;
  - a late event older than a cut, arriving during a rebuild that overlaps the
    cut, can bring rows back until retention's next pass;
  - a catch-up that stops leaves deletes from the floor read to its end until a
    rerun swaps in a copy without them, or purge's open deletion or retention's
    next pass deletes them again, which retention's does only for an org whose
    retention length hasn't grown. `Rebuild` logs that a rerun deletes them all;
    this job counts the stopped rebuild as done, so it reruns on its own an
    interval later at the soonest, and only while a request waits.
- **The insert race at the swap.** An insert that looks up its two views'
  targets on either side of the EXCHANGE counts 0 or 2 times in the new table
  until the next rebuild. This job brings it up to once per interval per rollup,
  or once a day while its runs keep stopping before they clear the requests
  (section 6).
  [`numeric-rollup.md`](numeric-rollup.md), section 7, gives the odds of a
  rebuild meeting it.
- **A manual `rebuild-rollup`** clears values too, but marks nothing, so the job
  may rebuild again for requests it already covered.
- **An old table whose drop failed** after the swap keeps erased values on disk,
  read by nothing, until the next run drops it: a day, or longer while another
  build holds the lock, or while the drop fails, which fails each run.

## 8. What it relies on in `Rebuild`

As numeric-rollup.md, sections 3, 6 and 7, and utc-rollup.md, sections 4 and 6,
describe it:

- `ErrSwapped`, wrapped into every error once the EXCHANGE is known to have run,
  and logged and recorded by `Rebuild`;
- no caller deadline reaching a statement;
- a failing delete refused at once, and a stuck one stopped at its bound;
- a backfill that reads with `apply_mutations_on_fly = 1` and spills its GROUP BY
  at half the run's `max_memory_usage`;
- the floor delta at publication and in the catch-up, which keeps retention's
  and purge's deletes.

Once the pass timeout passes after the event rollup's swap, three steps run
detached, one after another, each for up to 30 seconds: `Rebuild`'s drop of the
table it left (`dropLeftCopy`), the release of its lock, and the job's marking.
So the CronJob's deadline needs the pass timeout plus 90 seconds, and the pod's
start and stop on top: the pass timeout plus 5 minutes leaves room for both.

## 9. Deploy

- A daily CronJob, at an hour when retention doesn't run, since `Rebuild` waits
  on the live table's pending deletes before the swap.
- `concurrencyPolicy: Forbid`. `backoffLimit: 0`, since the next day's run is
  the retry. `activeDeadlineSeconds` at least the pass timeout plus 5 minutes:
  14700 with the default 4 hours (section 8).
- `CLICKHOUSE_URL` as `rebuild-rollup`'s help describes it: the native port,
  and a `read_timeout` past a month's INSERT where the ClickHouse profile
  doesn't let the user set `max_execution_time`.
- Exit codes:
  - 0: the job's lock held by another pass, which leaves every check to that
    pass (section 1); nothing waiting; inside the interval; a build's lock
    held; or both rollups rebuilt and the requests marked. Each but the first
    holds only while no request is overdue and no left copy failed to drop.
  - non-zero: a setup failure (a ClickHouse below pug's floor is one), a left
    copy that failed to drop, a rebuild that failed or ended in `ErrSwapped`, a
    marking that failed, or an overdue request at the end of the pass.
- **Stopping the job, and going back.** To stop it, suspend its CronJob:
  erasures go on, and their values stay in the rollups until it runs again.
  Going back a release needs no schema rollback. Leave migration 036 applied,
  since an older release never names `rollups_cleared_at`, and the check allows
  the null its new requests keep. Undo 036 only once no process of this release
  runs, since its queries for erasure requests name the column. Undoing it
  (`pug postgres migrate --direction down --num 1` while it is the newest;
  without `--num`, every migration) drops the record of when each request's
  values left the rollups. To keep that record, copy it out first, and write it
  back once 036 is applied again, before the job runs:

  ```sql
  -- Before undoing 036.
  create table rollups_cleared_saved as
    select id, rollups_cleared_at from compliance_requests
    where rollups_cleared_at is not null;

  -- After applying it again.
  update compliance_requests r
    set rollups_cleared_at = s.rollups_cleared_at
    from rollups_cleared_saved s where s.id = r.id;
  drop table rollups_cleared_saved;
  ```

  Without that, every completed erasure waits again, while `last` stays in
  `cron_state`. The next rebuild comes only an interval after `last`, rebuilds
  rollups that no longer hold their values, and marks them with its own time.
  Until then, every run fails while one of them completed more than the interval
  and two days ago (section 2, **Overdue**).

## 10. Tests

Integration tests on the Postgres and ClickHouse containers, with real
`Rebuild` calls except where a case needs an outcome a seam stands in for
(`ErrSwapped`, `ErrBuildRunning`, a failure):

- Nothing waiting: no rebuild, exit 0.
- A ClickHouse the version check refuses fails the run with the check's error,
  and its pass never starts: a waiting request stays unmarked, nothing is
  stamped, and a left copy stays. The read of the version sends no
  `max_execution_time`.
- A swap whose own cleanup ran without the lock leaves the old table, holding a
  row the rebuild left out, and the copy's view: `DropLeftCopy` leaves both
  while another run holds the lock, then drops them with `SYNC`, inserts go on,
  and with nothing left it takes no lock. The job drops both rollups' copies
  before any rebuild, whatever waits; a drop that fails fails the run while the
  other rollup's copy still goes; `ErrBuildRunning` leaves the copy and exits 0.
  Under a pass's deadline, none of `DropLeftCopy`'s statements sends
  `max_execution_time`.
- One waiting request whose person set a property's MIN and MAX, a one-off
  pathname, and an id in `uniq_state`: after the run, both rollups have lost
  each of them, and the request is marked. For the id: merging it into the
  state changed nothing before the run, and changes the count after it.
- Inside the interval: no rebuild, and the date of the next one logged.
- A daily schedule rebuilds on day 30, not 31: a run whose rebuilds took hours
  stamps its listing time, and the run 30 days later, starting minutes earlier
  in the day, is due.
- A request completed after the listing: not marked. The next run that may
  rebuild does so for it.
- `ErrSwapped` from the numeric rollup with the context live: the event rollup is
  rebuilt, the requests marked, and the pass exits non-zero. With the context
  cancelled: nothing marked, non-zero.
- `ErrSwapped` from the event rollup after the pass timed out: the requests are
  marked, and the pass exits non-zero.
- `ErrBuildRunning`: nothing marked, exit 0. With an overdue request: non-zero.
- A refusal (`ErrNotBuilt`, on a rollup whose view was never renamed): nothing
  marked, non-zero.
- A failure before the swap: nothing marked, non-zero, both live tables as they
  were.
- A purged project's requests deleted after a rebuild: the next run still
  waits out the interval.
- Overdue: non-zero even when nothing else failed.
- A marking that fails: non-zero, and the next run rebuilds again.

Unit tests: the decision (waiting, `last`, interval, now) and the outcome table,
table-driven.

Mutation checks: drop the interval rule, mark every waiting request instead of
the listed ones, and drop the overdue check. Each must fail a test.

The cron package's own checks cover `LockRollups` in `allLockKeys`.

## 11. Docs and wiring

- erasure.md, "What erasure leaves": the job clears both 30-minute rollups
  within the interval and sets `rollups_cleared_at`; the daily rollup stays as
  described.
- numeric-rollup.md, section 7, and utc-rollup.md's text on erasure: point here.
- CLAUDE.md: a `./bin/pug cron rollups` entry beside the other cron jobs.
- `.env.example`: the four settings.
- The Makefile (`bin/pug-cron-rollups`), `release.yaml`'s image matrix
  (`cron-rollups`), `cmd/pug`'s `cron rollups` subcommand, `.golangci.yml`'s
  `setupFailed` entry, and `cron.LockRollups` in `allLockKeys`.

## Later

- **The daily rollup.** A swap rebuild of its own, or retiring it once the
  30-minute rollup serves every read.
- **`rollups_cleared_at` on `GetDeletionRequest`**, so a caller can see when a
  request's values left the rollups.
- **A server that starts while a request is overdue logs it,** as it does for an
  erasure request left pending, so a schedule that stopped running the job is
  noticed.

## Decisions

1. Whole tables, rebuilt through `Rollup.Rebuild` (Approaches, 1).
2. At most one rebuild every 30 days after a run that cleared requests, while a
   request waits (section 6); the interval is a setting.
3. The numeric rollup and the 30-minute event rollup. The daily rollup stays as
   it is.
4. A mark per request, set only on the requests a run listed before it rebuilt.
5. Not gated by `PUG_ROLLUP_30M_ENABLED`.
6. A request overdue by two days past the interval fails every run that takes
   the job's lock.
7. `last` is the listing time of the last run that cleared anything, kept in
   `cron_state`, and compared with an hour's tolerance.
8. Every completed erasure waits, events found or not (section 2).
9. A copy a rebuild left goes at the next run, whatever waits, under the
   rollup's lock (section 3).

## Left to the builder

- Where the job's logic lives: a core package of its own, or beside erasure's.
- The queries', settings' and log fields' exact names.
- Whether `Rebuild` logs and records its errors other than `ErrSwapped`. Each
  error is logged at ERROR and recorded exactly once (telemetry.md), so the job
  logs only its own outcome where `Rebuild` already has.
