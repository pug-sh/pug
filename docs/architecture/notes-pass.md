# The notes pass

Status: built; no source writes notes yet.

`pug cron notes` writes chart notes about a project's own traffic, such as a referrer that brought far
more visitors than usual. Each kind of note is a source. Burst notes, about automated traffic, have
a pass of their own, `pug cron bursts` ([annotations.md](annotations.md)).

A note the pass writes is an annotation of its source's origin ([annotations.md](annotations.md),
"Data"). People can dismiss it but not edit it, and a later pass extends a dismissed note without
showing it again.

## The pass

A k8s CronJob runs it every 5 minutes (image `cron-notes`, `cmd/cron/notes`), under its own
advisory lock (`cron.JobNotes`) and a 3-minute timeout. It exits 0 when another pass holds the
lock, and non-zero when a source fails.

Each pass:

1. Checks that the 30-minute rollup is built (`rollup30m.BuiltQuery`), since the sources read it.
   Until a build has finished, the pass logs a warning and judges nothing.
2. Reads the live projects, each with its reporting zone. A zone this server can't load is UTC,
   with a warning that names the project.
3. Runs each source over them. A source that fails has logged and recorded its failure, and the
   next one still runs.
4. Logs one line for each source: its switch, and what it counted (candidates, notes written,
   notes extended, skips).

Every note goes through `annotations.WritePugNote` ([annotations.md](annotations.md)), which
extends the live note of the same group key instead of writing a second one. A project deleted
since the pass read it is a skip.

Each note a source writes, or would write, gets a log line with its project, its origin and a
digest of its group key: the first 12 hex digits of the key's sha256. The key holds what a client
sent, such as a referrer domain, and a log is out of reach of any erasure.

## Who counts

A visitor is a distinct id in the rollup's rows with `bot = 0`. Cookieless ids count, so on a site
where many visitors reject consent, a note's count can be higher than the default chart's, which
leaves cookieless ids out.

## Switches

Each source has its own switch, off by default:

| Source | Switch |
|---|---|
| Traffic sources | `PUG_TRAFFIC_SOURCE_NOTES_ENABLED` |

Off, a source reads and judges as it would on, and logs each note it would write or extend, so its
notes can be checked against the logs before it goes on.

## Cost

The pass itself reads one count from ClickHouse's `system.tables`, and the live projects from
Postgres. Each source's section says what its own reads cost.
