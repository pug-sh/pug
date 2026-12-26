# Session replay

> **Status: BEING BUILT.** The settings, the tables, file storage and deletion are in. Saving,
> uploads, the dashboard's reads and usage counts come next, each with its part of this page, so
> nothing records yet. Written 2026-12-08.

Session replay lets a project watch a visitor's session back. The SDK records the page,
compresses it into chunks of about ten seconds, and uploads them. pug counts each session against
the project's cap and the org's limit, and its chunks wait in NATS. Every 5 minutes a job saves
them: one file per session in S3-compatible file storage, and a row per chunk in ClickHouse.
Recordings are deleted after 30 days. The dashboard lists a project's recorded sessions and
fetches their chunks to play them. A recording shows up about 5 minutes late.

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
  migration 053's column defaults. A present message replaces all six columns, and an absent one
  leaves them.

The SDK applies the share, picking sessions at random. Triggers record a session the share
didn't pick: a rage click, a dead click, or one of up to 20 event kinds the admin names. The
server doesn't check which applied; the cap and the byte budget bound what a key holder can
store either way.

## Saving

A session's files go under `recordings/<yyyy-mm-dd>/<project_id>/<session_id>/`. The day is the
session's start in UTC, so every chunk of a session shares it across midnight, and retention and
purge delete by day prefix. `internal/deps/s3store` is the client: aws-sdk-go-v2's S3, against R2
on Pug Cloud and versitygw in dev and tests.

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
  first, then rows; see [`erasure.md`](erasure.md), "Recordings".
- **Without file storage** nothing is saved, and recordings from when there was some stay, since
  their rows are all that show the files exist. Retention fails once one is past 30 days. A purge
  waits, naming the missing storage, and so does the erasure of a person with recordings, once
  everything else of theirs is gone.

## Running it

- **File storage.** Set every `PUG_RECORDINGS_S3_*` variable on `pug cron retention`, `pug cron
  purge` and `pug cron erasure`: `ENDPOINT`, `BUCKET`, `ACCESS_KEY_ID` and
  `SECRET_ACCESS_KEY`, plus `REGION` (default `auto`) and `PATH_STYLE` (default false). Setting
  some but not all fails startup. Setting none turns replay off.
- **Schedule `pug cron retention`.** Nothing else deletes recordings: there is no ClickHouse TTL
  and no bucket lifecycle rule.
- **Locally**, `make infra` runs versitygw as the `s3` service on port 9100 with the bucket
  `pug-recordings`, and `.env.example` holds its values.
