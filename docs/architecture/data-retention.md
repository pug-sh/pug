# Data retention

Every org has a retention: how long its event history is kept. Once a day,
`pug cron retention` deletes history older than that, a whole month at a time.

It deletes event history only with `PUG_RETENTION_ENABLED` on. Off, the default,
it only logs what it would delete. Every org has a length either way, which
`GetBillingStatus` and `pug billing show` report.
[Session replay recordings](#recordings) have a length of their own, and are
deleted at it either way.

With billing on, free orgs keep 1 year and paying orgs 5 years. Events that a
wrong device clock dated years back go at an org's first cut, since `occur_time`
has no lower bound. The log shows them before the deletes are turned on.

## The length

An org's length is the first of these that is set:

1. `retention_days_override`, set with `pug billing set --retention-days`.
2. With billing on, 5 years for a paying org and 1 year for a free one.
3. `PUG_RETENTION_DAYS`, the default with billing off. Unset keeps everything,
   so an upgrade never starts deleting on its own. The server, `pug scheduler`,
   `pug billing`, the billing crons and `pug cron retention` read it, so set it
   on each.

Billing sets the default with billing on, because one setting for a whole
deployment couldn't give free and paying orgs different lengths.

Paying means a live subscription, `active` or `past_due`, a deal included.
Every other status counts as free. The 5 years come from the plan, whose
`RetentionDays` is 1,825 days. The 1 year is `freeRetentionDays`, not the current
plan's.

An org that stops paying reports 1 year at once, but its deletes keep 5 years
until an operator expires it:

```bash
pug retention expire <org-id> --actor <who>
```

That starts the 30-day wait to 1 year. Paying again before it ends keeps 5
years. The command refuses an org that still pays or has nothing waiting. So
nobody's paid history goes without a person deciding, and the wait is the undo
for a wrong org id. The cost: an org nobody expires keeps 5 years.

An org that starts paying gets 5 years at once, but what its free year already
cut stays gone.

The override applies on its own, unlike the row's other overrides: billing on or
off, with or without a deal. `set --plan free` without `--until` keeps it. Only
`--retention-days 0` and `pug billing clear` remove it. It outlives a deal, so
the operator clears it when one ends.

`pug billing set` runs with billing off too, so self-hosted operators use it.
`--plan` is required: pass the org's current `free` or `custom`. On a comp, pass
its `--until` too, or `free` ends the comp. On a `free` row without an `--until`,
pass its `--recordings` and `--recordings-days` too, or `free` drops them.

## What gets deleted

ClickHouse event history, and session replay recordings past a length of their
own ([Recordings](#recordings)).

| Table | A row goes when |
|---|---|
| `events` | its `occur_time` is before the cut |
| `dashboard_event_rollup_daily` | its `day` is before the cut |
| `dashboard_event_rollup_30m` | its UTC `bucket` is before the cut |
| `property_keys_event_monthly` | its UTC `month` is before the cut |
| `distinct_id_activity_states` | the person's last event is before the cut |
| `event_names` | the name was last seen before the cut |

The last two hold merged states with no date in their key. Each data part keeps
its own partial row per key, and a delete checks rows one at a time. So these two
are cut by key:
`(project_id, <id>) IN (select ... group by project_id, <id> having maxMerge(<state>) < cut)`,
with `<id>` the person or the event name. The id leaves out `bot`, since it
splits one person over several rows. A person on both sides of the cut stays
whole, all-time counts included. A row-level `finalizeAggregation(<state>) < cut`
would drop the older part's counts instead.

Profiles, aliases, devices, usage rows, dashboards and ledgers stay. Profiles are
identity, not history.

## How it works

### The cut

The cut is the first day of the month that holds `now - length`. It is never
later than the first day of the previous month. `now - length` uses `AddDate`:
a `time.Duration` overflows past 106,751 days, and a huge length typed to mean
forever would then cut last month. `AddDate` wraps too, near the largest length,
so the length is checked first: one reaching back before 1970 cuts nothing.

| Length | Run on | Cut |
|---|---|---|
| 7 days | 2026-10-09 | 2026-09-01 |
| 90 days | 2026-10-09 | 2026-07-01 |
| 365 days | 2027-10-09 | 2026-10-01 |
| 1,825 days | 2031-07-15 | 2026-07-01 |

**Whole months**, because `events` is partitioned by month and a delete rewrites
every part it touches. A cut that moved daily would rewrite the oldest month
every day. Data stays up to a month past its length. A length under a month
keeps up to about two months, because of the rule below. A partition holds every
org, so a cut deletes rows rather than dropping the partition.

**Never the previous month**, because usage and billing re-read only current
periods, and none starts before it. So retention never changes a count or a
bill. That holds while `PUG_USAGE_RESCAN_DAYS`, 2 by default, is at most 28. A
wider rescan re-reads cut days, and the meter drops their day counts.

### The job

`pug cron retention` runs once a day as its own CronJob, with its own advisory
lock, timeout and image, like `pug cron usage`. The logic lives in
`internal/core/retention`. Give the CronJob the server's billing config, so the
two agree on every length.

It is not part of `pug cron purge`. Project deletion runs every 5 minutes on a
3-minute budget and reads no billing. Retention runs daily and reads billing.
One pass would mix their budgets, config and exit codes, and suspending one
would stop both. The two can run at the same time. Retention skips a table with
any delete unfinished; purge skips one only while a delete names its project.

Each run:

1. Resolve each org's length, and its recordings' length, and apply the waits
   below. An org that fails here keeps everything, and the run fails.
2. Delete the recordings past their length ([Recordings](#recordings)).
3. Group the live projects by cut.
4. Read `system.mutations` once. Then, for each table with no delete
   unfinished, and each group with a row before its cut, queue
   `ALTER TABLE <t> DELETE WHERE project_id IN (...) AND <before the cut>` with
   `mutations_sync = 0`. `<before the cut>` is the time column or the key
   condition above, and the check for a row uses it too.

A table's deletes go in together, so they cost one rewrite of each part they
touch, as in project deletion. A statement holds at most 1,000 project ids,
which keeps it far under ClickHouse's 256 KiB query limit. A table never holds
more than one run's deletes, far below ClickHouse's limit of 1,000 unfinished.
A late event dated before a cut goes the next day. A failed run exits non-zero,
and the next day's run retries. A failing delete fails every run until it is
killed: ClickHouse retries it forever, and its table waits behind it.

A ClickHouse TTL can't do this: it can't follow a per-org length that changes,
wait, or dry-run.

### Recordings

Each run also deletes session replay recordings past their length, whatever
`PUG_RETENTION_ENABLED` says. The switch guards event history, which a customer
may count on keeping. A recording is more sensitive, and nothing else bounds what
file storage holds.

An org's recordings are kept 30 days, or as long as
`pug billing set --recordings-days` says while the org's terms apply
([`recordings-billing.md`](recordings-billing.md)). The org's length for events
has no say in it, even when it is shorter.

Rows and files are both stored by the UTC day their session started, and a day
goes once it is before the UTC date that many days ago. For each day that is past
30 days, a run deletes first in each of the two tables and then in file storage:

| Does any project keep that day? | What goes |
|---|---|
| No | The day's partition, then the day's whole folder |
| Yes | The rows of the projects past their length, with `ALTER TABLE <t> DELETE IN PARTITION ID ... WHERE project_id IN (...)`, then their folders |

A project keeps a day by its length, whether or not it has recordings there yet, so
a recording that is saved late stays. Dropping a partition is instant. The delete in
the second row rewrites only that day of the table, and the run waits for it. A
project that pug doesn't know gets 30 days.

Rows go before files. A failed file delete then leaves files that nothing lists,
and the next run finds them again. A day whose rows stay keeps its files too. One
failure doesn't stop the other days or projects. Recordings take at most 10 of the
run's 30 minutes, so slow file storage leaves event history the rest. They go
before event history, so slow deletes there can't use up their time. Without file
storage a run deletes nothing, and fails once a recording is past its length.

A run that left no recording past its length notes that in `cron_state`, as
`retention.recordings`. A run without file storage doesn't, since it looked at no
files. A server with file storage checks every hour, since a
deployment that never schedules this job keeps every recording. When the oldest
files are from over 32 days ago and no run has noted that in the last 2 days, it
logs `recordings older than 32 days: is pug scheduler running, or pug cron
retention scheduled, and does it succeed?` and counts
`recordings.retention_overdue_total`. It looks at the files, which go last, so it
also finds what a failed run left.

### Safety

1. No length deletes nothing.
2. A shorter length waits 30 days. A longer one applies at once. This covers a
   lowered or cleared override, a typo, a lower `PUG_RETENTION_DAYS`, a shorter
   new plan, and billing being turned on. A drop because an org stopped paying
   waits for an operator's expire first. Recordings never wait for one: they show
   a person's screen, so they mustn't stay because someone forgot.
3. `PUG_RETENTION_ENABLED` is off by default. Off, the job only logs the event
   history it would delete. Read that log before turning it on.
4. Every queued cut and every wait is logged, and so is every org waiting for an
   expire.

The wait is kept in one table, `retention_state`. The job writes it, and so does
`pug retention expire`.

| Column | Meaning |
|---|---|
| `org_id` | primary key, cascades from `orgs` |
| `days` | the length enforced. Null means none. |
| `pending_days`, `pending_since` | a shorter length, and when its wait began. A null `pending_since` waits for an expire. |
| `expired_by` | the operator who ran the expire |
| `recording_days` | the length enforced for recordings, 30 unless longer |
| `recording_pending_days`, `recording_pending_since` | a shorter length for recordings, and when its wait began |

A longer or equal length replaces `days` at once and clears the rest. A new
shorter length starts a wait, and replaces `days` after 30 days unchanged. A
drop to the free length, for an org that had a subscription that didn't fail
and has none live, starts no wait: the job records it with a null
`pending_since`, and the expire sets that to now. An org with no row counts as
none, so its first length waits too, and as 30 days for recordings. Each run
updates the table, even with the switch off, so turning the switch on starts no
new waits.

## Cloud and self-hosted

| | Cloud | Self-hosted |
|---|---|---|
| Default | 1 year free, 5 years paying | `PUG_RETENTION_DAYS`. Unset keeps everything. |
| An org's own length | `pug billing set --retention-days` | the same |
| Recordings | 30 days, or `pug billing set --recordings-days` | the same |
| `pug cron retention` | a daily CronJob | `pug scheduler` runs it daily, or the operator schedules it |

`pug scheduler` leaves the job out while `PUG_RETENTION_ENABLED` is off and there
is no replay storage. So there the 30-day waits start once the switch is on, and
only `pug cron retention` run by hand logs anything before that. Keep the storage
settings until the last recording is deleted, since this job deletes them too.

Replicated tables refuse the two key cuts, whose deletes hold a subquery,
unless `allow_nondeterministic_mutations` is on for pug's ClickHouse user.

## Costs

1. `events`, `dashboard_event_rollup_30m` and `property_keys_event_monthly` are
   partitioned by month, so a cut rewrites only the month it removes.
2. The other three tables are not, so each is rewritten once a month per length
   in use. On cloud that is at least two: free and paying.
3. An erasure queued behind a retention delete waits for it, as with project
   deletion.

## What it doesn't do

1. Org admins can't set their own length.
2. Nobody is told before a cut.
3. History past the cut still shows until it is deleted: no query leaves it out.
