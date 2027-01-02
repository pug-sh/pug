# Data-subject erasure

How pug erases a person on request (GDPR Art. 17, DPDP s. 12): `Delete` and
`DeleteDataSubject` in `shared.profiles.v1`, tracked with `GetDeletionRequest`.
This design takes the ClickHouse deletes off a NATS worker that waits on them. A
scheduled pass queues them in batches and checks on them later.

## Summary

Today:

1. The RPC records a `compliance_requests` row, soft-deletes the person's
   Postgres profile, deactivates their devices, and publishes a message to
   `compliance.erase`.
2. The compliance worker takes the message and freezes the person's
   identifiers: the external id, the profile id and every alias. It
   hard-deletes the Postgres devices and profile, then runs
   `ALTER TABLE ... DELETE` on `events`, `distinct_id_activity_states`,
   `profile_aliases` and `profiles` with `mutations_sync = 1`, waiting for each.
3. When the last delete returns, it marks the row completed.

After this change:

1. The RPC records the row and soft-deletes as before, and publishes nothing.
2. `pug cron erasure` runs every 5 minutes. Each pass freezes every new request
   and deletes its Postgres rows. It then queues one set of ClickHouse deletes
   covering all of them, with `mutations_sync = 0`, and returns.
3. Later passes check each request's own rows. A request completes once the rows
   its deletes covered are gone.

The statuses clients see keep their meaning and their order: `PENDING`, then
`PROCESSING`, then `COMPLETED` or `FAILED`.

## Why

ClickHouse stores rows in immutable parts, so a delete rewrites every part that
holds a matching row. `events` is partitioned by month alone, so a month's parts
hold every project's rows. One person's delete therefore costs about as much as
rewriting each month they were active in, for the whole table. That can outlast
what the worker allows: 5 minutes per delivery (`ProcessingTimeout` and
`AckWait`), and clickhouse-go's 300-second read timeout.

When it does, the delete stays queued in ClickHouse and still runs, but:

1. The message is redelivered and the worker queues the same deletes again.
2. After 5 deliveries the message is dead-lettered and the request marked
   `FAILED`, though its deletes land later.

So the ledger can say `FAILED` for a person who was erased, and each retry adds
work to the table it waits on. Each request also pays for its own rewrites: two
people erased a minute apart rewrite the parts they share twice.

[project-deletion.md](project-deletion.md) (decision 6) already asks for erasure
to stop blocking on `mutations_sync = 1` before a delete can take longer.

## Goals

1. No step waits on a ClickHouse delete. A pass queues it, and a later pass
   checks on it.
2. Requests that arrive together share their deletes, so a part is rewritten
   once per batch, not once per person.
3. The ledger is right:
   - `COMPLETED` only once the person's rows are gone.
   - `FAILED` only when they will not go without someone acting.
   - Never a second copy of a delete that is still queued.

## Non-goals

1. Faster deletes. A delete costs what it costs. This design stops pug from
   timing out on it, repeating it, and paying for it once per person.
2. Hiding a person from reads before their deletes finish. See decision 1.
3. Stopping late writes. Rows that arrive after a delete is queued survive it,
   as today. See "Late writes".
4. Export, which needs no async job.

## Anti-goals

1. A request marked `COMPLETED` while a row its deletes covered remains.
2. A second delete queued while the first is still in `system.mutations`.
3. A request that never finishes and never raises an error.

## Approaches

