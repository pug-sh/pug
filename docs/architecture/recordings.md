# Session replay

> **Status: THE BACKEND IS BUILT; SDK UPLOADS ARE NOT SERVED YET.** Written 2026-12-08.
> `sdk.recordings.v1` (`GetRecordingSettings` and `UploadRecordingChunk`) is built and tested but not mounted:
> serving it waits for `protocol.json` (pug#259), which lets a registered service stay
> unmounted on a server without file storage. Until then no SDK can record. Everything else below runs once
> file storage is configured.

Session replay lets a project watch a visitor's session back. The SDK records the page,
compresses it into chunks of about ten seconds, and uploads them. pug stores each chunk as an
object in S3-compatible file storage, indexes it in ClickHouse, counts it against the project's
cap and the org's limit, and deletes it after 30 days. The dashboard lists a project's recorded
sessions and fetches their chunks to play them.

## Who may record

A session records only when all three switches are on:

- **The operator's, per org.** `pug billing set <org> --recordings <n>` lets an org make `n`
  recordings per usage period across its projects, and `--recordings 0` clears it. With billing
  on, an org without one can't record. With billing off (self-hosted), every org may, with no org
  limit. The billing switch decides only whether an org may record, never what an org that may
  is told. The limit stands alone, like `--retention-days`: `set --plan free`
  without `--until` keeps it, and `pug billing clear` removes it, which turns replay off.
- **The developer's, in the SDK.** Replay is an SDK option, and the server never sees it.
- **The project admin's.** `RecordingSettings` on `dashboard.projects.v1` (`Get`, and the
  admin-only `UpdateMeta`): on or off, the share of sessions to record (default 0.1), the minimum
  length (10 s), the cap per usage period (5000), the triggers (off) and mask all text (off), as
  migration 034's column defaults. A present message replaces all six columns, and an absent one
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
- **`UploadRecordingChunk`** stores one chunk, at most 1 MiB compressed (the request's `data`
  `max_len`). A stream is one page load in one tab and a session is all of a visitor's streams;
  `sequence_number` (the `seq` column) orders a stream's chunks. Session and stream ids are UUIDs, and the session must have
  started within the last 48 hours by the server's clock (and less than 24 hours ahead of it), by
  `session_start_time`'s CEL rule. Device times are stored as sent. The handler checks, in order:
  1. **Eligibility**: the project's switch and the org's entitlement, which `Eligibility` caches
     for a minute per org. The project row comes from the API-key cache, which `UpdateMeta`
     invalidates, so a switch-off reaches the next upload. A refusal is `FAILED_PRECONDITION`,
     reason `RECORDING_UNAVAILABLE`, with one message whatever the cause.
  2. **Crawlers**, on the web only. A crawler user agent is refused with `PERMISSION_DENIED`,
     reason `RECORDING_REFUSED`. A public-key upload from a datacenter network is stored,
     flagged `bot`, and counted toward caps, limits and usage. An `X-Pug-ASN` that isn't an ASN
     is read as no header, and counts on `recordings.cdn_header_parse_failed_total`. An app
     upload skips both, since an app's HTTP client names no browser.
  3. **The day's byte budget**: `RESOURCE_EXHAUSTED`, reason `RECORDING_BUDGET_EXHAUSTED`. It
     comes before counting, so an upload it refuses spends no cap slot.
  4. **Counting** (below). A reached cap or limit, or the per-IP brake, refuses with
     `RECORDING_UNAVAILABLE`, as eligibility does, and gives the day's bytes back.
  5. **Store, then index**: the object goes to file storage, then its index record to NATS. An
     outage of Redis, storage or NATS answers `UNAVAILABLE`, so the SDK retries. A chunk that
     fails here gives back its bytes and, if it counted its session, the count, so the retry
     counts it again.

The four reasons are 112 to 115 in `proto/common/errors/v1/errors.proto`.

## Storage

