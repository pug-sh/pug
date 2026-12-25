# Session replay

> **Status: THE BACKEND IS BUILT; SDK UPLOADS ARE NOT SERVED YET.** Written 2026-12-08.
> `sdk.recordings.v1` (`GetRecordingSettings` and `UploadRecordingChunk`) is built and tested
> but not mounted, so no SDK can record yet. When it is, `protocol.json` lists it as
> `configurable`, since a server without file storage leaves it out. Everything else below runs
> once file storage is configured.

Session replay lets a project watch a visitor's session back. The SDK records the page,
compresses it into chunks of about ten seconds, and uploads them. pug counts each session against
the project's cap and the org's limit, and its chunks wait in NATS. Every 5 minutes a job saves
them: one file per session in S3-compatible file storage, and a row per chunk in ClickHouse.
Recordings are deleted after 30 days. The dashboard lists a project's recorded sessions and
fetches their chunks to play them. A recording shows up about 5 minutes late.

[`recordings-storage.md`](recordings-storage.md) has why chunks wait instead of being stored as
they arrive, what that saves, and how far one job goes.

## Who may record

A session records only when all three switches are on:

- **The operator's, per org.** `pug billing set <org> --plan <free|custom> --recordings <n>
  --actor <who>` lets an org make `n` recordings per usage period across its projects, and
  `--recordings 0` clears it. `--plan` is the plan the org has: the flag is required. With billing
  on, an org without one can't record. With billing off (self-hosted), every org may, and a stored
  limit is ignored. No deal gates the limit: `set --plan free` without `--until` keeps it, and
  `pug billing clear` removes it, which turns replay off while billing is on.
- **The developer's, in the SDK.** Replay is an SDK option, and the server never sees it.
- **The project admin's.** `RecordingSettings` on `dashboard.projects.v1` (`Get`, and the
  admin-only `UpdateMeta`): on or off, the share of sessions to record (default 0.1), the minimum
  length (10 s), the cap per usage period (5000), the triggers (off) and mask all text (off), as
  migration 055's column defaults. A present message replaces all six columns, and an absent one
  leaves them.

The SDK applies the share, picking sessions at random. Triggers record a session the share
didn't pick: a rage click, a dead click, or one of up to 20 event kinds the admin names. The
server doesn't check which applied; the cap and the byte budget bound what a key holder can
store either way.

## Upload

`sdk.recordings.v1` takes a public or a private key.

- **`GetRecordingSettings`** is the one read on the SDK boundary, an approved exception to its write-only
  rule, and a Connect GET so a browser can send JSON. It answers `enabled` with the project's
  settings, or `enabled=false` and nothing else: switched off, an org not enabled and a reached
  cap or limit all read alike. Its minimum length is `min_duration_ms`, milliseconds on the SDK
  wire, where the dashboard API carries a `google.protobuf.Duration`.
- **`UploadRecordingChunk`** takes one chunk, at most 900 KiB compressed (the request's `data`
  `max_len`), so that it fits in a NATS message on a default server. A stream is one page load in
  one tab and a session is all of a visitor's streams; `sequence_number` (the `seq` column) orders
  a stream's chunks. Session and stream ids are UUIDs, and the session must have started within the
  last 48 hours by the server's clock (and less than 24 hours ahead of it), by
  `session_start_time`'s CEL rule. Device times are stored as sent. The handler checks, in order:
  1. **Eligibility**: the project's switch and the org's entitlement, which `eligibility.Checker`
     caches per org for a minute, or until its usage period ends. The project row comes from the
     API-key cache, which `UpdateMeta` invalidates, so a switch-off reaches the next upload, or
     takes up to an hour if Redis fails at that moment. A refusal is `FAILED_PRECONDITION`,
     reason `RECORDING_UNAVAILABLE`, with one message whatever the cause.
  2. **Crawlers**, on the web only. A crawler user agent is refused with `PERMISSION_DENIED`,
     reason `RECORDING_REFUSED`. A public-key upload from a datacenter network is kept,
     flagged `bot`, and counted toward caps, limits and usage. An `X-Pug-ASN` that isn't an ASN
     is read as no header, and counts on `recordings.cdn_header_parse_failed_total`. An app
     upload skips both, since an app's HTTP client names no browser.
  3. **The day's byte budget**: `RESOURCE_EXHAUSTED`, reason `RECORDING_BUDGET_EXHAUSTED`. It
     comes before counting, so an upload it refuses spends no cap slot.
  4. **Counting** (below). A reached cap or limit, or the per-IP brake, refuses with
     `RECORDING_UNAVAILABLE`, as eligibility does, and gives the day's bytes back.
  5. **Publish**: the chunk goes to NATS, where it waits to be saved. A chunk that fails here
     gives back its bytes and, if it counted its session, the count, so the retry counts it again.
     If the server dies between the two and the SDK never sends the chunk again, the session keeps
     its slot and is never listed.

  An outage of Postgres, Redis, ClickHouse or NATS, or a full stream, answers `UNAVAILABLE`, so the
  SDK retries. A visitor who closes the tab after step 2 doesn't stop the upload.

The recording reasons are 136 to 140 in `proto/common/errors/v1/errors.proto`.

## Waiting in NATS

`UploadRecordingChunk` publishes a `workers.recordings.v1.UploadedChunk`, the chunk's bytes and
what its row needs, on `recordings.chunks.<group>` in the `recordings` stream. The group is 0 to
15, from a hash of the session id. One job reads all 16, which are there so that the work can be
split later. The message id carries the counted flag, so a retry that now counts its session
isn't dropped as a duplicate of one that didn't.

The stream holds 1 GB, or `NATS_RECORDINGS_MAX_BYTES`. A full one refuses new chunks, since the
default would drop the oldest, which nobody has saved yet. Its `max_age` is 720h, which purge's
watch window assumes. It is kept out of `events.>`, all of which `events-writer` reads.

## Saving

`pug cron recordings` (`Saver`, `internal/core/recordings/save.go`) saves the chunks waiting when
it starts, a batch at a time:

1. It reads the oldest messages, in order, and adds each chunk to a temporary file for its
   session. A batch ends at 2 GB (`PUG_RECORDINGS_BATCH_MAX_BYTES`) or at 100,000 chunks
   (`PUG_RECORDINGS_BATCH_MAX_CHUNKS`).
2. It uploads the files, one per session.
3. It inserts a row per chunk, all in one insert.
4. It erases the sessions an erasure covers, as "Retention, purge and erasure" says.
5. It deletes the batch from NATS.

A step that fails ends the run, and the job exits non-zero. The batch is still in NATS, so the
next run repeats it: it reads the same chunks in the same order, so its files get the same names
and its rows the same keys. A run starts no batch after 3 minutes and leaves the rest to the next.

A chunk that can't be saved, such as a broken message, is dropped and logged as an error. The
insert carries everyone's rows, so one bad row would fail it on every run.

A file is `recordings/<yyyy-mm-dd>/<project_id>/<session_id>/<number>-<time>.gz`: the session's
chunks of one batch back to back, as they were uploaded. The number and time are the NATS number
and arrival time of the first of them. The day is the session's start in UTC, from
`UploadRecordingChunkRequest.session_start_time`, so every chunk of a session shares it across
midnight, and retention and purge delete by day prefix. `internal/deps/s3store` is the client:
aws-sdk-go-v2's S3, against R2 on Pug Cloud and versitygw in dev and tests.

ClickHouse migration 021 holds two tables, both partitioned by session day:

- **`recording_chunks`**: one row per chunk, a `ReplacingMergeTree(version)` ordered by
  `(project_id, session_id, stream_id, seq)`. Its bytes are `bytes` bytes of the file `object`,
  from `object_offset`. The version keeps a counted row over an uncounted one in either arrival
  order, then the latest. Read it with `FINAL`.
- **`recording_sessions`**: one row per session, aggregated by `recording_sessions_mv` for the
  Recordings page. The view fires on every insert, while `recording_chunks` drops a duplicate
  only when parts merge, so per-chunk counts are kept per `(stream, seq)` with `maxMap` and summed
  when read. Read it with the `-Merge` functions, grouped by `(project_id, session_day,
  session_id)`.

## Counting and limits

A session counts once, the first time its span reaches the project's minimum length. The span is
the chunk's last event less the session's first recorded moment, so the minimum is measured
across every page and tab. Only a counted session is listed, readable and metered in usage. A
shorter one's chunks are saved anyway, so it opens once a later chunk takes it past the minimum,
earlier chunks included; if none does, they go at retention. `Limits`
(`internal/core/recordings/limits.go`) keeps the state in Redis:

| Key | Holds | Expires |
|---|---|---|
| `rec:first:<project>:<session>` | the session's first recorded moment; the first writer wins, since every tab writes | 48 h (`sessionKeyTTL`, the start window) |
| `rec:counted:<project>:<session>` | the counting chunk's `<stream_id>:<seq>`, so a retry of that chunk counts again instead of being stored uncounted | 48 h (`sessionKeyTTL`) |
| `rec:count:p:<project>:<period start>` | the project's counted sessions this usage period, against its cap | a day after the period |
| `rec:count:o:<org>:<period start>` | the org's counted sessions this period, against its limit | a day after the period |
| `rec:ip:<project>:<ip hash>:<hour>` | new sessions from one address this hour, against the per-IP brake (`perIPHourlyNewSessions`, 500) | 1 h |
| `rec:bytes:<project>:<day>` | bytes uploaded today, against the byte budget | 48 h (`sessionKeyTTL`) |

- **The usage period** is the org's, from its entitlement: the window `GetUsage` counts.
- **Redis can lose state.** A lost counted mark is restored from ClickHouse, which holds the
  counted chunk once it is saved, and a lost period counter is rebuilt from `recording_chunks`
  (`ReadCountedSessions`). A session whose counted chunk isn't saved yet can count twice, or be
  missed by a rebuilt counter: a few minutes' worth, or hours' worth while file storage is down.
  A rebuilt counter goes by the day a session started, so one running as the period turns can
  move to the period before. The day's bytes start again from zero.
- **Caps and limits are soft.** Sessions that reach the minimum at the same moment can overshoot
  by a few.
- **The per-IP brake** stops a flood from whoever holds a public key, and sits well above what an
  office or carrier NAT shares. The address is never stored: the key holds an HMAC of it under
  the cookieless day salt. Behind no proxy there is no client IP header, and the brake is skipped.
- **The byte budget** is four times a day's share of the cap at 2 MiB a recording
  (`dailyBytesPerRecording`, in `DailyByteBudget`). It bounds the uncounted chunks a key holder can store, which the cap
  doesn't. Bytes over budget are taken back out, so a refused upload doesn't count against a
  smaller one later.

## Dashboard

`dashboard.recordings.v1` is always mounted and project-scoped, and reads as event data
(`authz.ResourceActivity` read, so viewers can watch):

- **`GetRecordingStatus`**: whether replay is available, and if not why (`UNAVAILABLE_REASON_NO_STORAGE` or
  `UNAVAILABLE_REASON_ORG_NOT_ENABLED`). Otherwise how many sessions the project and its org counted this period,
  the org's limit, and how many of the project's came from datacenter networks.
- **`ListRecordings`**: counted sessions, newest first by first recorded moment, with filters and
  a keyset page token.
- **`GetRecording`**: a session's streams.
- **`ListRecordingChunks`**: a stream's chunks as stored, in sequence number order, paged by `page_size` (at
  most and by default 1000, `maxChunkPageSize`) and at most 4 MiB a page (`maxChunksBytes`). It
  reads each run of neighbouring chunks in a file in one go. The page token is bound to its
  session and stream, so another stream's is refused. It needs file storage, and answers
  `FAILED_PRECONDITION`, reason `RECORDING_STORAGE_NOT_CONFIGURED`, without it.

Both reads of one session answer `NOT_FOUND`, reason `RECORDING_NOT_FOUND`, until a counted chunk
of it is saved: one never recorded, one still below the minimum length and one not saved yet read
alike.
- **`EstimateRecordings`**: how many of the last 30 days' (`estimateWindow`) sessions replay could
  have recorded (`recent_session_count`): web sessions with tracking consent, not a bot's, and at least the minimum
  length by their events.

`shared.activity`'s `GetProfileSessions` sets `recorded` on a session with a counted
recording.

## Usage

`pug cron usage` counts recordings beside events: sessions whose recording counted, per project
and per day the session started, split by platform, in `web_recording_count` and
`app_recording_count` on `usage_daily` and `usage_periods` (migration 057). `GetUsage` returns
them, and nothing bills on them. [`usage.md`](usage.md) section 2.1 has how they merge with the
events' counts.

## Retention, purge and erasure

- **Retention**: 30 days (`recordings.Kept`) on every deployment, whatever `PUG_RETENTION_ENABLED` says. `pug cron
  retention` drops the tables' partitions, then deletes the files; see
  [`data-retention.md`](data-retention.md#recordings).
- **Purge**: a deleted project's files go last, on every stored day; see
  [`project-deletion.md`](project-deletion.md).
- **Erasure**: `pug cron erasure` takes every session the person recorded in, whole, files
  first, then rows; see [`erasure.md`](erasure.md), "Recordings". It finds them through their
  rows, so a chunk still waiting in NATS is `pug cron recordings`' to erase, as below.
- **A chunk saved during or after an erasure**: `pug cron recordings` checks each batch it has
  just inserted against the erasure requests. One naming a chunk's distinct id that is pending or
  processing, or that completed at or after the chunk arrived, covers it, and the job erases the
  chunk's whole session (`recordings.EraseSessions`), since `recording_sessions` folds every
  chunk's person into one row. Both jobs first write the session on the request (`session_ids`),
  which then covers the chunks of it saved later, whoever they name, by the same rule. The check
  follows the insert, so an erasure that starts after it finds the row, and one that ran whole
  before the insert shows in the check. The dashboard can show a covered session for the moment
  between the two, or until a later run if the erase fails. A failed request covers nothing, since
  reopening it erases its recordings again; nor does a pending one with no frozen ids yet, since
  its recordings go after the freeze.
- **Without file storage** nothing is saved, and recordings from when there was some stay, since
  their rows are all that show the files exist. Retention fails once one is past 30 days. A purge
  waits, naming the missing storage, and so does the erasure of a person with recordings, once
  everything else of theirs is gone.

## Running it

- **File storage.** Set every `PUG_RECORDINGS_S3_*` variable on the server, `pug cron recordings`,
  `pug cron retention`, `pug cron purge` and `pug cron erasure`: `ENDPOINT`, `BUCKET`, `ACCESS_KEY_ID` and
  `SECRET_ACCESS_KEY`, plus `REGION` (default `auto`) and `PATH_STYLE` (default false). Setting
  some but not all fails startup. Setting none turns replay off, and `GetRecordingStatus` answers
  `NO_STORAGE`.
- **Schedule `pug cron recordings`** every 5 minutes (image `cron-recordings`). Nothing else saves
  recordings, so without it none shows up and in the end the stream fills. It needs NATS,
  ClickHouse, Postgres (for the lock and the erasure requests) and file storage, and temporary
  disk for one batch: a little over 2 GB, or the stream's size if that is smaller. It runs under
  its own advisory lock and a 30m timeout, so a run that outlasts the 5 minutes makes the next one
  do nothing. Without file storage it does nothing and exits 0.
- **Size the stream** with `NATS_RECORDINGS_MAX_BYTES`, which `pug nats migrate` reads. It decides
  how long file storage can be down before uploads are refused: 1 GB holds about 3 hours at
  100,000 recordings a month. NATS sets a stream's whole size aside, and refuses one it has no
  room for.
- **Schedule `pug cron retention`.** Nothing else deletes recordings: there is no ClickHouse TTL
  and no bucket lifecycle rule.
- **A server with file storage watches both jobs**, every hour. It logs an error when a chunk has
  waited over an hour to be saved. It logs a warning and counts
  `recordings.retention_overdue_total` when a recording is older than 32 days (`overdueAfter`).
- **Locally**, `make infra` runs versitygw as the `s3` service on port 9100 with the bucket
  `pug-recordings`, and `.env.example` holds its values. `pug dev` runs no scheduled jobs, so run
  `pug cron recordings` to see a recording.

## Known limits

- **App recordings share the web's byte budget.** `DailyByteBudget` is sized for the web; app
  recordings run heavier and get their own sizing with Flutter replay.
- **`ListRecordings` aggregates all of a project's sessions on every page**, with no day bound.
  Fine at today's caps, worth a bound if projects grow large.
- **The queue is shared.** A flood of tiny chunks from one project delays everyone's recordings: a
  project's daily budget limits its bytes, not its number of chunks. Each new session id in such a
  flood also leaves a key in Redis for 48 hours.
- **`PUG_USAGE_RESCAN_DAYS` above 30** meters days whose recordings retention has deleted, and
  writes 0 over their stored recording counts; see [`usage.md`](usage.md) section 8.