**A. `pug cron erasure`, a CronJob every 5 minutes. Taken.**
- The request row is the job, as for project deletion
  ([project-deletion.md](project-deletion.md), "Why a table row, not a NATS
  message").
- Each pass moves every open request forward under an advisory lock and its own
  timeout, and exits non-zero when a step fails.
- This is how pug runs every other periodic job: usage, purge, retention,
  expired tokens and affiliates.
- The compliance worker has no other job, and goes.

**B. The compliance worker runs the same pass on a 5-minute timer.**
- Nothing new to deploy, and `pug dev` keeps erasing on its own.
- But it would be pug's only scheduled job inside a long-running process. It
  would need its own lock against a second replica, and its failures would be
  log lines, not failed jobs.

**Dropped: one NATS message per request, made non-blocking.** A message held
for the hours a delete can take fights `max_deliver` and `AckWait`. And one
message per request cannot share a delete with another request.

A is taken because it runs erasure the way pug runs every other scheduled job,
and because a failed CronJob is a signal on its own.

## How it works

### The request

`RequestErasureByID` and `RequestErasureByExternalID` keep everything they do
today except the publish:

- how they resolve the person;
- their dedup through the open-request unique indexes;
- their one transaction: create the row as `pending`, soft-delete the Postgres
  profile, deactivate its devices.

A repeat call for a `FAILED` request reopens it to `pending` and clears its
error, as today, and now also its batch. It keeps its frozen identifiers. The
next pass picks it up.

With no publish, a request can no longer be recorded and then lost on the way to
the worker. The row is the job.

### The pass

`pug cron erasure` runs every 5 minutes, under its own advisory lock
(`cron.JobErasure`) and a 3-minute timeout, like `pug cron purge`. It needs the
server's Postgres, ClickHouse and Redis, and fails at start without one of them.
Each pass:

1. **Checks what is queued.** It reads `system.mutations` once. When a batch is
   due a row check (see "What the row check costs"), or a request's delete
   vanished unfinished, it also reads the rows those requests have left, with
   one grouped query per table. Each request whose rows are gone completes (see
   "When a request is done"). One whose delete vanished with rows left goes
   back to the queue (see "Failures").
2. **Freezes new requests**, up to 1,000 a pass, oldest first.
   - It reads their aliases and counts their events in ClickHouse, once for all
     of them, grouped like the row checks.
   - Then one Postgres transaction per request freezes its identifiers and
     event count, as today's `freezeIdentifiers` does, hard-deletes its devices
     and profile, as today's `hardDeletePostgres` does, and moves it to
     `processing`. Today these are two steps, and a redelivery reruns the
     second. Here a pass that dies before the commit leaves the request
     `pending`, so `processing` always means its Postgres rows are gone.
   - The same transaction clears the chart query of the project's chart notes
     that hold one of its identifiers as a whole value, and keeps the notes
     (`annotations.md`, "Project deletion, erasure, retention"). The request's
     completion clears them again (see "When a request is done").
   - A request frozen before, such as a reopened one, keeps its identifiers. The
     same transaction runs its Postgres deletes again, which is harmless.
   - A request no batch could hold fails instead, before anything is deleted:
     one of its identifiers is too long for a delete statement. The freeze
     measures it as the batch would, from the batch's first statement. The
     event count can't decide it, since its query is shorter than the longest
     delete.
3. **Queues a batch.** It takes every `processing` request with no batch and
   queues their ClickHouse deletes together (see "Batches"). It skips this step
   while one of the four tables has a failing delete or too many unfinished
   ones.

| Status | Batch | What the next pass does |
|---|---|---|
| `pending` | none | freezes it and deletes its Postgres rows; it becomes `processing` |
| `processing` | none | puts it in the batch it queues |
| `processing` | set | checks its rows; it becomes `completed`, or goes back to no batch if its delete vanished |
| `completed` | | nothing |
| `failed` | | nothing, until a repeat call reopens it |

### Batches

A batch is every request one pass queues together. For each table it gets one
`ALTER TABLE ... DELETE`, queued with `mutations_sync = 0`, covering all its
requests across projects:

```sql
ALTER TABLE events DELETE
WHERE project_id IN ('p1', 'p2')
  AND distinct_id IN ('a', 'b', 'c')
  AND (project_id, distinct_id) IN (('p1', 'a'), ('p1', 'b'), ('p2', 'c'))
  AND 'erasure:<batch id>:0' != ''
SETTINGS mutations_sync = 0
```

The two lists are the tuples' own columns, so they match no row the tuples
don't. They make finding the rows cheaper (see "What the row check costs").

| Table | Tuple | Covers |
|---|---|---|
| `events` | `(project_id, distinct_id)` | every frozen identifier |
| `distinct_id_activity_states` | `(project_id, distinct_id)` | every frozen identifier |
| `profile_aliases` | `(project_id, profile_id)` | requests with a profile id |
| `profiles` | `(project_id, id)` | every frozen identifier |

Rules:

1. **Across projects, not per project.** A month's parts hold every project's
   rows. Deletes queued together on a part are applied in one rewrite,
   whichever projects they name.
2. **Literal ids, no subquery.** ClickHouse would run an `IN (SELECT ...)` when
   it applies the delete, not when the delete is queued, and a replicated table
   refuses one without `allow_nondeterministic_mutations`. The ids are bound
   client-side with `?` placeholders, as today, so they reach ClickHouse as
   literals. That also keeps project ids readable in the command, which purge's
   `runningDeletes` depends on to see an erasure running for its project.
3. **A marker in every statement.** `'erasure:<batch id>:<n>' != ''` is always
   true, so it changes nothing deleted. It shows up word for word in
   `system.mutations.command`, and it is how a pass finds its own deletes,
   since `ALTER` returns no mutation id. A pass searches for the whole
   predicate, `'erasure:<batch id>:<n>' != ''`:
   - so statement 1 never matches statement 10, nor one batch another's;
   - and no identifier can pose as a marker. A distinct id equal to
     `erasure:<batch id>:<n>` shows up in a tuple list as the quoted marker, but
     never followed by ` != ''`, since a bound identifier's own quotes are
     escaped.
4. **Statements numbered when the batch forms.** A statement holds at most
   1,000 tuples and 128 KiB of query text, inside ClickHouse's 256 KiB
   `max_query_size`. When the batch forms, each request gets the number of the
   statement that holds its identifiers, the same number on all four tables. A
   request too big for one statement gets several consecutive numbers of its
   own, its identifiers divided evenly over them in their frozen order, so a
   pass that rebuilds one of its statements needs only its first number and
   count. Ingest limits an identifier to 255 characters, but one stored before
   that limit, or named in an erasure request, can be longer, so a single
   identifier too long for a statement fails its request. A statement's size counts its whole
   text with every value bound, both lists included, on whichever table renders
   it longest. `profile_aliases` statement `n` holds the profile ids of statement
   `n`'s requests, a split request's in its first statement only, and an empty
   statement is not queued.
5. **At most 10 statements per batch.** Requests that don't fit wait for the
   next pass, oldest first, so a later request never takes the place of an
   earlier one. A request that alone needs more than 10 gets a batch of its
   own. A pass also sends each table at most 10 deletes, oldest batch first,
   counting one that failed to send, since ClickHouse may have taken it. So
   statements an earlier pass couldn't queue never add to a new batch's: the
   rest wait for the next pass, as do a big request's statements past its
   first 10.
6. **Each pass queues what it has.** It does not wait for the previous batch to
   finish. A delete queued while another is still waiting on a part is applied
   in the same rewrite, so waiting would cost more rewrites, not fewer.
7. **No batch while a table is failing or full.** The pass checks every
   unfinished delete on the four tables, erasure's or any other job's. It queues
   nothing while one shows a `latest_fail_reason`, or while one table holds 100
   unfinished deletes:
   - A failing delete holds back every delete queued after it, so queueing more
     adds to `system.mutations` without erasing anything.
   - Past 500 unfinished mutations on a table, ClickHouse slows new ones
     (`number_of_mutations_to_delay`). Past 1,000 it refuses them
     (`number_of_mutations_to_throw`), purge's and retention's included.
   - Frozen requests stay `processing` without a batch, and each pass records
     an error naming the table.

### Finding a batch's deletes

The pass records each step of queueing in Postgres around the `ALTER`s. A pass
that dies at any point leaves the next one enough to finish without queueing a
delete twice.

1. Before any `ALTER`, one transaction:
   - creates the batch;
   - sets `batch_id` on its requests, with each request's statement numbers
     (rule 4);
   - creates one `erasure_statements` row per statement per table, with no
     `queued_at`.
2. Each statement is queued unless `system.mutations` already shows its marker.
3. Right after a statement is queued, the pass reads ClickHouse's `now64(3)` and
   stores it as the statement's `queued_at`.

A later pass that finds a statement with no `queued_at` repeats steps 2 and 3
for it. It rebuilds the statement from the requests that hold its number, and
their frozen identifiers never change. So a request that has gone since, with
its project, only shortens the statements it was in, and no request moves into
another statement's number. A statement left with no requests is not queued.

`queued_at` is the statement's cut. It comes from ClickHouse, not the pass's
clock, because it is compared with `insert_time`, which ClickHouse fills: no
writer sets it. Every row a delete covers was in a part before the delete was
queued, so its `insert_time` is earlier than `queued_at`. That holds for async
inserts too: they take their `insert_time` when their buffer flushes,
milliseconds before the part is written. A statement queued before a crash gets
its `queued_at` from the pass that finds it, which is later still.

### When a request is done

A request is done on a table when either:

1. a pass saw each of its statements there with `is_done = 1`, and recorded
   their `done_at`. Done is recorded per statement, so no single pass needs to
   see them all at once; or
2. none of its rows with `insert_time` at or before its cut remains in the
   table. Its cut there is its statement's `queued_at`, or the latest one for a
   request spread over several statements.

A request with nothing to delete on a table, such as one without a profile id on
`profile_aliases`, is done on it. It is `completed` when it is done on all four
tables and on its recordings, and the pass has then deleted its project's stored dashboard answers that
can hold personal data.
The transaction that completes it clears the chart query of each note naming
its person again: one saved since the freeze, from a chart open since before, or
one still held by a request an older pass froze without clearing it. It first
holds note writes back, after the ones under way commit, so a note saved
meanwhile is either cleared or saved after the request completes.

`distinct_id_activity_states` has no `insert_time`, so there condition 2 needs
none of the request's rows at all. A person still sending events gets a new row
there with each one, so for them condition 2 never holds on that table, and
completion there rests on condition 1. If that statement vanishes before a pass
sees it finish, the request goes back into the next batch (see "Failures").

A request is also held to its recordings, which are not one table: see
"Recordings".

Each request is judged on its own rows and its own statements, so:

1. **No waiting on a slower request in the same batch.** A delete reaches
   `is_done` only when every part older than it has been mutated. That includes
   the parts holding other requests' rows, and parts still waiting on earlier
   deletes. A delete's parts finish at different times, small new ones long
   before big old ones, so a person whose data is recent is often clear while
   other requests' big parts are still being rewritten.
2. **No cross-effects.** One request's trouble does not complete or fail
   another.

Condition 2 is also the proof of erasure. The rows that existed when the delete
was queued are gone from every active part, which is all `mutations_sync = 1`
waited for before. A count without `FINAL` sees every row in every active part.

The check reads the rows the parts hold, whatever the connection's profile
sets. It sends `apply_mutations_on_fly = 0`: with it on, a read applies
unfinished deletes as it goes, and rows still in a part read as gone. It sends
`use_query_condition_cache = 0` too: on ClickHouse 26.5 a read with it on also
leaves that answer in the query condition cache, where a later read of the same
query finds it whatever its own settings.

Condition 2 can miss a request whose rows are gone. A row still being inserted
when its statement was queued can have an `insert_time` before the cut without
the delete covering it. So can a row inserted between the statements of a
request spread over several. Such a row holds its request until condition 1,
when its statements on that table finish.

A pass's row checks are one query per table, grouping every request due a
check, so each project's id range is read once:

```sql
SELECT project_id, distinct_id, min(insert_time)
FROM events
WHERE project_id IN (...)
  AND distinct_id IN (...)
  AND (project_id, distinct_id) IN (...)
GROUP BY project_id, distinct_id
```

A request is done on `events` when none of its identifiers has a
`min(insert_time)` at or before its cut there.

### What the row check costs

`events` is sorted by project, then time, so a check by person reads its
project's whole history, less the blocks the `distinct_id` bloom filter rules
out. That filter covers blocks of 4 granules at a 2.5% false-positive rate.

Measured on ClickHouse 26.5, on a table with `events`' engine, partitioning,
sort key and bloom filter. It held one project of 60 million rows from 600,000
people over a year, merged to one part a month. One grouped check of that
project read:

| Requests in the project | Rows read | Share of the project |
|---|---|---|
| 1 | 5.5 million | 9% |
| 10 | 33 million | 55% |
| 100 | 60 million | all of it |
| 1,000 | 60 million | all of it |

The freeze's event count reads the same, once per request. Run every pass, the
check would read it again every 5 minutes for as long as the deletes take, so
it is bounded:

1. Condition 1 runs every pass. It reads only `system.mutations`.
2. A batch's row check runs when the batch is 5, 10, 20, 40 and 80 minutes
   old, then hourly. A fresh request, such as an SDK check's, can still finish
   at one of the first checks, while big parts are still being rewritten. A
   request whose delete vanished is checked at the next pass, whatever its
   batch's age.
3. A request already done on a table is not checked there again.

The tuple alone, `(project_id, distinct_id) IN (...)`, lets both the primary
key and the bloom filter apply: `EXPLAIN` picked the same granules with or
without the two lists beside it. But without them the same check read up to
2.6 times the bytes, and took 4 to 6 times as long. So the deletes, the row
checks and the freeze's count all carry `project_id IN (...) AND distinct_id
IN (...)` beside the tuples, as in "Batches". The timings come from a shared
machine and are only indicative; the rows and bytes don't depend on load.

### Failures

| What happens | What the pass does |
|---|---|
| A delete on one of the four tables shows `latest_fail_reason` | Records an error naming the table and the reason, every pass. Queues no new batch. Marks nothing failed: ClickHouse retries the delete, and it may still finish. A delete applied together with a failing one reports a fail reason too. |
| A table holds 100 unfinished deletes | Records an error naming the table, every pass. Queues no new batch. |
| A delete of recordings' rows shows `latest_fail_reason` | Records an error naming the table and the reason, every pass, while a request has recordings left. Queues no more deletes of recordings. Requests with no recordings left still complete. |
| One of a request's statements is gone from `system.mutations` before a pass saw it finish, and the request has rows at or before its cut on that table | The pass cannot tell a killed delete from a finished one that ClickHouse pruned (`finished_mutations_to_keep`, 100 by default) with an uncovered row left. Either way the rows still need deleting. Once none of the request's statements on any table is still unfinished in `system.mutations`, the request goes back to no batch and joins the next batch on all four tables, and the pass logs it. Waiting for them keeps a second delete of its identifiers from being queued while one is still there. |
| Same, and the request has no rows at or before its cut there | The request is done on that table. |
| A request resolves no identifiers | Fails it, as the worker did, with the error `erasure request resolved no identifiers`. A `processing` request in no batch with none, which neither the freeze nor the old worker leaves, is failed by the batch that would take it, with the same error. |
| A request has an identifier too long for a statement | Fails it at the freeze, before its Postgres rows are deleted. A request the old worker froze is failed by the batch that would start with it. A batch that can't hold a request after its first statement, whose marker is shorter, ends before it, so the next batch starts with it. |
| A request is still `processing` a day after its batch was queued | Records an error naming the batch and the tables it waits on, every pass. |
| A Postgres, ClickHouse or Redis step fails | Records it and leaves the request where it was. The pass exits non-zero, and the next one retries. |

The pass never fails a request because its deletes are slow, failing or killed,
so the ledger can't say `FAILED` for a person whose deletes land later. An
operator who needs erasure's deletes off a table for a while, to kill one or for
maintenance, suspends the CronJob, or stops `pug scheduler`, first. Otherwise a
killed delete comes back at the next pass.

### Late writes

A delete covers the parts that exist when it is queued. Rows inserted after
that survive it, as today. They come from:

- an SDK flushing an offline queue;
- a NATS backlog;
- a person still using the app.

Batching queues the delete up to one pass later than today. That narrows the
gap for rows sent before the request: more of them land before the delete is
queued. The gap after queueing is the same as today. Completion ignores rows
inserted after the cut, so they can't hold a request open.

`pug events restore`, which sends failed batches to the worker again, adds none
if it runs to its end. It leaves out the events of a person whose erasure is open,
or was completed after the batch was accepted, and it holds this job's lock until
the worker is done with what it sent. If it is stopped before that, the lock is
free again, and what it sent is a NATS backlog like any other.

`pug profiles restore` does the same with failed changes to people, and leaves out
those of a person whose erasure failed as well. A request can still miss one of
them: if it is made while the person's `identify` is on its way, that creates them
under a profile id the request doesn't name. The restore prints the ids of such
requests, and each has to be made again once it is completed.

A person who keeps sending events comes back as a person in reads, and a repeat
call erases them again, as today.

A note saved after a request completes, on a chart filtered on the person, is
new data in the same way. A delete by id finds the person through it, so a
repeat call clears it.

### Recordings

A person's session replay recordings ([recordings.md](recordings.md)) are files
in S3-compatible storage, with rows in `recording_chunks` and
`recording_sessions`. Each pass's check erases them for the requests in batches:

1. It reads from both tables every session one of a request's identifiers
   recorded in. A session goes whole, since any chunk of it can show the person.
   A request with none left gets `recordings` in its `done_tables`.
2. It writes the sessions on their requests, in `session_ids`, then deletes each
   session's folder of files.
3. It queues the delete of the session's summary, in `recording_sessions`, with
   `mutations_sync = 0`.
4. Once a later pass finds the summary gone, it queues the delete of the
   session's rows in `recording_chunks` the same way.

Files go before rows, and `recording_chunks` last. Only its rows name every
person in a session, while the summary keeps one of them. So they lead a later
pass back to a recording whose deletion failed part way, or whose delete was
killed. The deletes share one marker, `'erasure:recordings' != ''`, and no pass
queues more while one is unfinished. They need no batch: the two tables are
partitioned by day and keep 30 days, so a delete rewrites little. A request with
recordings takes two passes longer than one without.

Without file storage, a request of someone with recordings stays open and each
pass fails naming the missing storage, because without the rows nothing would
lead to the files. The step gets one of the pass's three minutes, so slow storage
leaves the rest its time.

A chunk saved after the freeze is `pug cron recordings`' to erase: it checks each
batch it saves against the erasure requests, by person and by `session_ids`
([recordings.md](recordings.md)).

### What erasure leaves

Erasure deletes from the four tables that key rows by person, and from the two
that hold recordings. The two dashboard
rollups, `dashboard_event_rollup_daily` and `dashboard_event_rollup_30m`, have
no per-person key, and erasure leaves them alone. That is pseudonymisation, not
anonymisation: their `uniq_state` is an `AggregateFunction(uniq, String)` over
`distinct_id`, which keeps a hash of each id, or past 65,536 ids a sample of the
hashes. Someone who holds an id can test a state for it by merging the id in and
comparing the counts. A changed count proves the id isn't there. An unchanged
one means it almost certainly is, in a state of up to 65,536 ids; in a larger
one it is only a hint, because an id outside the sample changes nothing either.
The test takes direct ClickHouse access: no API returns raw state or runs
arbitrary SQL, so this is defence in depth, not an exposed surface.

Their counts keep an erased person's events until a repair corrects the half hours
and days that these were in (**Repairs** in [clickhouse.md](clickhouse.md)), since it
makes the rollups count what `events` holds. It takes nobody out of a `uniq_state`.
The hourly job looks only where events have arrived since its last pass, so elsewhere
that takes the command. Neither corrects a half hour or day in which the project has no
event of the same kind left: its count stays.

`distinct_id_activity_states` is filled by a view on inserts into `events`, so a
delete from `events` doesn't reach it. Erasure deletes from it as a table of its
own.

Migration 023 writes to it too, from `events`, while passes go on. It reads
`events` with the waiting deletes applied, so it skips anybody whose delete there
is queued. Somebody erased while it reads a month can still get a row after their
delete on this table. So at its end, also when a month fails, it goes through
the people that erasure's recent deletes on this table name, and takes back what it
wrote for them: it empties their last known place and client, and deletes those of
their rows that count no event, which only the migration writes. Somebody who has
come back since keeps what they did, and shows no place and client until their next
event with one.

Both parts of that change carry the marker of erasure's delete, so a request that
still waits for its delete on this table waits for them as well. A request that a
pass has seen done there doesn't. It can complete while the migration's row is still
there, which goes once the migration has ended and ClickHouse has carried out the
change. A later migration that fills this table from `events` has to do the same.

A filter that someone saved can name a person too: in a goal, an idea, a saved event,
an audience or a dashboard tile. Erasure doesn't look there. Somebody on the project's
team has to take the name out. An idea can't be changed, so they delete it. A hash of its
event and one of its outcome stay, to count it as tried (`ideas.md`). Someone who
can read the table and guesses the whole filter can check the guess by them. What pug
tries by itself has the path of a page or the text of a button that 100 people or more
had, and a goal's filters, which go with the goal.

## Statuses and the API

No proto changes to `shared.profiles.v1`. The statuses keep their documented
order:

| Status | Before | After |
|---|---|---|
| `PENDING` | until the worker took the message, seconds | until the next pass, up to 5 minutes |
| `PROCESSING` | while the worker ran the deletes | from the freeze until the request's rows are gone |
| `COMPLETED` | after the last delete returned | after the request's rows are gone |
| `FAILED` | no identifiers, or a fifth failed delivery | no identifiers, or an identifier too long for a statement |

`events_identified` is still counted at the freeze and `completed_at` set at
completion. `error` is still set only on `FAILED`. A failing or slow delete is
reported to operators, not on the request.

Requests in flight at the cutover carry on. The first pass picks up every
`pending` or `processing` row, whatever the old worker did with it. A row the
old worker froze keeps its identifiers. Forming a batch deletes each request's
Postgres devices and profile again, in the transaction that places it. That
finds nothing for a request the pass froze, but catches a row the old worker
froze and had not yet hard-deleted, so a request in a batch never has Postgres
rows left.

## Schema

Postgres gets one migration. ClickHouse is unchanged.

`erasure_batches`:

| Column | Meaning |
|---|---|
| `id` | primary key, an xid |
| `create_time` | when the pass formed it |
| `checked_at` | when its last scheduled row check ran; null until then |

`erasure_statements`, one row per statement per table, primary key
`(batch_id, table_name, statement)`:

| Column | Meaning |
|---|---|
| `batch_id` | cascades from `erasure_batches` |
| `table_name` | the ClickHouse table |
| `statement` | its number in the batch, `<n>` in its marker |
| `queued_at` | ClickHouse's time right after it was queued, its cut; null until then |
| `done_at` | when a pass saw it with `is_done = 1`; null until then |

`compliance_requests` gains:
- `batch_id`, referencing `erasure_batches`, `on delete set null`;
- `first_statement` and `statement_count`, the request's statement numbers in
  its batch: one, or several consecutive ones of its own;
- `done_tables`, the tables it is done on, by either condition, and `recordings`
  once its recordings are gone. A table it has nothing to delete on, such as
  `profile_aliases` without a profile id, goes in when its batch forms.

Requeueing a request, or reopening one, clears the three batch columns and
`done_tables`. A check, `compliance_requests_batch_place_check`, holds a request
in a batch to a statement number and at least one statement. One with none
deletes nothing, so a pass never completes it and its batch stalls.

A partial index on open erase rows keeps the pass's scan cheap.

A project's deletion still cascades its `compliance_requests` rows
([project-deletion.md](project-deletion.md), decision 2). Its batches
stay behind, harmlessly: a batch then covers fewer requests.

## Purge, retention and other mutations

1. **Purge** waits while a delete naming its project is running. It matches the
   project id in the command, so erasure's deletes count too. Literal tuples
   keep that working.
2. **Retention** skips a table with any unfinished delete, erasure's included,
   until its next daily run. If erasure deletes were unfinished at every
   retention run, retention would stop cutting that table, and its rule would
   need to change.
3. **Other mutations** hold back the deletes queued after them, on every part
   they have not finished. A slow one, such as a migration's
   `MATERIALIZE COLUMN`, only makes a batch take longer. A failing one stops
   new batches (rule 7) until it is fixed or killed. Nothing here depends on how
   long a delete takes.

## SDK compatibility checks

In release and backfill runs, `sdkcheck verify` checks that each profile the
run erased reads as not found. It waits up to its read-back timeout, 3 minutes
by default, for that. Under this design an erasure can wait up to a pass to
start and then takes as long as its deletes, so the check would fail. The
changes:

1. `expect` also records each erasure's `request_id` from its answer.
2. `verify` polls `GetDeletionRequest` for each request until it is `COMPLETED`.
   It has its own bound, `--erasure-timeout`, 20 minutes by default: up to a
   pass before the batch is queued, then its row checks at 5 and 10 minutes
   old, with room to spare. `FAILED` counts as a problem. Only then must
   `GetByExternalId` read not found.
3. The SDK repositories pin `sdk-check-start` and `sdk-check-finish` to a pug
   commit, so the order matters:
   - The `verify` change ships first, in its own pull request and release. It
     works against today's worker too, which also reports `COMPLETED`.
   - Each SDK's check workflow moves its pin to that release, and raises the
     job's `timeout-minutes` to cover the bound and the job's other steps.
   - Only then does hosted take the release with the pass.
4. `TestDevStack`, and the stack under `internal/sdkcompat`'s own tests, build
   `cmd/cron/erasure` instead of the compliance worker and run it every 2
   seconds, so a local check's erasures finish.

## Cutover

After the `verify` change (see "SDK compatibility checks"), one pug release
carries the rest:
- the pass, with its `cmd/cron/erasure` binary and `cron-erasure` image;
- the server change;
- the removal of the compliance worker and its `worker-compliance` image.

A companion change to the deploy config, in one sync:

1. Adds the `cron-erasure` CronJob: every 5 minutes, `concurrencyPolicy:
   Forbid`, with the server's Postgres and ClickHouse settings. Since
   stored dashboard answers it needs `REDIS_URL`
   too.
2. Removes the `worker-compliance` Deployment.
3. Adds an alert on the CronJob's last successful run, if the cluster's
   metrics carry it. It catches a pass that stopped running, which the
   server's startup check sees only when a server restarts.

The rows are the job, so no order loses a request. A gap between the server
going quiet and the CronJob's first pass only delays requests, and the startup
check below reports one longer than an hour.

1. **Messages left in `compliance` or `dlq-compliance`** are ignored. Their rows
   are open, and the pass takes every open row.
2. **An old worker running through the rollout** may finish a request the pass
   has also queued. The two sets of deletes are the same and idempotent, and
   either may mark it completed.
3. **`FAILED` rows** stay as they are; a repeat call reopens one, as documented.
   Some may have been failed by the old worker's timeouts though their deletes
   landed. See decision 2.
4. **NATS.** The release removes the `compliance` and `dlq-compliance` streams
   and the `compliance-erase-processor` consumer from `schema/nats`, and the
   compliance subject constants from the code. The streams themselves stay on
   the cluster. The next release lists both under `removed_streams` in
   `schema/nats/streams.yaml`, and its `pug nats migrate` deletes each once it
   holds no messages. An acknowledged message stays for 30 days, so an install
   whose old server took an erasure in that time keeps `compliance` until a
   later migrate. An install that skips this release, v0.0.84, may lose the
   stream while its old server still runs. A delete call then returns an error,
   but its request is recorded and the pass carries it out.
5. **`proto/workers/compliance/v1` stays**, its message marked deprecated.
   buf's breaking check bans deleting a file under `workers/`, since its
   messages can outlive a deploy in NATS. Nothing imports it any more.
6. **`ListStuckComplianceRequests`**, which nothing calls, goes. The pass
   re-drives every open row, which is what it was meant to prompt.
7. **Docs.**
   - `profiles.md` names the pass where it names the compliance worker.
   - `project-deletion.md` drops the worker's retries and closes its
     decision 6.
   - The public API reference's "a worker carries out" becomes a scheduled
     job.

## Cloud and self-hosted

| | Cloud | Self-hosted |
|---|---|---|
| `pug cron erasure` | a CronJob every 5 minutes | `pug scheduler` runs it every 5 minutes, or the operator schedules it |
| The compliance worker | removed | removed |

A self-hosted install that runs neither records requests that never finish. The
server reports that at startup.

## Failures and alerts

The pass logs and records errors like `pug cron purge`, and exits non-zero when a
step failed. It records an error when:

1. a delete on one of the four tables, or of recordings' rows, is failing;
2. a table holds 100 unfinished deletes; or
3. a request is still `processing` a day after its batch was queued.

These all come from the pass, so none fires when the pass never runs. For that
case the server logs an error at startup while any erase request has been
`pending` for over an hour, and the deploy config's alert watches the CronJob's
last successful run.

## Local development

`pug dev` runs no scheduled jobs, so a local erasure needs `pug scheduler`
beside it, or `pug cron erasure` run by hand, and more than once. The first run
freezes the request and queues its deletes. A pass checks what is done before it
queues anything, so only a later run, once ClickHouse has applied the deletes,
completes the request. Run it until `GetDeletionRequest` reports the request
`COMPLETED`.

## Left to the builder

1. Where the pass lives. The freeze and Postgres helpers are in
   `internal/core/profiles` today. A new `internal/core/erasure` package needs
   them exported, or moved with it.
2. The sqlc queries, the partial index, and the migration's number: the next
   free one at merge.
3. The grouped reads' SQL: the freeze's aliases and event counts, and the row
   checks.
4. The tests. These have worked on ClickHouse 26.5:
   - `SYSTEM STOP MERGES` on a table holds a queued delete pending.
   - A delete with `throwIf(...)` in its condition fails on every part.
   - `KILL MUTATION` removes a delete from `system.mutations`.
   - A row inserted after a delete is queued survives it.

   One test pins the whole marker predicate, `'erasure:<batch id>:<n>' != ''`,
   showing up in `system.mutations.command`, since finding a batch's deletes
   depends on ClickHouse storing the command as written. Another queues a
   statement whose tuple list holds a distinct id equal to another statement's
   marker text, and checks that the search does not match it.

## Not in this design

1. Hiding a person from reads at request time. See decision 1.
2. Stopping late writes at ingest, such as a deny list of erased identifiers.
3. Export.
4. Telling anyone an erasure finished. A caller polls `GetDeletionRequest`.
5. A UI for erasure requests. The app has none today.
6. Pruning old batches. They are small, one row per pass at most.

## Decisions for you

1. **No hiding at request time.** Recommended.
   - The API reference promises only that a person leaves reads when their
     erasure finishes. Here that is up to one pass later than today, plus the
     deletes.
   - Hiding would need a ClickHouse profile tombstone written by the API
     server, which writes no ClickHouse today. The tombstone would also have to
     land before the batch's delete, or it leaves the external id behind. And it
     would hide only the profile: events and anonymous persons would still show
     until the delete.
2. **`FAILED` rows stay failed at the cutover.** Recommended. A caller who sees
   `FAILED` repeats the call, as documented, and the repeat is cheap where the
   deletes already landed. The alternative is to reopen every failed erase row
   once, so the first passes finish them. That rewrites the ledger without
   anyone having asked again.