One object per chunk, at `recordings/<yyyy-mm-dd>/<project_id>/<session_id>/<stream_id>/<seq>.gz`.
The day is the session's start in UTC, from `UploadRecordingChunkRequest.session_start_time`, so every chunk of
a session shares it across midnight, and retention and purge delete by day prefix. A retried
chunk overwrites its own object. `internal/deps/s3store` is the client: aws-sdk-go-v2's S3,
against R2 on Pug Cloud and versitygw in dev and tests.

## Index

`UploadRecordingChunk` publishes a `workers.recordings.v1.ChunkIndexed` record on `recordings.index`, in the
`recordings` stream. The stream's `max_age` is 720h, which purge's watch window assumes, and its
dead letters go to `dlq-recordings`. It is kept out of `events.>`, all of which `events-writer`
reads. The message id carries the counted flag, so a retry that now counts its session isn't
dropped as a duplicate of one that didn't.

The index worker (`pug worker recordings`, image `worker-recordings`, durable consumer
`recordings-index-writer-durable`) inserts each record into ClickHouse as an async insert that waits for
the flush, so it never acks a row that isn't stored. ClickHouse migration 020 holds two tables, both
partitioned by session day:

- **`recording_chunks`**: one row per chunk, a `ReplacingMergeTree(version)` ordered by
  `(project_id, session_id, stream_id, seq)`. The version keeps a counted row over an uncounted
  one in either arrival order, then the latest. Read it with `FINAL`.
- **`recording_sessions`**: one row per session, aggregated by `recording_sessions_mv` for the
  Recordings page. The view fires on every insert, while `recording_chunks` drops a duplicate
  only when parts merge, so per-chunk counts are kept per `(stream, seq)` with `maxMap` and summed
  when read. Read it with the `-Merge` functions, grouped by `(project_id, session_day,
  session_id)`.

## Counting and limits

A session counts once, the first time its span reaches the project's minimum length. The span is
the chunk's last event less the session's first recorded moment, so the minimum is measured
across every page and tab. Only a counted session is listed, readable and metered in usage. A
shorter one's chunks are stored and indexed anyway, so it opens the moment a later chunk takes it
past the minimum, earlier chunks included; if none does, they go at retention. `Limits` (`internal/core/recordings/limits.go`) keeps the state in Redis:

| Key | Holds | Expires |
|---|---|---|
| `rec:first:<project>:<session>` | the session's first recorded moment; the first writer wins, since every tab writes | 48 h (`sessionKeyTTL`, the start window) |
| `rec:counted:<project>:<session>` | the counting chunk's `<stream_id>:<seq>`, so a retry of that chunk counts again instead of being stored uncounted | 48 h (`sessionKeyTTL`) |
| `rec:count:p:<project>:<period start>` | the project's counted sessions this usage period, against its cap | a day after the period |
| `rec:count:o:<org>:<period start>` | the org's counted sessions this period, against its limit | a day after the period |
| `rec:ip:<project>:<ip hash>:<hour>` | new sessions from one address this hour, against the per-IP brake (`perIPHourlyNewSessions`, 500) | 1 h |
| `rec:bytes:<project>:<day>` | bytes uploaded today, against the byte budget | 48 h (`sessionKeyTTL`) |

- **The usage period** is the org's, from its entitlement: the window `GetUsage` counts.
- **Redis can lose state without counting a session twice.** A lost counted mark is restored
  from ClickHouse, which still holds the counted chunk, and a lost period counter is rebuilt from
  `recording_sessions` (`ReadCountedSessions`).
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
  most and by default 1000, `maxChunkPageSize`) and at most 4 MiB a page (`maxChunksBytes`). The
  page token is bound to its session and stream, so another stream's is refused. It needs file
  storage, and answers `FAILED_PRECONDITION`, reason `RECORDING_STORAGE_NOT_CONFIGURED`, without
  it.

Both reads of one session answer `NOT_FOUND`, reason `RECORDING_NOT_FOUND`, until the session has a
counted chunk: one never recorded, and one still below the minimum length, read alike.
- **`EstimateRecordings`**: how many of the last 30 days' (`estimateWindow`) sessions replay could
  have recorded (`recent_session_count`): web sessions with tracking consent, not a bot's, and at least the minimum
  length by their events.

