# Session replay

> **Status: BEING BUILT.** Uploads, the dashboard's reads and usage counts come next, each with its
> part of this page. Nothing uploads yet: `sdk.recordings.v1` will. Written 2026-12-08.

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
  before the insert shows in the check. A failed request covers nothing, since reopening it erases
  its recordings again; nor does a pending one with no frozen ids yet, since its recordings go
  after the freeze.
- **Without file storage** nothing is saved, and recordings from when there was some stay, since
  their rows are all that show the files exist. Retention fails once one is past 30 days. A purge
  waits, naming the missing storage, and so does the erasure of a person with recordings, once
  everything else of theirs is gone.

## Running it

- **File storage.** Set every `PUG_RECORDINGS_S3_*` variable on `pug cron recordings`,
  `pug cron retention`, `pug cron purge` and `pug cron erasure`: `ENDPOINT`, `BUCKET`, `ACCESS_KEY_ID` and
  `SECRET_ACCESS_KEY`, plus `REGION` (default `auto`) and `PATH_STYLE` (default false). Setting
  some but not all fails startup. Setting none turns replay off.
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
- **Locally**, `make infra` runs versitygw as the `s3` service on port 9100 with the bucket
  `pug-recordings`, and `.env.example` holds its values. `pug dev` runs no scheduled jobs, so run
  `pug cron recordings` to see a recording.
