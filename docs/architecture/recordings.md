# Session replay

> **Status: BEING BUILT.** The settings and the org's limit are in. File storage, saving, uploads,
> the dashboard's reads and usage counts come next, each with its part of this page. Written
> 2026-12-08.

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