`shared.activity`'s `GetProfileSessions` sets `recorded` on a session with a counted
recording.

## Usage

`pug cron usage` counts recordings beside events: sessions whose recording counted, per project
and per day the session started, split by platform, in `web_recording_count` and
`app_recording_count` on `usage_daily` and `usage_periods` (migration 036). `GetUsage` returns
them, and nothing bills on them. [`usage.md`](usage.md) section 2.1 has how they merge with the
events' counts.

## Retention, purge and erasure

- **Retention**: 30 days (`recordings.Kept`) on every deployment, whatever `PUG_RETENTION_ENABLED` says. `pug cron
  retention` drops the index partitions, then deletes the objects; see
  [`data-retention.md`](data-retention.md#recordings).
- **Purge**: a deleted project's objects go last, on every stored day; see
  [`project-deletion.md`](project-deletion.md).
- **Erasure**: the subject's sessions go whole, objects first, then rows; see
  [`profiles.md`](profiles.md). It finds them through their rows and, for chunks stored but not
  yet indexed, through the subject's events. An SDK that records must therefore send, as a
  recording's `session_id`, the session id its events carry.
- **A chunk indexed during or after an erasure**: the index worker checks every chunk it has just
  indexed against the erasure requests. One naming the chunk's distinct id that is pending or
  processing, or that completed at or after the chunk arrived, covers it, and the worker erases
  the chunk's whole session (`recordings.EraseSession`), since `recording_sessions` folds every
  chunk's person into one row. The check follows the insert, so an erasure that starts after it
  finds the row, and one that ran whole before the insert landed shows in the check. A failed
  request covers nothing, since its re-drive runs the recordings step again; nor does a pending
  one with no frozen ids yet, since its recordings step comes after the freeze.
- **Without file storage** retention drops the index only and warns at startup. Purge and
  erasure keep the recordings instead, since the rows are all that lead to the objects: a purge
  waits, naming the missing storage, and an erasure of a subject with recordings erases
  everything else and fails, so the worker retries it.

## Running it

- **File storage.** Set every `PUG_RECORDINGS_S3_*` variable on the server, `pug cron retention`,
  `pug cron purge`, the compliance worker and the index worker: `ENDPOINT`, `BUCKET`, `ACCESS_KEY_ID` and
  `SECRET_ACCESS_KEY`, plus `REGION` (default `auto`) and `PATH_STYLE` (default false). Setting
  some but not all fails startup. Setting none turns replay off, and `GetRecordingStatus` answers
  `NO_STORAGE`.
- **The index worker** is a deployment of its own, `worker-recordings`. It needs ClickHouse, NATS
  and Postgres (`DATABASE_URL`, for erasure requests), and file storage, to erase a session an
  erasure covers. Without storage it erases the rows and leaves the objects to retention.
- **Schedule `pug cron retention`.** Nothing else deletes recordings: there is no ClickHouse TTL
  and no bucket lifecycle rule. A server with file storage checks once a day that no recording is
  older than 32 days (`overdueAfter`), and logs a warning and counts `recordings.retention_overdue_total` when one
  is.
- **Locally**, `make infra` runs versitygw as the `s3` service on port 9100 with the bucket
  `pug-recordings`, and `.env.example` holds its values. `pug dev` runs the index worker.

## Known limits

- **App recordings share the web's byte budget.** `DailyByteBudget` is sized for the web; app
  recordings run heavier and get their own sizing with Flutter replay.
- **`ListRecordings` aggregates all of a project's sessions on every page**, with no day bound.
  Fine at today's caps, worth a bound if projects grow large.
- **A failed counter increment after the counted mark is set runs the period counter one
  short**: the retried chunk is counted without incrementing it. Caps are soft, and `GetUsage`
  counts from ClickHouse, not from the counter.
- **`PUG_USAGE_RESCAN_DAYS` above 30** meters days whose recordings retention has deleted, and
  writes 0 over their stored recording counts; see [`usage.md`](usage.md) section 8.
