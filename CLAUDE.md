# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Pug is an events ingestion platform built with Go, using PostgreSQL, ClickHouse, and NATS for data storage and messaging. It also provides push notification capabilities (campaigns, delivery, devices).

## Build & Run Commands

```bash
# Build the Go binary, bin/pug, which has the whole CLI
make build

# Also build every standalone binary (bin/pug-server, bin/pug-cron-*, ...)
make build-all

# Run tests
make test

# Start dev infrastructure (PostgreSQL, NATS, ClickHouse)
make infra

# Stop infrastructure
make infra-down

# OTLP collector + HyperDX (optional; for telemetry export)
make clickstack

# Run database migrations (Postgres, NATS, ClickHouse; per-store: pug postgres|nats|clickhouse migrate)
./bin/pug migrate

# Rebuild the 30-minute event rollup from scratch (docs/architecture/utc-rollup.md),
# as migration 019 builds it on `pug migrate`: creates its MV with a cutover on
# insert_time 30s ahead by ClickHouse's clock, waits until 2m past it, backfills
# every earlier row one UTC month at a time, and renames the MV last, which marks
# the build finished. A database with no events and no insert running gets the MV
# with no cutover and no wait, if its user can read system.processes. Refuses a
# built or half-built rollup unless given --truncate, which needs
# PUG_ROLLUP_30M_ENABLED off on every server and on `pug scheduler`, or `pug cron tiles`
# and `pug cron weekly`, until it has finished, and no other build running. A server
# started with the setting on and no finished MV warns and serves without it.
./bin/pug clickhouse rebuild-rollup [--truncate] [--max-memory-usage <bytes>]

# List where either event rollup counts something else than events holds, mostly events
# that reached pug twice, and with --apply correct it while servers go on reading
# (docs/architecture/clickhouse.md, "Repairs"). Without --project it leaves out a month of
# a project that would lose more than half of its events. --apply takes the lock of
# `pug cron repair-rollups`.
./bin/pug clickhouse repair-rollups [--project <id>] [--event <kind>] [--from <day>] [--to <day>] [--apply]

# Build the demo project for local dev (docs/architecture/demo.md). Resets Postgres +
# ClickHouse, then writes the demo's last months up to now. --months (1 to 6, 2 unless
# given) says how long a new demo's history is. --no-reset deletes nothing: it brings
# the demo up to now, or builds the new one beside an old one.
./bin/pug seed

# Start development server + workers together. A small self-hosted install runs this too,
# as `pug start` from the image with the whole CLI (ghcr.io/pug-sh/pug), beside
# `pug scheduler`. It exits 1 when a part of it fails. PUG_PROFILES_ENABLED=false (true
# unless set) leaves out the three profile workers, and has the server refuse `identify`
# (sdk.profiles.v1 unmounted), which only they carry out.
./bin/pug dev

# Start server only
./bin/pug server

# Start individual workers
./bin/pug worker events
./bin/pug worker profile identify
./bin/pug worker profile alias
./bin/pug worker profile upsert

# Every scheduled job in one process, for whoever would rather not schedule each
# `pug cron <job>` below. Pug Cloud runs a CronJob per job, and self-hosters this (image
# `scheduler`, cmd/scheduler), so read "Nothing else schedules it" below as "nothing but
# this". A job runs on its own timer, and only when its feature is on, the two billing
# jobs included. At start it prints which jobs are on, and why the others are off.
# PUG_USAGE_METERING_ENABLED, PUG_TILE_REFRESH_ENABLED and PUG_IDEA_TESTS_ENABLED (true
# unless set; only the scheduler reads them) turn off the three jobs with no other switch.
# purge, erasure and expired-tokens always run. /readyz on PUG_WORKER_HEALTH_ADDR answers
# 503, naming the jobs, while a job's last pass failed. A new job needs a row in
# internal/app/scheduler/jobs.go, or a test fails.
./bin/pug scheduler

# One event usage metering pass, then exits: uniqExact(event_id) per (project,
# day) in ClickHouse, stored in Postgres so the dashboard's headline total is a
# single-row lookup. Deployed as a k8s CronJob (image `cron-usage`, cmd/cron/usage); there
# is no long-running meter, so the cadence is the CronJob's schedule, or hourly in
# `pug scheduler`. Runs under a pg_try_advisory_xact_lock so an overrunning pass
# can't double-meter (the lock tx disables idle_in_transaction_session_timeout, or
# it would be dropped mid-pass), and exits non-zero when the pass failed (a CronJob's only
# success signal), with two deliberate exceptions that exit 0: lock contention,
# and a read the pass cannot trust (empty over live projects' stored days, or naming no project
# Postgres knows), which refreshes nothing and lets the stamp go stale instead.
# The pass is bounded by its own 30m timeout, not only the CronJob's
# activeDeadlineSeconds, since a hang would hold the lock and turn every later run
# into a green no-op. "Once a day" job state lives in the shared cron_state table,
# not memory, so a fresh process doesn't redo the full recompute and prune every
# run.
# Nothing schedules it implicitly: not `pug server`, not `pug dev`; skip it and
# GetUsage reports "never metered" (absent usage_computed_at) rather than a zero
# it has no basis for. Ingestion never consults it. With billing on it is not
# optional: the billing meter bills from its day cells, and refuses to (exiting
# non-zero) while their newest usage_computed_at is absent or over 3h old.
./bin/pug cron usage

# One billing meter pass, then exits: each live subscription's per-tier usage for its
# current provider period, summed from the day cells `pug cron usage` writes, is
# stated to Dodo's `max` meters (one per tier), and Dodo bills it at the rates on its
# product. It also reads each product's price back (the catalog's and each live
# deal's) into billing_product_prices, which GetBillingStatus prices the stated
# tiers at; no person writes a price. Deployed as an hourly CronJob (image
# `cron-billing-meter`, cmd/cron/billing-meter), a standalone binary like
# billing-reconcile. Never states past a period's nominal end (Dodo renews about an
# hour late, and a held subscription freezes its period); writes its ledger row
# BEFORE each ingest so the ledger never understates what Dodo holds. A repeat is
# inert because every meter takes the max (pug does not rely on Dodo deduplicating
# event ids) and an ingest Dodo answers with ingested_count 0 is read back before it
# counts. A period follows the days the subscription before it was seen live
# (`summed_through`), so a cutover or re-subscription never re-bills a day. Exits 0
# when nobody is paying (billing off, or no live subscription); with a subscriber,
# exits non-zero on stale usage counts (over 3h, stating nothing), on billing on
# without a metering provider, and on a catalog product that would bill a tier
# wrongly. A live deal's product found so only loses its stored price; reconcile
# is what reports it. `make build-all` builds it.
./bin/pug-cron-billing-meter

# One pass erasing deleted projects, then exits (docs/architecture/project-deletion.md).
# Deployed as a k8s CronJob every 5 minutes (image `cron-purge`, cmd/cron/purge),
# under its own advisory lock and a 3m timeout. Nothing else schedules it: without
# it a deleted project stays hidden with its data in place.
./bin/pug cron purge

# One pass carrying out data erasure requests, then exits (docs/architecture/erasure.md).
# Deployed as a k8s CronJob every 5 minutes (image `cron-erasure`, cmd/cron/erasure),
# under its own advisory lock and a 3m timeout. It freezes new requests, queues their
# ClickHouse deletes in batches, and completes the requests whose rows are gone, after
# deleting from Redis their project's stored dashboard answers that can hold personal
# data (so it needs REDIS_URL). Nothing else schedules it:
# without it a request stays pending, and a server that starts while one has waited
# an hour logs an error. A request takes two runs at least, since a pass checks what
# is done before it queues: locally, run it until the request is COMPLETED.
./bin/pug cron erasure

# One retention pass, then exits (docs/architecture/data-retention.md). Deployed as
# a daily k8s CronJob (image `cron-retention`, cmd/cron/retention), under its own
# advisory lock and a 30m timeout, with the server's billing config so both resolve
# every org's length alike. It moves each org's retention_state on (a shorter
# length waits 30 days), then deletes ClickHouse event history before each org's
# cut, a whole month at a time. Each run also deletes session replay recordings past
# 30 days, or past the org's own longer length (`pug billing set --recordings-days`),
# whatever the setting says, so a deployment with recordings storage must schedule it.
# PUG_RETENTION_ENABLED off (the default) only logs the events it would delete.
# Nothing else schedules it.
./bin/pug cron retention

# One pass saving the session replay chunks that wait in NATS, then exits
# (docs/architecture/recordings.md). Deployed as a k8s CronJob every 5 minutes (image
# `cron-recordings`, cmd/cron/recordings), under its own advisory lock and a 30m
# timeout. It writes one file per session to file storage and a row per chunk to
# ClickHouse, a batch at a time (PUG_RECORDINGS_BATCH_MAX_BYTES, 2 GB unless set, which
# its temporary disk must hold), and erases what an erasure request covers. A batch
# leaves NATS only once it is saved, so the next run repeats one that failed. Without
# PUG_RECORDINGS_S3_* it does nothing. Nothing else schedules it: without it no
# recording shows up and the stream fills, and a server with storage logs an error
# once a chunk has waited an hour.
./bin/pug cron recordings

# One pass deleting expired refresh and email-action tokens, then exits. Deployed
# as a daily k8s CronJob (image `cron-expired-tokens`, cmd/cron/expired-tokens),
# under its own advisory lock and a 5m timeout. A row goes only once expires_at
# passes, used or revoked alike, so a replayed refresh token still revokes its
# family for the token's whole 90 days. It also deletes MCP grants that are
# revoked, never exchanged in time, or out of tokens, and their token rows with
# them, expired or not. Nothing else schedules it.
./bin/pug cron expired-tokens

# One affiliate reporting pass, then exits.
# Deployed as an hourly k8s CronJob (image `cron-affiliates`, cmd/cron/affiliates),
# under its own advisory lock and a 10m timeout. Exits 0 while neither
# PUG_ENDORSELY_API_SECRET nor PUG_ENDORSELY_ORG_ID is set; one alone fails. It
# reports each new referral's sign-up to Endorsely as a lead, then each succeeded
# Dodo payment once: the row is claimed before the call, and a payment whose
# answer was lost goes `unknown`, fails every pass, and holds all payments until
# an operator resolves it; a refusal fails only the pass that got it, and waits
# for `pug affiliates retry`. Without the billing variables it reports leads only, and
# fails while a referred org has a subscription. Nothing else schedules it.
./bin/pug cron affiliates

# One pass keeping slow dashboard tiles' stored answers recent, then exits.
# Deployed as a k8s CronJob every 5 minutes (image
# `cron-tiles`, cmd/cron/tiles), under its own advisory lock and a 4m30s timeout, with
# the servers' PUG_ROLLUP_30M_ENABLED so both read the same tables, and their
# PUG_INSIGHTS_MAX_MEMORY_USAGE so both allow a query the same memory. It runs one query
# at a time on a quarter of ClickHouse's cores and rests three times as long as each
# took. It runs only what saved tiles ask and what once took over 3s, got no turn or
# ran out of time, so it does nothing until a client sends `max_age` or opens a public
# link. Nothing else schedules it: without it a stored answer is refreshed when someone
# opens the board.
./bin/pug cron tiles
# One burst-notes pass, then exits (docs/architecture/annotations.md). Deployed as a
# k8s CronJob every 5 minutes (image `cron-bursts`, cmd/cron/bursts), under its own
# advisory lock and a 3m timeout. It reads the last 30 minutes of web page views,
# finds a browser setup whose new visitors exceed its busiest half hour of the week
# before by at least 50, an excess that makes up at least half of the project's
# jump over its median half hour, and writes it as a chart note, extended while the
# burst lasts. PUG_BURST_NOTES_ENABLED off (the default) only logs what it would
# note. Each project's baseline scan runs under PUG_BURST_SCAN_MAX_MEMORY_USAGE (4 GiB
# unless set): a scan past it fails its project alone, and the job exits non-zero.
# Nothing else schedules it.
./bin/pug cron bursts

# One notes pass, then exits (docs/architecture/notes-pass.md). Deployed as a k8s
# CronJob every 5 minutes (image `cron-notes`, cmd/cron/notes), under its own
# advisory lock and a 3m timeout. It writes chart notes about each project's own
# traffic and new versions from seven sources, each behind its own switch: a referrer
# that brings far more visitors than usual (PUG_TRAFFIC_SOURCE_NOTES_ENABLED),
# visitors that fall far below usual for two days (PUG_TRAFFIC_GAP_NOTES_ENABLED), a
# milestone such as the project's best day yet (PUG_MILESTONE_NOTES_ENABLED), a new
# page that drew 15 or more visitors on a day of its first week
# (PUG_PAGE_LAUNCH_NOTES_ENABLED), new content in an app, such as a film, that drew at
# least a quarter of its usual visitors on a day of its first week
# (PUG_CONTENT_LAUNCH_NOTES_ENABLED), a share of cookieless visitors that moved far
# (PUG_COOKIELESS_SHIFT_NOTES_ENABLED), and a new version that `pug cron releases`
# found (PUG_RELEASE_NOTES_ENABLED, which the servers read too: explain_change names
# versions only while it is on). A source switched off only logs what it would note.
# Nothing else schedules it.
./bin/pug cron notes

# One pass of alert emails, then exits (docs/architecture/alerts.md). Deployed as a
# k8s CronJob every 5 minutes (image `cron-alerts`, cmd/cron/alerts), under its own
# advisory lock and a 3m timeout. It emails a project's people once about each new
# traffic gap note, and about a traffic source note while that source still sends
# visitors, at most twice in 24 hours. It also sends the weekly email, about the
# weeks `pug cron weekly` stored. Each kind has its own setting,
# PUG_ALERT_EMAILS_ENABLED, PUG_TRAFFIC_SOURCE_EMAILS_ENABLED and
# PUG_WEEKLY_EMAILS_ENABLED; off (the default), it only logs what it would email.
# Nothing else schedules it.
./bin/pug cron alerts

# One pass working out last week for the weekly email, then exits
# (docs/architecture/alerts.md). Deployed as a k8s CronJob every 15 minutes (image
# `cron-weekly`, cmd/cron/weekly), under its own advisory lock and a 10m timeout,
# with the servers' PUG_ROLLUP_30M_ENABLED and PUG_INSIGHTS_MAX_MEMORY_USAGE, so that
# it counts as their charts do.
# From Monday 8:00 AM to Tuesday 2:00 PM by a project's clock, it stores once how
# its last week went, if someone there turned the weekly email on. `pug cron alerts`
# emails it, unless the week was quiet. PUG_WEEKLY_EMAILS_ENABLED off (the default),
# it does nothing. Nothing else schedules it.
./bin/pug cron weekly

# One pass that looks for new versions of projects' websites and apps, then exits
# (docs/architecture/releases.md). Deployed as a k8s CronJob every 15 minutes (image
# `cron-releases`, cmd/cron/releases), under its own advisory lock and a 10m timeout.
# It reads the front pages of the projects' busy sites as PugBot, and only stores what
# it finds. PUG_RELEASE_READER_ENABLED off (the default), it does nothing at all.
# Nothing else schedules it.
./bin/pug cron releases

# One pass testing projects' ideas on what people did, then exits
# (docs/architecture/ideas.md). Deployed as an hourly k8s CronJob (image `cron-ideas`,
# cmd/cron/ideas), under its own advisory lock and a 45m timeout, with the servers'
# PUG_INSIGHTS_MAX_MEMORY_USAGE so that both allow a query the same memory. A project
# has its turn once a day, in the first run after its own midnight, and what it is trying
# is looked at then too. Once a week pug also looks there for ideas by itself, unless
# PUG_IDEA_SEARCH_ENABLED is false. It runs one query at a time, on a quarter of
# ClickHouse's cores. Only `pug scheduler` has a switch for it. Nothing else schedules it:
# without it an idea is tested only when someone asks, and the page says so.
./bin/pug cron ideas

# One pass calling the proxies on customers' own sites and the names on their domains,
# then exits (docs/architecture/own-domain.md). Deployed as a k8s CronJob every 5 minutes
# (image `cron-endpoints`, cmd/cron/endpoints), under its own advisory lock and a 4m
# timeout. It has people emailed when one begins to work, stops or works again, and has
# Cloudflare delete the names that nobody needs any more. It needs the servers'
# PUG_JWT_SECRET_KEY, or each one would seem to lead to another pug, and their PUG_NAMES_
# settings, or it leaves names alone. While nothing is due it needs only Postgres. `pug
# scheduler` runs it too. Nothing else schedules it: without it a proxy or a name is
# called only when someone asks, Settings promises no email, and a deleted project's names
# stay at Cloudflare.
./bin/pug cron endpoints

# One pass telling one of this server's projects about pug's own customers, then exits
# (docs/architecture/self-analytics.md). Deployed as a k8s CronJob every 5 minutes (image
# `cron-self-analytics`, cmd/cron/self-analytics), under its own advisory lock and a 3m
# timeout. It reads what pug stores anyway and sends an event about each thing once, the
# past included, to the project that PUG_SELF_ANALYTICS_PROJECT_ID names. Empty (the
# default), it does nothing. Nothing else schedules it.
./bin/pug cron self-analytics

# One pass correcting both event rollups for the last 30 days, then exits
# (docs/architecture/clickhouse.md, "Repairs"). Deployed as an hourly k8s CronJob (image
# `cron-repair-rollups`, cmd/cron/repair-rollups), under its own advisory lock and a 45m
# timeout. After its first, a pass looks only at what got events since the last one that
# worked. It leaves a rollup alone while it is rebuilt or ClickHouse deletes from it or from
# events. PUG_ROLLUP_REPAIR_ENABLED off (the default), it does nothing. Nothing else
# schedules it.
./bin/pug cron repair-rollups

# The demo, a made-up pet shop (docs/architecture/demo.md). Gated by PUG_DEMO_ENABLED
# everywhere: when off (default), `pug dev` skips it and the standalone `pug worker
# demo` idles, so that a k8s Deployment doesn't restart-loop on exit. On a fresh DB it
# creates the demo's accounts, org and project, writes six months of history, and then
# plays on in real time. One process at a time writes the demo, under an advisory lock
# on a Postgres connection of its own, so no pooler in transaction mode. It writes
# straight to ClickHouse, without NATS, so it depends on no other worker. Deleting the
# demo project (`pug projects delete`) has it build a new one. Beside a demo from before
# v0.0.108 it builds the new one too, and the old one stays until somebody deletes it.
./bin/pug worker demo

# Operator CLI for org domains. Postgres only; settings stay the org admins' choice,
# except `unenforce`. `verify` marks a domain verified without DNS, `show` lists
# every org that added it, and `release` drops one org's claim. `unenforce` turns
# Require SSO off in every org: the way back when SSO breaks and nobody on the
# domain can sign in.
./bin/pug domains verify <org-id> acme.com
./bin/pug domains show acme.com
./bin/pug domains release <org-id> acme.com
./bin/pug domains unenforce acme.com

# Operator CLI for project deletion: what an admin's delete does, without the
# admin check (docs/architecture/project-deletion.md). An id with no projects row,
# such as a project deleted before deletions were recorded, only gets a
# project_deletions row with no org, so the purge job erases its ClickHouse rows
# and counts no usage. Re-running changes nothing while the deletion is open, and
# reopens a done one.
./bin/pug projects delete <project-id> --actor <who>

# Operator CLI for events that never reached ClickHouse
# (docs/architecture/ingestion.md). `failed` lists the batches the events worker gave up
# on, from NATS alone, or describes the one with a number. `restore` waits for the worker,
# looks each event up in ClickHouse, sends the missing ones back to the worker, and clears
# the DLQ of what is stored then. It looks at the whole DLQ, at the numbered batches, or
# with --since at every batch accepted since then. It leaves out deleted projects and
# erased people, holds the lock of `pug cron erasure`, and sends no more once none of the
# first 10 batches arrives, so fix the cause first. It can be stopped and run again.
# --dry-run only compares.
./bin/pug events failed [<batch>]
./bin/pug events restore [<batch>...] [--since <time> [--until <time>]] [--dry-run]

# Operator CLI for changes to people that were never stored (docs/architecture/profiles.md,
# "Changes that fail"). `failed` lists the messages the profile workers gave up on, from
# NATS alone, or describes the one with a number. `restore` sends the workers what is still
# true of each and missing in Postgres or ClickHouse, and clears the DLQ of what is stored
# then. To know what was set again since, it reads the `profiles` stream from the oldest of
# the messages on, or all of it for an alias. It leaves out deleted projects and erased
# people, holds the lock of `pug cron erasure`, and sends no more once none of the first 10
# messages arrives, so fix the cause first. It can be stopped and run again. --dry-run only
# compares.
./bin/pug profiles failed [<message>]
./bin/pug profiles restore [<message>...] [--dry-run]

# Operator CLI for somebody who objects to events about their use of pug
# (docs/architecture/self-analytics.md). Postgres only. `opt-out` stops them for one
# account, the dashboard's own included, and prints the call that erases those sent
# before. `opt-in` takes it back; what happened in between stays untold.
./bin/pug customers opt-out <email> --actor <who>
./bin/pug customers opt-in <email>

# Operator CLI for the affiliate program. Postgres only. `show` prints an org's
# referral and reported payments, or with no org every unknown payment; `resolve`
# settles an unknown one after an operator looked for it in Endorsely, and the
# payment's row keeps --actor; `retry` sends every refused lead and payment again,
# once the cause is fixed.
./bin/pug affiliates show [<org-id>]
./bin/pug affiliates resolve <provider-payment-id> --sent|--resend --actor <who>
./bin/pug affiliates retry

# Operator CLI for retention. An org that stops paying keeps its paid length until
# this starts the 30-day wait to free's. Refuses an org that still pays or has
# nothing waiting.
./bin/pug retention expire <org-id> --actor <who>

# Operator CLI for the entitlement store: the ONLY writer of
# billing_entitlements, and the reason that table is usable rather than
# decorative. Postgres only: no payments provider is contacted and no price is
# ever written here (what a negotiated deal is charged lives in the provider;
# --note is where an operator writes it down). Ungated by PUG_BILLING_ENABLED,
# so a deployment can be prepared before the switch goes on; the flag decides
# only how `show` reports the RESOLVED half.
# `show` prints the resolved entitlement AND the stored row beneath it, because
# the interesting bugs live in the gap: a lapsed deal's allowance is invisible in
# the resolved answer and still carries onto the next `set`.
./bin/pug billing show <org-id> [--history]

# `set` merges the flags given over whatever is stored: an omitted override flag
# KEEPS the stored value (the common re-set is a renewal on unchanged terms) and
# its empty value (--events 0, --retention-days 0, --name "", --anchor-day 0,
# --until "", --provider-product "") clears it.
# --plan is free or custom only: a usage plan is held only through a
# subscription, so its slug is refused. Making a deal requires --provider-product
# (the deal's Dodo usage product) and a product requires custom; the guard checks
# the merged row, so re-setting an existing deal needs no flag. set pins a deal to
# the plan current when its product is set, never a flag; a renewal on the same
# product keeps the pin, and `show` prints it. --events is the deal's free
# allowance, optional (--events 1 for a deal that charges from the first event;
# --events 0 is refused on a deal, since clearing it would fall back to its base
# plan's allowance). --until is INCLUSIVE of the day given; the stored instant is
# the following midnight, and `show` prints both. Setting free with no --until
# clears the contract, the overrides it gated and any product. With a real
# --until it is a comp and keeps the overrides; on custom an empty --until clears
# only the contract. --retention-days is gated by nothing: it applies billing on
# or off, with or without a deal, and only --retention-days 0 or `clear` removes
# it. --recordings is how many session replay recordings the org may make per
# usage period, and --recordings-days how long they are kept (30 or more). Both are
# terms like --events: on custom they apply while the deal's subscription is live,
# on free through --until, and free with no --until drops the ones not given again.
# Without them an org gets what every org does: FreeRecordings (plans.go; 0, so with
# billing on it can't record) and 30 days. Every write is attributed to --actor and
# appended to the org's history in the same transaction.
./bin/pug billing set o_2f9k --plan custom --provider-product prod_2f9k \
                             --events 5000000 --retention-days 2555 --name "Acme Enterprise" \
                             --until 2027-01-01 --note 'INV-123' --actor "ops/INV-123"

# clear deletes the row, returning the org to the free allowance and to the
# recordings every org gets. Refused while a live CUSTOM subscription maps its
# renewals through that row's product: deleting it would strand a deal that is still
# being charged. set refuses leaving custom, or swapping the product, under one for
# the same reason.
./bin/pug billing clear <org-id> --actor <who>

# SDK release checks (docs/architecture/sdk-compat.md). Not a deployed binary: each SDK
# repository runs it through .github/actions/sdk-check-start and sdk-check-finish. proxy
# records an SDK's check script against a server (hosted by default) until SIGTERM or
# SIGINT, then writes the capture, and in a main run answers the two profile erasures
# itself, since only release and backfill runs erase; verify checks it, reading back from the
# server it was made against; scrub deletes capture.json and readable.json when they may
# hold an API key and exits 0 only when the directory is safe to keep. proxy, verify and
# scrub read the CI project's keys from PUG_CHECK_PUBLIC_KEY and PUG_CHECK_PRIVATE_KEY,
# never from flags.
go build -o bin/sdkcheck ./cmd/sdkcheck
./bin/sdkcheck runid
./bin/sdkcheck proxy --dir D --sdk S --version V --proto-commit C --run-id R --mode M [--upstream URL]
./bin/sdkcheck verify --dir D --descriptors F --mode main|release|backfill [--read-url URL]
./bin/sdkcheck scrub --dir D
./bin/sdkcheck readable --dir D

# A local pug for SDK check scripts: the real server and workers on the test containers,
# until interrupted. It prints PUG_CHECK_UPSTREAM and the two keys to export.
go test ./internal/sdkcompat -run TestDevStack -dev-stack -timeout 0 -v
```

Environment variables are documented in `.env.example`. **Telemetry export is auto-detected** (decided once on first `SetupSDK` in server/workers): if any standard OTLP endpoint var is set (`OTEL_EXPORTER_OTLP_ENDPOINT`, or a per-signal `OTEL_EXPORTER_OTLP_{TRACES,METRICS,LOGS}_ENDPOINT`), pug exports via OTLP (`otelslog`; needs a collector, e.g. `make clickstack`); otherwise it falls back to application logs as text on stdout with noop trace/metric export (use for deploys without a collector). There is no `PUG_OTEL` switch, and a present-but-blank endpoint counts as unset. Set `OTEL_SERVICE_NAME` when exporting via OTLP.

### Code Generation

```bash
# Generate sqlc queries (after modifying SQL files)
make sqlc

# Generate protobuf code (after modifying .proto files)
# Runs three buf plugins: protoc-gen-go, protoc-gen-connect-go, and
# protoc-gen-mcp (an in-repo wrapper, cmd/protoc-gen-mcp, that adds editions
# support to redpanda-data/protoc-gen-go-mcp, which upstream
# lacks). The MCP plugin emits a `<pkg>mcp` subpackage for every proto package (buf
# has no per-plugin path filter, so every proto is fed to it); only the shared
# projects/dashboards/annotations/alerts/goals/ideas/trackinghealth/insights/findings/activity/profiles
# packages are linked into the /mcp endpoint (see MCP subsystem), the rest go unused. An RPC's
# leading comment becomes its MCP tool description; for those services a proto comment
# is shipped to the model, so treat it as runtime behavior. Delete the wrapper and
# point buf at upstream once it declares editions.
# make rpc first runs cmd/protocol (`make protocol`). It digests each SDK-facing
# package's contract and writes protocol.json and
# proto/public/protocol/v1/table.proto, raising a package's minor by one against
# protocol.json at the merge base with origin/main. Run `git fetch origin main`
# first, or the minors count from a stale base and CI's drift check fails.
make rpc

# Generate templ email templates (after modifying .templ files)
make templ

# Lint Go code. `lint` is the full sweep and what CI gates on; the tree is clean,
# so a finding anywhere fails. There is deliberately no diff-scoped variant: a
# --new-from-* filter still analyzes every package (so it is not faster) while
# hiding a regression on a line the branch did not touch, e.g. adding an enum
# member never touches the switch that must name it.
# `lint` first runs `lint-conventions`, which is internal/lint,
# the pug-specific analyzers and checks that no off-the-shelf linter covers.
# They are written as Go tests because they need a typed package load, but they
# are gated as a lint: a violation is a style failure, so `make test` and
# `make cover` skip the package (`TEST_PKGS`); only a `go test` pattern that
# matches it, such as `./...`, runs it otherwise. Its `deadcode` check runs
# `deadcode -test`: a function no binary or test reaches fails the lint unless
# `knownFindings` pins it as parked work. Its `unreferenced` check does the same
# for what deadcode skips: an exported constant, variable, type or untagged
# field, or a sqlc query, that no binary or test names (a const block counts as
# one). `vuln` is
# govulncheck, which is reachability-gated: a vulnerable module stays green
# until something calls into it.
make lint
make lint-conventions
make vuln

# Lint proto files
make lint-proto
```

## Architecture

### Backend (Go)

The backend follows a layered architecture with Connect RPC (HTTP/2):

- **`internal/app/`** - CLI entry points using Cobra, split by feature (server, workers, dev, migrate)
  - `server/rpc/` - RPC handlers that map proto services to business logic
  - `workers/campaigns/`, `workers/devices/`, `workers/profiles/`, `workers/events/`, `workers/scheduler/` - NATS message consumers
- **`internal/core/`** - Business logic layer with service and repo per domain (auth, campaigns, delivery, devices, orgs, profiles, projects)
- **`internal/gen/`** - Generated code (do not edit manually)
  - `proto/` - Generated from .proto files via buf
  - `repo/dbread/`, `repo/dbwrite/` - Generated from SQL via sqlc

### Database Pattern

PostgreSQL uses read/write separation:

- Queries in `schema/postgres/queries/read/` generate to `internal/gen/repo/dbread/`
- Queries in `schema/postgres/queries/write/` generate to `internal/gen/repo/dbwrite/`

**sqlc conventions**:

- Query names: PascalCase with uppercase `ID` (e.g., `GetCampaignByID`, `GetProjectsByOrgID`)
- SQL syntax and identifiers: lowercase (e.g., `select * from campaigns where project_id = @project_id`)
- Partial updates: use `coalesce(nullif(@field::text, ''), field)` to preserve existing values when empty. Without the cast sqlc generates an `interface{}`, which the `pgtype` lint fails
- A value that can be null is a `pgtype` value (`postgres.NewText`, `postgres.NewOptionalText`, ...), or for jsonb a map or bytes, never a pointer or a `sql.Null*`. The `pgtype` lint checks what sqlc generates, and what code outside tests hands to pgx or scans from it

### Testing

Integration tests run against real Postgres/ClickHouse/NATS/Redis via testcontainers (`internal/testutil`). **Containers are shared, never per test**, started lazily on the first `Setup*` call. Postgres and ClickHouse are shared by **every package of one `go test` run**: `runScopedName` names them after testcontainers' session ID (one per `go test` process), so the first package creates each and the rest reuse it, and Ryuk reaps them once no package has held one for `ryukGrace` (3m): at the end of the run, or mid-run after a gap that long, and the next package then starts fresh ones. NATS and Redis have no per-test namespace that survives concurrent packages, so each package keeps its own. Isolation is per-test but comes from a namespace inside the shared container, never from a fresh container:

- **`SetupPostgres`**: migrations run **once per run** into a `pug_template` database, under an advisory lock so concurrent packages wait for the first instead of racing it, and marked with a digest of the migration files so a server reused by a later run rebuilds a stale one; each test gets its own DB via `create database ... template pug_template` (milliseconds, vs seconds for a container start + migration run). `sealTemplate` bars connections to the template afterwards, because `CREATE DATABASE ... TEMPLATE` fails while any session is attached to the source. The server is shared, so anything server-wide a test reads (`pg_locks`, `pg_stat_activity`) must be scoped to `current_database()`, and its `max_connections` is raised to 1000, about 40 packages at their 24-backend ceiling.
- **`SetupClickHouse`**: ClickHouse has no `TEMPLATE`, so migrations run **once per package** into its own `pug_template_<xid>` database and each test gets a fresh database that replays that template's final schema (its `create_table_query` rows, tables before views), which takes milliseconds where rerunning the migrations takes over a second. Replay then waits out each refreshable view's first refresh, which fires on creation and would replace a target the test had already written to. System-table reads must filter `database = currentDatabase()`.
- **`SetupClickHouseIST`**: `SetupClickHouse` on a second server running in Asia/Kolkata (`NonUTCServerTimeZone`), for tests of what a zone-less date expression does on a server whose zone isn't UTC. `session_timezone` cannot stand in: it moves `now()` and literals but not how a zone-less column such as `occur_time` is read.
- **`SetupNATS`**: JetStream has no per-test namespace, so each call drops every stream (which drops its consumers' ack state too) and recreates them from `schema/nats/*.yaml`.
- **`SetupRedis`**: each test gets one of the 16 logical databases, flushed on entry and exit.

Every package calling a `Setup*` helper **must** declare `func TestMain(m *testing.M) { testutil.Main(m) }`; `TestSetupCallersWireMain` fails if a package forgets. `Main` **force-enables testcontainers' Ryuk reaper**, overriding a `~/.testcontainers.properties` that disables it, because Ryuk is what reaps every container of the run: the run-shared ones no package owns, the per-package ones (`release` leaves them to it, since a graceful stop costs seconds at the end of each package), and whatever a panicking test, an expired `-timeout` or a Ctrl-C leaves behind when `m.Run` never returns. `Main`'s own teardown only closes the package's pools and drops its ClickHouse template. Export `TESTCONTAINERS_RYUK_DISABLED=true` explicitly to opt back out (Ryuk cannot drive every Docker setup); every package then starts its own Postgres and ClickHouse and kills its containers in `Main`, and an abnormal exit leaks them. A failed container start is deliberately **not** memoized (`lazyContainer.get`): starts time out when the Docker daemon is saturated, and caching that error would fail every remaining test in the package against a stale message.

Every helper hands out an **empty** namespace, so a test may still assume an empty database; that part of the contract did not change. What the shared container newly forbids is **concurrency**: a package calling a `Setup*` helper must not call `t.Parallel()`. Postgres and ClickHouse would survive it (each test holds a private database), but `SetupNATS` rebuilds streams container-wide and `SetupRedis` recycles its 16 indexes with a flush on entry, so a concurrent test gets its state deleted mid-run, and then either fails somewhere unrelated or passes having asserted over nothing. `TestSetupCallersDoNotUseParallel` fails the build on one. For the same reason a client or goroutine must not outlive the test that created it: the next `Setup*` reclaims the namespace. `go test -short ./...` skips every container test for fast unit-only feedback.

### Org Hierarchy

- **Org** is the top-level entity. Each customer belongs to one or more orgs via `org_members` (role: `ORG_ROLE_ADMIN` | `ORG_ROLE_MEMBER` | `ORG_ROLE_VIEWER`).
- **Projects** belong to an org (`org_id`). A project is always created within an org context.
- **Invitations** (`org_invitations`) are pending membership records that expire after 7 days and transition from `INVITATION_STATUS_PENDING` to `INVITATION_STATUS_ACCEPTED`. The redeemable invite secret is stored only as a hash in `email_action_tokens` (`purpose = emailaction.PurposeOrgInvite`, value `"org_invite"`, deliberately distinct from the auth login purpose `emailaction.PurposeMagicLink` / `"magic_link"` so that issuing or superseding a passwordless login link, which invalidates active tokens by `(email, purpose)`, can never consume a pending invite token); `org_invitations.token` is a non-redeemable storage value (rotated on resend via `RefreshOrgInvitationDelivery`) and is never returned by any RPC. Expiry is checked at accept time, not via a status transition. `ResendInvite` rotates the storage token, refreshes `expires_at`, invalidates any prior `email_action_tokens` for the invitation, and issues a fresh redeemable token. It does **not** change `status`; only acceptance flips PENDING to ACCEPTED. Acceptance for a customer who is **already** a member still flips `status` to ACCEPTED (and returns `ErrAlreadyMember`) rather than leaving a stranded PENDING row whose token has been consumed. Resends are capped at `maxInviteSendsPerWindow` (10 per rolling `inviteSendWindow` of 24h, counting the original) via a `CountRecentEmailActionTokensByInvitation` check under the invitation's `FOR UPDATE` lock (`ErrInviteSendLimit` maps to `FailedPrecondition`/`INVITATION_SEND_LIMIT`): the invitee address need not belong to a pug user and there is no rate limiter in the interceptor chain, so this is the only bound on mail sent to it. The window is trailing rather than a lifetime total because a spent lifetime cap would otherwise strand the invitation: an expired invitation stays PENDING and `org_invitations_org_email_pending` blocks a fresh invite for the same `(org, email)`. `RevokeInvite` (admin-only, `authz.ResourceInvitation`/`ActionDelete`) is the escape hatch and the only way to change a pending invitation's role or correct a typo'd address: it **hard-deletes** the row under the same `FOR UPDATE` lock `ResendInvite` takes, and the `email_action_tokens` FK cascade is what makes links already sitting in the invitee's inbox unredeemable. PENDING-only (`ErrInviteNotPending`): deleting an ACCEPTED invitation would drop the record while leaving the membership it produced; a foreign `org_id` returns `ErrInviteNotFound` so an invitation id never confirms which org owns it. Revoke-then-reinvite therefore resets the send count, which is by design: the cap bounds a burst, and any admin can already create another org to invite from.
- Admin-only operations: `UpdateDisplayName`, `RemoveMember`, `UpdateMemberRole`, `InviteMember`, `ResendInvite`, `RevokeInvite`, `ListInvitations`, and the domain RPCs (`ListDomains`, `SetDomainSettings`, `AddDomain`, `VerifyDomain`, `RemoveDomain`, `UpdateDomain`, `ListSSOConnections`, `SetSSOConnection`, `DeleteSSOConnection` on `authz.ResourceDomain`). Other member-scoped org reads require membership; `List`/`Create`/`Leave` are self-service. `InviteMember` and `UpdateMemberRole` may assign any of the three roles. `UpdateMemberRole` permits **any** transition (promotion or demotion) **except demoting the org's last admin** to a non-admin role (`ErrLastAdmin` maps to `FailedPrecondition`/`CANNOT_DEMOTE_LAST_ADMIN`), enforced race-free by `UpdateOrgMemberRoleIfNotLastAdmin`'s locked-CTE admin-count guard (the same `FOR UPDATE` pattern as `DeleteOrgMemberIfNotLastAdmin`); a blocked guard and a missing member both surface as "no row updated" and are disambiguated by a follow-up read.
- New accounts are created by completing a magic link or OAuth sign-in; there is no password-signup endpoint (`SignUpWithEmail` was removed). Completing a *plain* (non-invite) magic link for a new email provisions a default org + project atomically (in `CompleteMagicLink`); an *invite* magic link instead joins the inviting org with the invitation's role. A new account gets no default org if its sign-in joined an org (invite or auto-join) or its email's domain restricts org creation (see SSO & verified domains below). `CompleteMagicLink` looks the token up by hash (unique) and dispatches on its `purpose`: it honors only `"magic_link"` and `"org_invite"`, rejecting any other purpose with `ErrInvalidToken` so a token minted for a future flow can't be redeemed as a login. `DescribeMagicLink` (public) says what such a token is for without using it: the address, and for an invite the org and who sent it. It answers `INVALID_TOKEN` for the tokens `CompleteMagicLink` answers it for, but never `SSO_REQUIRED`: a link whose domain requires SSO is described like any other, and only using it is refused. Nothing of a look goes into logs or traces. Who sent an invite comes from `coreorgs.InviteSender`, in its answer and in the invite's email alike: an address only once its owner proved it, and never a name that holds an @. `CompleteOIDCSignIn` accepts a dynamically configured provider ID (or an org SSO connection's `connection_id`, whose identities are keyed `conn:<id>`; see SSO below) plus the browser's authorization code, PKCE verifier, redirect URI, and nonce; Pug exchanges the code and verifies the ID token server-side, then resolves the IdP identity against `customer_identities` (link by verified email or create) and runs the same shared provisioning path as magic link (`FinishSignup` + `FinalizeVerifiedCustomer` in `provision.go`) in a single transaction (with fresh-transaction retries on signup races) via `oauth.WithIdentityTx`. Provider client secrets stay in `PUG_CONFIG_FILE` and are never returned by `GetAuthConfig`, the public, unauthenticated RPC the browser reads to render sign-in buttons and start discovery (id, type, display name, client id, issuer, scopes). Every external provider, including Google, uses the generic OIDC flow, and the identity is stored as the configured provider **`id`** + the ID token's `sub`; each provider is one issuer and client, so `sub` is unique within it. That makes `id` a permanent identity key, not a renameable label: renaming it orphans existing links, which then re-resolve through the verified-email fallback and leave a stale row. `NewVerifiedIdentity` rejects an empty provider and `ExchangeCode` rejects an identity whose provider doesn't match the one asked, so the namespace can't be filed wrong. The ID token's `nonce` is checked against the one the browser sends with the code, and an empty expected nonce fails closed (proto `required` is only a presence check under editions, so `min_len` on the field is what stops `""`). The server neither mints nor stores the nonce, so this is a consistency check between the token and the request, not a server-enforced session binding; PKCE and the IdP's redirect-URI registration are what actually bind the code to the browser that started the flow. A verified IdP email links to an existing email/password or magic-link account without clearing `password_hash`. Password login (`SignInWithEmail`) and authenticated `SetPassword` remain, so a magic-link account can opt into a password and then sign in with it, unless its domain requires SSO.

### Dashboards

Dashboards belong to a **project** (`dashboard.dashboards.v1.DashboardsService`, JWT + `x-project-id`). Tiles are stored in PostgreSQL (`dashboard_tiles`). `shared.dashboards.v1.DashboardsService` (private key or JWT, so MCP can reach it) has only `List`, `Get` and a patch `Upsert`: it can't delete or share a dashboard, and its `Get` never returns the share token.

- **Tile kinds:** `insight` (persisted `insight_query` JSONB holding a `shared.insights.v1.InsightQuerySpec` + `view_mode` column) or `markdown` (`markdown_body`). Insight `view_mode` includes line/area/bar/pie/table/KPI/**Sankey** (`DASHBOARD_TILE_VIEW_MODE_SANKEY`)/**Map** (`DASHBOARD_TILE_VIEW_MODE_MAP`)/**How often** (`DASHBOARD_TILE_VIEW_MODE_HOW_OFTEN`)/**Weekday and hour** (`DASHBOARD_TILE_VIEW_MODE_WEEKDAY_HOUR`)/**Sunburst** (`DASHBOARD_TILE_VIEW_MODE_SUNBURST`)/**New and lost** (`DASHBOARD_TILE_VIEW_MODE_NEW_AND_LOST`): a client rendering hint only; the server stores and echoes it without enforcing the insight/view_mode pairing, except that every save turns a sunburst's `nest_breakdowns` on and any other view's off (`TilePayload.pairNesting`). Sankey, Map, How often, Weekday and hour and New and lost each belong to exactly one insight type (USER_FLOW, MAP, HOW_OFTEN, WEEKDAY_HOUR, NEW_AND_LOST) and are the only view that type takes; the FE pins the pairing, the server does not. Adding a view mode means adding it to **both** exhaustive switches: `normalizedTileViewModeProto` (write) and `TileViewModeToRPC` (read), or the tile silently degrades to LINE. The time window and granularity are **dashboard-level**, not per-tile; a tile only stores *what* it measures.
- **Tile customization columns:** `compare` (text proto enum name for `ComparePeriod`, FE renders the comparison via a second `Query` with a shifted window), `thresholds` (jsonb array, typed as `[]byte` via a per-column sqlc override since the global jsonb-as-map mapping can't hold a top-level array, serialized via `protojson`), `header`, `visualization`, and `position` (jsonb objects round-tripped via `MessageToMap` / `MapToMessage`; `position` holds the tile's `GridPosition`: integer `x/y/w/h` placement on the uniform dashboard grid). All are evaluated client-side; the server only stores and returns them.
- **Dashboard-level window:** `dashboards.default_time_range` (a `common.v1.TimeRangePreset` enum name) and `default_granularity` (a `shared.insights.v1.Granularity` enum name) are dedicated columns; one time picker drives the whole board. `view_mode` stays per-tile (each chart's visualization). `Create` / `Update` full-replace the dashboard window + display fields, except `Update` preserves the existing `description` when the request sends `""` (`coalesce(nullif(@description, ''), description)`). `Upsert` full-replaces every field including `description`, so a client migrating between paths must not send an empty `description` unless it really intends to clear the field.
- **`Upsert`, `AddTiles` and the shared patch `Upsert` (below) are the only RPCs that directly mutate tiles.** (Deleting the parent dashboard cascades to its tiles via the FK.) `CreateTile`/`UpdateTile`/`DeleteTile` were deliberately removed, so the app changes a stored tile only by sending its full draft. The app's `Upsert` runs in a single transaction with a `SELECT FOR UPDATE` row lock on the dashboard for true last-write-wins semantics under concurrent edits, unless the request sets `expected_update_time`: a dashboard whose `update_time` differs is then refused with `FailedPrecondition`/`DASHBOARD_CHANGED` and nothing is saved. Reconciliation has four branches: tiles with empty `id` are inserted; tiles with a matching `id` are updated; existing tiles whose `id` is omitted from the request are deleted; a populated `id` that does NOT match any existing tile is rejected with `ErrDashboardTileNotFound`, which maps to `CodeNotFound` (no insert-as-new fallback). Duplicate non-empty ids in one request are rejected (`ErrDuplicateUpsertTileID` maps to `CodeInvalidArgument`). DELETE runs **before** INSERT/UPDATE so a swap-replace (drop tile A and insert a new tile reusing A's display_name) doesn't trip the partial unique index. UPDATE statements are gated in SQL on `payload_hash <> $new_hash`, so byte-identical writes don't fire the `moddatetime` trigger and `update_time` stays meaningful. The dashboard metadata UPDATE is gated symmetrically on `tiles_changed OR metadata changed`. The response returns tiles in **request order** so clients can map server-assigned ids back to a local draft.
- **`AddTiles` appends, and touches no stored tile** (`coredashboards.AddTiles`): the app's way to put a tile on a dashboard without opening it. Under the row lock it inserts each new tile below the lowest one through the patch's `placeNewTiles`, keeping only the size a sent `position` is drawn at, numbers a `display_name` the dashboard already uses (`Signups (2)`), and refuses the whole call past the 100-tile cap. It works on a shared dashboard, unlike the patch. It takes no `expected_update_time`, since it replaces nothing, but it moves `update_time`, so an `Upsert` that sends the older one as `expected_update_time` is refused and can't drop the new tiles.
- **The shared `Upsert` is a patch** (`coredashboards.PatchDashboard`): a tile the call leaves out stays, a changed tile keeps every field the call doesn't set, and only ids in `remove` go. An edit needs the `update_time` the caller read (`FailedPrecondition`/`DASHBOARD_CHANGED` when stale), and a dashboard with sharing on can't be edited (`DASHBOARD_SHARED`). It merges the call into the stored tiles under the row lock and saves the result through the same `reconcileTilesInTx` as the app's `Upsert`. Positions are on the app's 12-column grid (x and w stored x6). `coredashboards.DisplayPosition` reads one back with the app's rounding and a short tile at its floor, kept inside the shared `Position`'s rules (get_dashboard's MCP output schema carries them), and the overlap check sees tiles the same way. The server picks the view of every insight type but trends and top K and lays out new tiles the call didn't place. After the merge it checks the 100-tile cap, the floor and overlaps of the tiles the call placed (`INVALID_TILE_POSITION`), and the query of each insight tile the call set a spec on (when the window changed, of all it can read) against the window (`INVALID_INSIGHT_QUERY`). Responses link the dashboard as `PUG_DASHBOARD_BASE_URL` + `/p/<project id>/dashboards/<id>`, the app's own route, which switches to that project; they carry no link when that is unset.
- **`payload_hash`:** sha256 over `proto.MarshalOptions{Deterministic: true}` of a `DashboardTileInput` built from the **normalized** tile fields, with `id` left zero. Normalization is split: `Encode` normalizes `view_mode` and `compare` (via their `normalized*` helpers) before passing the values into `computeTilePayloadHash`, which collapses zero-valued `Header`/`Visualization`/`Position` to nil (storage stores them as `{}` either way) and hashes each nested message **whole** rather than field-by-field: `protojson`'s presence round-trip keeps the Get-then-Upsert echo stable, and a new sub-field on any of those messages is covered automatically (no per-field hash wiring). Together these keep the hash equal to a re-Upsert of what Get returns. Written on every insert/update. A contract test in `tile_payload_test.go` asserts every populated `DashboardTileInput` field changes the hash, catching silent exclusion if a new proto field is added without a hash decision.
- **`InsightQuerySpec` vs `QueryRequest`:** `QueryRequest = InsightQuerySpec spec + time_range + granularity`. A tile stores only the `InsightQuerySpec` (insight_type, events, breakdowns, filters, conversion_window, include_step_timing); the per-granularity range caps live on `QueryRequest` and are enforced once the window is attached at render time. A trends spec's `formulas` and its events' `hidden` only change what the client draws: `Query` ignores them and `tilecache.Hash` clears them, but for the one formula of a chart with `include_usual_range`, whose range is worked out from it. Both Upserts and `AddTiles` refuse a formula that doesn't parse or reads an event the spec doesn't have (`formula.Check`, `INVALID_INSIGHT_QUERY`).
- **`QueryDashboard`:** returns one self-contained `RenderedDashboard` via `coredashboards.RenderDashboard`, which runs each tile through `coreinsights.Service.Query` (the same path as `shared.insights.v1.InsightsService.Query`). Each `RenderedTile` embeds the full `DashboardTile` plus, for insight tiles, a `oneof outcome { result | error_message }`, and an `error_reason` whenever `error_message` is set; markdown tiles carry no outcome. All tiles are returned in dashboard order (markdown included). The effective `(time_range, granularity)` is resolved **once** (the request's override, else the dashboard default) and applied to every tile; the assembled per-tile `QueryRequest` is re-validated (`protovalidate.Validate`) so the granularity range caps apply per tile, surfacing a violation as that tile's `error_message` without failing the whole RPC. A public link answers through the same code without `DashboardQueryOverrides.SignedIn`, and `internal/core/dashboards/public.go` then leaves out what a stranger shouldn't read: charts that list people, what filters look for, hidden lines.
- **Rollup fast path:** `ExecuteQuery` serves unfiltered, single-/no-dimension, count/visitor (`TOTAL`/`UNIQUE_USERS`/`PER_USER_AVG`), day+ trends and segmentation tiles **over day-aligned windows** from a pre-aggregated `dashboard_event_rollup_daily` ClickHouse rollup (incremental MV, migration 006; extended by 009 to 20 dims total: 10 web-analytics dims added to 006's 10) instead of scanning raw events; **top K** tiles ride the same rollup via their own predicate (`canUseTopKRollup`: materialized-dim property or event-kind dimension, count/visitor/per-user-avg metric, no filters, kind-only scope, day-aligned window; granularity not consulted since top K has no time bucketing); everything else (filtered, multi-dim, sub-day, numeric-agg, session metrics, funnel/retention/**user flow**, **USER-dimension top K**, **non-day-aligned windows**) falls back transparently to the raw builders. The window guard (`rollupWindowAligned`) requires `from` at midnight UTC and `to` either at midnight UTC or no earlier than `now`: the rollup is day-keyed, so a mid-day boundary would widen the partial boundary day and over-count vs the raw instant filter (eligibility threads the request's `now` so a live preset's `to == now` stays eligible). The rollup can't dedup duplicate event deliveries (key omits `event_id`; raw `ReplacingMergeTree` dedups on merge), so rollup-served `TOTAL`/`PER_USER_AVG` over-count vs raw by the redelivery rate (`UNIQUE_USERS` immune) until `pug cron repair-rollups` corrects them. It writes the difference into the `correction` column, so a count is `cnt + correction`: read it through `rollupNet`, `rollupCount` or `rollupCountIf`, or the `rollupcount` lint fails. With `PUG_ROLLUP_30M_ENABLED` on, these reads go instead to `dashboard_event_rollup_30m` (migration 018, a UTC 30-minute bucket for the server-local day, which migration 019 builds), and the daily table serves none of them (the filter picker's promoted-dimension counts still read it), unless the server found at start that the table's MV isn't built (`Rollup30mBuilt`): it then warns and routes as with the setting off. The 30-minute table serves trends and segmentation at hour granularity or coarser in any reporting timezone whose offsets over the window are multiples of 30 minutes and change on the 30-minute UTC grid (`tzx.OffsetsAligned`), and top K in any zone, over windows holding a whole 30-minute UTC bucket (a live `to` counts as the boundary at or after it), with a partial bucket at `from` or at a past `to` read from raw events (`splitRollup30m`, `rollup30m.DimColumns`); see [`docs/architecture/utc-rollup.md`](docs/architecture/utc-rollup.md). `BuildTrendsQuery`/`BuildSegmentationQuery`/`BuildTopKQuery` stay pure raw builders; the predicates `canUseEventRollup`/`canUseTopKRollup` + `rollupWindowAligned` + rollup builders + execution dispatchers live in `internal/core/insights/rollup.go`. See [`docs/architecture/insights.md`](docs/architecture/insights.md), [`docs/architecture/clickhouse.md`](docs/architecture/clickhouse.md)
- **Preset normalization:** the dashboard window round-trips through `dashboardDefaultTimeRangeDBName` / `dashboardGranularityDBName` (write) and `DashboardDefaultTimeRangePresetFromDB` / `DashboardGranularityFromDB` (read), normalizing unknown/`UNSPECIFIED` to `LAST_30_DAYS` / `GRANULARITY_DAY`.
- **Handler wiring:** `dashboardsrpc.NewServer(dashboardsSvc, insightsSvc)`; the dashboards handler needs the dashboards and insights services.
- Deeper query/filter conventions: [`docs/architecture/insights.md`](docs/architecture/insights.md)

### Auth & Principal

RPC handlers authenticate via `connectrpc.com/authn` middleware. Four auth modes are supported:

- **`WithJWTAuth`**: Dashboard auth. Sets `Principal.Customer` (always non-nil). Optionally sets `Principal.Project` if `x-project-id` header is provided and the customer is an org member.
- **`WithSDKAuth`**: API key auth (public or private key). Sets `Principal.Project` only. `Principal.Customer` is nil.
- **`WithDualAuth`**: Private API key or JWT fallback. API key path sets `Principal.Project` only; JWT path behaves like `WithJWTAuth`. It takes an MCP access token (`Bearer mcp_at_`) only on a request the `/mcp` loopback marked (`rpc.WithLoopback`, a context value no network request can set), so a token works at `/mcp` and nowhere else.
- **`WithMCPAuth`**: The auth boundary for `/mcp`: a private (`prv_`) API key in `x-api-key` (no public key, no `api_key` query param), or, once `PUG_API_BASE_URL` turns OAuth on, an MCP access token (`Bearer mcp_at_`, `AuthTypeMCPToken`). Never a dashboard JWT, a full session that can also manage the org and the account; a public key is extractable from client apps. A key sets `Principal.Project` only. A token sets `Customer`, `GrantID`, `ClientHost` (the app's host, which marks the notes it adds) and `FullAccess`: it acts as the person who approved it, and reads every live project in the orgs they belonged to at approval (a membership older than the grant, so an org joined later, or rejoined, is not read). Each tool call names its project in a `project_id` argument, which the loopback sends as `x-project-id`; `WithDualAuth` sets `Project` only if the grant reads it, and the authz interceptor then checks their current role in that project's org as for their dashboard. `FullAccess` is whether the approval page asked for everything the person can do, features added later included (`mcp_grants.full_access`). The first page didn't, so its grants can only read, and create and edit dashboards (`checkApproval` in the interceptor, `MCP_APPROVAL_OUTDATED`); never widen them. On the loopback a key's `x-project-id` must be its own project. Not passed around as an `authn.AuthFunc`; `mcp.Mount` constructs it internally from the projects repo and the grants service, so `/mcp` cannot be wired to any other auth mode.

`resolvePrivateKeyPrincipal` is the shared resolution from private key to `Principal` behind `WithDualAuth` and `WithMCPAuth`, and `resolveMCPTokenPrincipal` the one from an MCP access token. **`RecoverHandlerPanic`** (wired once via `connect.WithRecover` in `handlerOpts`) converts a panic escaping any handler into `CodeInternal` with a log + `telemetry.RecordError`, never leaking the panic value; it is required, not cosmetic, because the `/mcp` loopback invokes handlers off net/http's panic-recovering goroutine (see MCP subsystem).

**API keys (`api_keys` table, migration 017):** a project has **many** keys, each a row keyed by `token`, the lookup value auth resolves against. A **private** (`prv_`) key is stored **only as its sha256 hex digest**; `coreprojects.hashKey` (mirroring `coreauth.hashToken`, and migration 017's `encode(sha256(convert_to(key,'UTF8')),'hex')`) hashes the presented key inside `coreprojects.Repo` before the cache/DB lookup, so `auth.go`, `resolvePrivateKeyPrincipal` and `mcp.Mount` are unchanged and never see a digest. A **public** (`pub_`) key ships inside client apps and is extractable by design, so it is stored whole and echoed back by `ListApiKeys`. `masked` ("prv_...3f9c") is all a private key ever shows again. Creating a project mints **one public key** as a second statement in the same transaction (`CreateProjectInTx`, which calls `CreateApiKeyInTx`), so a project can never commit without a key to send events with; private keys are created **explicitly** via `CreateApiKey`, whose response is the only time the raw value exists outside the caller. Keys are **hard-deleted** (`DeleteApiKey`, project-scoped in SQL): the `api_keys` row is the only place a key exists, so deleting it is the whole revocation; the Redis project cache (`project:prvkey:<digest>` / `project:pubkey:<key>`) is invalidated per token on a **detached** context (the write has already committed, so an admin closing the tab must not leave a revoked key cached) and its TTL is **1h** (was 30d; it now bounds how long a revoked key outlives a lost invalidation). `Project` carries **no** key fields: proto 5/6 are `reserved`; `ListApiKeys` is the only way to read a project's keys. Authorization: `authz.ResourceAPIKey`; every role reads (`ListApiKeys`), **admin-only** create/delete; there is no update action.

**Session tokens (access + refresh):** every sign-in path (`SignInWithEmail`, `CompleteMagicLink`, `CompleteOIDCSignIn`) returns a `coreauth.Session{AccessToken, RefreshToken}`, not a bare JWT. The access JWT is short-lived (`accessTokenTTL`, 24h; sized by refresh cost, not leak risk; see the constant's comment); `WithJWTAuth` still verifies it exactly as before. The refresh token is a long-lived (`refreshTokenTTL`, sliding 90 days) opaque crypto-random secret stored **only as a sha256 hash** in the `refresh_tokens` table (migration 014), mirroring `email_action_tokens`. `RefreshSession` (public RPC; it runs *after* the access token has expired, so it can't sit behind JWT auth) exchanges a refresh token for a new pair inside a `FOR UPDATE`-locked tx, **rotating** it: the presented token is consumed and a successor is minted in the same `family_id`. Reuse-detection: presenting an already-consumed token (replay of a leaked token, or a client double-refreshing) revokes the **entire family** and returns `ErrInvalidToken`, so both attacker and legitimate client must re-auth. The one exception is `refreshReuseGrace` (1 minute): an unrevoked token presented again that soon, while its replacement is still unused, is treated as a rotation whose answer never reached the client, so the replacement is rotated in its place and the family keeps a single live token. A stolen copy replayed that soon is served the same way. The replacement is found by its `create_time`, which equals the used token's `consumed_at` because one transaction sets both. `SignOut` revokes the token's family (best-effort; a stale token is a no-op). For magic-link/OIDC the refresh row commits **inside** the provisioning tx (`issueSessionTx`) so a new account and its first session are atomic; password sign-in uses a standalone insert (`issueSession`). The FE (`../app`) treats refresh-token presence as the authentication signal (`isAuthenticatedAtom`), NOT access-token expiry, and its transport interceptor silently refreshes on expiry or a `401`, so active users are never logged out at the access-token boundary. That refresh is single-flight **across tabs** (`navigator.locks` + a re-read of localStorage inside the lock), not just within one: tabs share one localStorage refresh token, so without it tabs waking together would each rotate it. The grace forgives one repeat, so a third tab trips reuse-detection at once; with two, the tab that writes last may store the token the other already rotated, which trips it at the next refresh. Either way the family is revoked and the user is hard-logged out everywhere.

**Demo login:** `DemoSignIn` (public, no credentials) mints a full `Session` for the seeded read-only viewer account (`coreauth.DemoViewerEmail` = `snoop@pug.sh`, the demo seeder's single source of truth for that email) plus the demo `project_id` the client scopes to via `x-project-id`, so a visitor landing on the public demo page is authenticated in viewer mode with zero FE auth changes (the returned refresh token rides the same silent-refresh path). Gated by `PUG_DEMO_ENABLED`, now read by `pug server` too; the one flag is the whole demo switch (server demo-login + worker traffic), so set it `true` on every pod of a demo deployment and leave it `false` everywhere else; `DemoSignIn` returns `CodeUnavailable` when off or when the demo account isn't seeded. The server keeps both seeded demo accounts read-only whatever roles they hold, keyed on their emails (`coreauth.IsDemoAccount`): the viewer, which anyone can sign in as, and the demo user (`coreauth.DemoUserEmail` = `woof@pug.sh`), which owns the demo org and whose password was once published, so databases seeded back then may still hold it until the seeder next runs. `requirePermission` authorizes each as an `ORG_ROLE_VIEWER` in every org, and `AuthzInterceptor` refuses their self-service writes (`authzspec.SelfWrite`: org `Create`/`Leave`, `SetPassword`), which have no role gate. Neither signs in with a password: `SignInWithEmail` refuses both, and the seeder clears a hash an old seed left on the demo user, so `DemoSignIn` is the viewer's only way in. The seeder finds the demo org as the one both demo accounts share, so an org created as the demo user is never mistaken for it, and refuses a database without one, such as one seeded before the viewer existed. It creates a usable admin, `admin@pug.example`, only while `PUG_DEMO_ADMIN_PASSWORD` is set; `.env.example` documents its lifecycle. As defense-in-depth on this credential-less endpoint, `DemoSignIn` also refuses to mint unless the account is a viewer of the demo org, so a mis-seed fails closed.

`Principal.Customer` is `*dbread.Customer`; it is nil for API key auth paths. Always use the appropriate extractor:

- **`MustGetPrincipalWithCustomer`**: use in dashboard handlers that access `principal.Customer`. Returns `CodeUnauthenticated` if Customer is nil.
- **`MustGetPrincipalWithProject`**: use in handlers that require a project context (`x-project-id` header). Returns `CodeUnauthenticated` if Project is nil.

Never call `getPrincipalFromContext` directly in handlers.

### Authorization (RBAC via Casbin)

Authentication (above) establishes *who* the caller is; **authorization** (*may this role do this?*) is a Casbin policy in `internal/core/authz/`: all Go, no `.conf`/`.csv`/`go:embed`.

- **Casbin holds only the role-to-permission matrix + role hierarchy** (`model` const + `policy.go` `[][]string`). Role **assignment stays in Postgres** (`org_members.role`), resolved fresh per request via `coreorgs.GetMemberRole`, then that single role is passed into `Authorizer.Authorize(role, resource, action)`. There is no sync between Casbin and the DB and no policy cache to invalidate. The `*authz.Authorizer` is built once in `newDeps` (`authz.NewAuthorizer`; a malformed static policy fails startup via a returned error, no panic, no global) and injected through `server.start` into the single `rpc.AuthzInterceptor` (the dashboard handlers themselves hold no authorizer).
- **Resources/actions are typed consts** (`authz.Resource` / `authz.Action`). `manage` is authoring sugar that expands to CRUD at load time; the specials `send`/`export`/`erase` are never implied by `manage`. Active roles form a hierarchy (`groupingRules`): `ORG_ROLE_ADMIN` (org administration + API-key create/delete) inherits `ORG_ROLE_MEMBER` (full CRUD on project-scoped resources) inherits `ORG_ROLE_VIEWER` (read-only floor: project-scoped reads + the read-only org view, org/member/project/api_key). The viewer floor is enforced uniformly by the one interceptor across both the org control plane (orgs / projects-lifecycle / email) and the project-data plane (dashboards/insights/activity/profiles), so a viewer is genuinely read-only on the JWT path: denied dashboard writes and profile erasure, allowed every read. The **API-key path stays coarse** project-scoped (no customer means no role), so a private key keeps full data access. member and admin keep the **exact** effective permissions they had before viewer existed (viewer only factors the shared reads into a named floor, zero behavior change for those two roles). Every role-gated RPC resolves+parses the stored role and fails **closed** on an unrecognized value, where the prior `IsOrgMember` check passed on row existence alone. `owner`/feature roles remain reserved in comments for the roadmap.
- **Enforcement is one registry-driven interceptor** (`rpc.AuthzInterceptor`, wired into `handlerOpts`), driven by `internal/app/server/rpc/authz_registry.go`, which maps every served RPC to an `authzspec.Spec` (a reflection-based contract test fails if any served RPC lacks an entry or an entry goes stale). Each Spec is built by a constructor in the `authzspec` package: `Public`/`SelfRead`/`SelfWrite`/`Project`/`SDKKey`, or the role-gated `OrgGated`/`ProjGated`/`ProjGatedByBoth`/`JWTProjGated`/`PersonProjGated` (`ProjGatedByBoth` takes two permissions, for an RPC about one thing that also names people; the last two refuse a private key: one needs a dashboard session, the other any person, for a change recorded under their name); because `Spec`'s fields are unexported, the "role-gated if and only if resource+action+orgSource" invariant holds **by construction** (a malformed role-gated entry won't compile, not merely fail a test; a bare `Spec{}` is caught by `Defined()`). For each role-gated entry the interceptor resolves the caller's org, `authzspec.OrgFromMessage` (org control plane: orgs / projects `BatchGet`+`Create` / email; read via the generated `GetOrgId()` accessor) or `OrgFromProject` (project data plane + projects lifecycle writes `Delete`/`UpdateMeta`/`UpdateFCMServiceJSON`; `principal.Project.OrgID`), then enforces the recorded `(resource, action)` against the policy. The registry's pairs are the **enforced** source of truth everywhere: a new role-gated RPC is gated the moment its entry is added (it can't ship unguarded), and the interceptor tests (`TestAuthzInterceptorRegistryEntriesEnforced`, `TestRoleGatedAdminOnlyRPCs`) catch a drifted pair. **Handlers carry no authorization of their own**: they assume the request reaching them is already authorized; the `require*` helpers and the per-handler `*authz.Authorizer` are gone.
  - Denials are uniform: a non-member gets `PermissionDenied(ORG_NOT_A_MEMBER)` and an insufficient role `PermissionDenied(ORG_ROLE_FORBIDDEN)`. A non-member is reported identically whether the org exists or not (the role lookup finds no row either way), so existence is never leaked. On the API-key path (no customer) the interceptor checks no role: API-key access stays coarse project-scoped, exactly as before Casbin, except that `JWTProjGated` and `PersonProjGated` entries refuse a key. A private key may write what shows no author. A chart note shows one, so it needs a person; a goal doesn't.
  - Two RPCs sit outside the role gate by design: `projects.Get` is `domainProject` (no role check; auth already established membership and the only read it allows is in every role's floor), and `projects.Create`'s admin check is **additionally** enforced race-safe in the `CreateProjectAsAdmin` CTE (the interceptor is the coarse gate; the CTE is the authoritative, atomic one).
  - Casbin governs the **JWT/customer path only**; API-key (SDK/shared) access stays coarse project-scoped as before.
- **Role cache:** `coreorgs.GetMemberRole` is Redis-cached when the orgs service is built via `coreorgs.NewServiceWithRoleCache` (wired in `server.start`). It is **positive-only** (non-members are never cached, so member *adds*, incl. the cross-package auth provisioning path, need no invalidation) and invalidated on every role change / removal (`UpdateMemberRole`, `RemoveMemberSafe`, `Leave`); a short TTL backstops a lost invalidation. Best-effort, mirroring `projects.InvalidateProjectKeys`.

### Proto/RPC

Services defined in `proto/` directory, organized by auth boundary (`public/`, `sdk/`, `dashboard/`, `shared/`). Generated code goes to `internal/gen/proto/`. Uses Connect RPC with gRPC reflection enabled. Profiles is split into `ProfilesSDKService` (sdk: Identify, BatchIdentify) and `ProfilesService` (shared: Get, GetByExternalId, List, Delete, DeleteDataSubject, GetDeletionRequest). SDK profiles uses Go import alias `sdkprofilesv1` to avoid collision with shared `profilesv1`. `Delete`/`DeleteDataSubject` enqueue GDPR/DPDP erasure, which `pug cron erasure` carries out; see Subsystem Reference.

**Validation:** Always use `buf/validate` (protovalidate) annotations in `.proto` files for request validation. The `validate.NewInterceptor()` in the server enforces all proto annotations before handlers run, except on the items of the two SDK batches, `BatchCreateRequest.events` and `BatchIdentifyRequest.identifies`: `items.ignore = IGNORE_ALWAYS` leaves each item to its handler, which validates it on its own (an event as an `IncomingEvent`) and skips a bad one, listing it in the response, so one item can't fail the batch. Validation stops at the first broken rule (`protovalidate.WithFailFast`). Use CEL expressions for cross-field constraints (e.g., `this.from < this.to`, operator-dependent required fields, ordered values in repeated fields, map-key prefix checks via `map.all(k, k.startsWith('$'))`). A message-level rule that walks a repeated field must start with that field's size guard (`this.x.size() > N || ...`), because message rules run before field rules, `max_items` included. Do **not** duplicate proto validations in Go code: if protovalidate already enforces a constraint, trust it. Redundant checks add maintenance burden and drift risk without meaningful safety gain. Only add Go-side validation for what a proto rule can't do, such as dropping one bad item instead of failing the request. Concrete example: the events handler's `dropInvalid` drops an event repeating an earlier kept `event_id` in its batch, where a CEL `unique()` rule could only fail the whole batch.

**Request size:** `rpc.MaxRequestBytes` (8 MiB) is the only bound on total request size: the per-field proto limits compose to far more (a proto-valid 1000-event batch can exceed 50 MiB, since the property maps have no `max_pairs`), and Connect buffers the whole message to unmarshal it. It is enforced twice: `rpc.WithRequestLimits` wraps the entire mux (so `/mcp` and any future non-Connect route are covered) and caps the bytes on the wire, while `connect.WithReadMaxBytes` in `handlerOpts` caps the **decompressed** message; without it a small gzipped body still unmarshals unbounded. Both surface as `CodeResourceExhausted`. The same middleware gives the body its own upload deadline (`bodyReadTimeout`, 2m); `ReadTimeout` stays unset on the `http.Server` because it would cap the body as tightly as the headers.

**Proto directory layout mirrors the handler auth boundary:**

- **`proto/public/`**: no auth (e.g., auth service)
- **`proto/sdk/`**: API key auth (public or private). Write-only, with one approved read: `sdk.recordings.v1.GetRecordingSettings` returns a project's replay settings (on or off, share, minimum length, triggers, masking) to any key holder; never reasons, caps or usage. Otherwise never expose read endpoints or return sensitive data. Public keys are extractable from client apps, so SDK endpoints must assume an untrusted caller regardless of key type.
- **`proto/dashboard/`**: JWT only (e.g., orgs, projects, dashboards)
- **`proto/shared/`**: private API key or JWT (e.g., campaigns, delivery, profiles read/delete)
- **`proto/common/v1/`**: shared message types with no service definitions, accessible from any auth level. Put types here when (a) they are needed across auth boundaries, or (b) they are reused across multiple services within the same auth boundary and copying would create drift risk (e.g., `GetFilterSchemaRequest`/`Response` is consumed by both `shared.activity` and `shared.insights`). A message used by exactly one service belongs in that service's package, not `common/v1/`.

**Assistants keep up with the app:** What a person can do in the app, their assistant can do too, the same day or within days. A new `dashboard.*` RPC fails `TestAppRPCsReachAssistants` until `appRPCs` (`internal/app/server/mcp/parity_test.go`) names the tool that does the same, or says why none does. A `later` or `partly` row is a debt, not an answer. The test sees RPCs, not fields. Only the details of pug's own chart notes are checked field by field (`TestEveryDetailReachesAssistants`), so add any other new field to its `shared.*` message yourself.

### Subsystem Reference

Deep per-subsystem documentation lives in [`docs/architecture/`](docs/architecture/). These are **not** loaded by default; read the relevant file when working in that area:

- **Insights**: trends/funnel/**retention (who came back, or what people have done since they joined, such as lifetime value and return on ad spend)**/segmentation/**user flow (Sankey)**/**top K (ranked dimension + optional $others bucket)**/**map (a metric per country, choropleth)**/**session stats (up to four session metrics from one request, each with its total and points, plus a total over an optional earlier `comparison_time_range`, which no other insight type takes; one ClickHouse scan while the comparison ends at most 48 hours before the window starts, two side by side past that; no dashboard tile can store it)**/**usual range (one count over at most 25 hours beside the median of the same hours on up to 10 similar past days, and where each hour's count usually lies, from one read of four weeks; no dashboard tile can store it)**; a trend with `include_usual_range` says the same of each hour, day or week of its line, and `explain_change` goes by it too, all by one rule (`internal/core/insights/usual`)/**how often (people by how many times they did an event, or by what a property of it adds up to)**/**weekday and hour (an event's average in each hour of the week)**/**new and lost (who did an event for the first time, came back, stayed or was lost, by day, week or month)** queries; breakdowns, granularity caps, filter model, funnel timing stats, type-specific query builders; **`include_cookieless` spec toggle** (default false: user-counting metrics UNIQUE_USERS/PER_USER_AVG and person-based insights funnel/retention/user-flow/how-often/USER-top-K exclude `cookieless-` ids; TOTAL, aggregations of a property (SUM/AVG/MIN/MAX/PERCENTILE/TRIMMED_AVG/MODE/DISTINCT/STDDEV) and all session metrics always count all traffic; migration 011's rollup `cookieless` key column keeps both toggle states on the fast path); **`include_bots` spec toggle** (default false: every insight and every metric excludes ingest-tagged bot events: row-level `bot = 0` on events and the event rollup, session-level `HAVING max(bot) = 0` (`chq.SessionsOf`, which reads a bot's passive events too, since one of them takes its whole session out) on the raw session CTE, user flow and `shared.activity`'s `GetProfileSessions` so a straddling session is judged whole; migration 012's event-rollup `bot` key column keeps both states on the fast path; the row-level predicate is `chq.BotFilter`, shared with `shared.activity`'s four event reads and `shared.profiles`' `Get`/`GetByExternalId`/`List`, which carry the same toggle per request; migration 013 keys `distinct_id_activity_states` by `bot` so a crawler stops listing as a derived person, while erasure stays bot-blind); **query limits** (each query gets 45 seconds, or 2 minutes in `pug cron tiles`, 4 GiB of memory unless `PUG_INSIGHTS_MAX_MEMORY_USAGE` sets another, and 5 GiB of temporary files; on a server, one project runs on at most half of the ClickHouse connections, and its other queries wait up to 45 seconds for a turn; a query past a limit fails with the code `RESOURCE_EXHAUSTED`, a reason of its own such as `QUERY_TOO_SLOW`, and a message that says what to do; `limitedConn.eachRow` applies all of it, so every new query goes through that); see [`docs/architecture/insights.md`](docs/architecture/insights.md), user flow plan: [`docs/architecture/user-flow.md`](docs/architecture/user-flow.md)
- **Stored dashboard answers**: an insight request with `max_age` (`QueryRequest`, or the public link's request) may be answered from Redis, and an answer whose query took 1 s or more is stored there for a day (`coreinsights.Service.Query`, `internal/core/insights/tilecache`). Without `max_age` nothing touches Redis, except on a public link, which always takes an answer that isn't old yet. `pug cron tiles` (`internal/core/tiles`) keeps the saved tiles that took over 3 s recent. **A change that makes a query return something else must raise `builderVersion`** (`tilecache/question.go`), or old answers stay up for a day, and whatever erases a person's events must also delete the answers that can name them (`tilecache.Store.Erase`)
- **Shared links**: a dashboard's link (`public.dashboards.v1`, no sign-in) and its optional password: `Unlock` trades the password for a viewer token of 7 days, 5 wrong ones in 15 minutes from one address and 50 a day for a link are taken (`internal/core/sharelinks`), and a new field of a saved query is decided in `TestEveryTextOfAQueryIsDecided` before a link shows it; see [`docs/architecture/shared-links.md`](docs/architecture/shared-links.md)
- **Links to one chart**: a chart made in Insights with a link of its own (`dashboard.insightshares.v1`, `internal/core/insightshares`, table `insight_shares`), which `public.dashboards.v1` opens like a dashboard's, with one tile. Its dates are the link's own unless its maker lets others change them. `internal/core/rollingrange` works out dates such as "Last 7 days" as the app does: the app's code wrote `testdata/cases.json`, so a change on either side needs the table written again; see [`docs/architecture/shared-links.md`](docs/architecture/shared-links.md)
- **Findings ("why did this move?")**: `shared.findings.v1` (the MCP tool `explain_change`) compares one event's count, or how many people did it, in a window with the same local time in up to 4 earlier weeks: which values moved, which weeks don't count, and whether the count is within its usual range. It also names the new versions of the project's websites and apps that went out near the window, those without a note included (`findings/releases.go`). It names no cause, which its text asks the assistant to find from there, and stores nothing. `internal/core/findings` decides what the counts mean, and `internal/core/insights/windows.go` counts through the chart's own routing, so a finding's number is the chart's. `SummarizeWeek` (the tool `summarize_week`, `internal/core/weeksummary`) puts a whole week together from the same counts, the chart notes, the goals and the events that stopped, and says whether it was quiet; see [`docs/architecture/findings.md`](docs/architecture/findings.md)
- **Tracking health**: `dashboard.trackinghealth.v1` (the app; sign-in only) and `shared.trackinghealth.v1` (private keys, and assistants as the MCP tool `check_tracking_health`) check a project's stored events for what makes its numbers wrong or keeps data it shouldn't: web events of pug-web 0.0.1 to 0.0.3, which send no `$platform`, so their bots go untagged; email addresses in custom properties, click text or URLs (counted, never returned, and never a `WARN` for those at the page's own domain); events dated 5+ minutes after they arrived; events dated before the project, over all time rather than the last 30 days; events that stopped while people kept visiting, over the last 118 days; and events and properties that came under another name than pug's own (`internal/wellknown`), such as `pageview`, never a `WARN`; and sites where one page view in ten or more repeats the one before it, a `WARN` only when browser SDK releases from before the fix send them. Every role reads both (`authz.ResourceTrackingHealth`). They return numbers, names and states, which the app or the assistant words; a check whose read fails answers `UNKNOWN` and leaves the others standing. Nothing stores the answer, so each call reads again, but on each server a project's checks run once at a time and whoever asks meanwhile gets the same answer; see [`docs/architecture/tracking-health.md`](docs/architecture/tracking-health.md)
- **ClickHouse**: type-safe query builder (every `SELECT` goes through it, or the `chqbuilder` lint fails), events table (dedup key, partitioning, `FINAL` policy), materialized-view flavors, query conventions; see [`docs/architecture/clickhouse.md`](docs/architecture/clickhouse.md)
- **Profiles**: read API (ClickHouse-backed) serving identified profiles plus **derived anonymous persons** (unclaimed `distinct_id`s synthesized from the activity rollup; no rows written; claim exclusion via aliases/profile-ids/external-ids; `Get` takes a pug profile id, then a linked anonymous id, then an external id, in one query), activity summary, **a person list sorted by create time, first or last seen, last passive event, last event of either kind, pageviews, events, sessions or any trait or summary property, in either direction** (`ListRequest.sort` / `sort_direction` / `sort_property`; people with no value last; keyset on epoch milliseconds, since a `time.Time` bound to `?` loses its milliseconds, or on a property's number-then-text key, split on whether the cursor's row has a value, with an order-bound token; last seen goes by events that aren't passive), **server-side session list** (`GetProfileSessions`: one row per `session_id`, keyset-paginated with a sort-bound cursor; the count and the list are separate queries and agree only on an `include_bots` read), property model, soft-delete, device subscriptions, and how `pug profiles restore` (`internal/app/profiles`) brings back a change that a worker gave up on without undoing a newer one; see [`docs/architecture/profiles.md`](docs/architecture/profiles.md)
- **Compliance (GDPR/DPDP)**: data-subject erasure: a synchronous prelude records the request in the unified `compliance_requests` DSAR ledger and soft-deletes the profile (asking again returns the open request, and revives a failed one); the erasure pass (`internal/core/erasure`, one run of `pug cron erasure`, a CronJob every 5 minutes) carries it out. A pass freezes each new request's identifiers and hard-deletes its Postgres rows, queues their ClickHouse deletes as one batch of `ALTER TABLE ... DELETE` mutations (at most 10 statements a table, the rest waiting for the next pass) without waiting on them, and completes a request once each table either showed its deletes done or held none of its rows at its cut, and its project's stored dashboard answers that can hold personal data are gone from Redis; see [`docs/architecture/erasure.md`](docs/architecture/erasure.md)
- **Event ingestion enrichment**: geo, user-agent, bot-management, **bot tagging** (`internal/botdetect` + `enrichBot`: crawler-UA list, datacenter-ASN and headless-screen (exactly 800x600) signals set `$bot`/`$bot_reason` on public-key `$platform=web` events; tag, never drop; migration 012 promotes both and keys the event rollup by `bot` for the `include_bots` toggle; see [`docs/architecture/bot-detection.md`](docs/architecture/bot-detection.md)), and web-attribution auto-properties (`internal/attribution`: pathname/hostname/referrer-domain/channel/UTM/locale/screen-size derivation); **passive events** (one that can come while the person isn't there: by its kind, with the option `passive` in `proto/common/events/v1`, or by its own `$passive`, true or false; `chq.Active` keeps them out of last seen and sessions, unless a session scope names their kind; any other custom property with a `$` name is left out and the event stays, `settleReserved`); **cookieless visitor identity** (`internal/cookieless`: server-derived daily-rotating HMAC ids prefixed `cookieless-` for consent-rejecting GDPR/DPDP visitors; Redis daily salt with TTL-deletion as the privacy guarantee, Redis-stitched sessions, resolved first in the ingest chain; the prefix is the downstream single source of truth); see [`docs/architecture/ingestion.md`](docs/architecture/ingestion.md)
- **AI crawlers**: most crawlers don't run JavaScript, so a site's own request handling reports their requests (`@pug-sh/crawlers`) to `sdk.events` as `crawler_request` events carrying the crawler's IP and user agent in `Event.client`, which no other kind may send. Only a private key may send one (checked in `dropInvalid`, since a rule can't see the key), and the handler builds the stored event outside enrichment (`sdk/events/crawlers.go`). The crawler table is enum options in `proto/common/crawlers/v1` (35 AI agents, read at startup by `internal/crawler`), plus every crawler-user-agents entry tagged `search-engine` or `seo`; an unknown user agent is dropped as `unknown_agent`. `internal/crawlerips` checks the IP against the operator's published ranges (fetched at startup, which `/readyz` waits for though not for success, then every 6 hours; `PUG_CRAWLER_RANGES_ENABLED=false` for a server with no internet), and `client` is cleared before NATS, so the IP is never stored. Each request becomes an event with `$bot`, `$crawler_company`/`$crawler_category`/`$crawler_verified`, under distinct id `crawler-<name>`; the `crawler-` prefix is reserved at the SDK boundary and on identify's `external_id`, and a `crawler-` id never lists as a person. No migration, no new insight type: a board uses `include_bots`
- **Web analytics**: promoted web columns, event rollup dimensions, channel taxonomy, live-rollup-extension migrations 008 to 010; see [`docs/architecture/web-analytics.md`](docs/architecture/web-analytics.md)
- **Chart annotations**: project notes pinned to a time and drawn on every time-series chart (`dashboard.annotations.v1`, sign-in only; viewers read, members write, `authz.ResourceAnnotation`; apps connected over MCP do the same in their person's name through `shared.annotations.v1`, where a private key only reads), burst notes that `pug cron bursts` writes for automated bursts of web traffic, and notes about a project's own traffic and new versions that `pug cron notes` writes ([`docs/architecture/notes-pass.md`](docs/architecture/notes-pass.md)). A note pug wrote can't be edited; deleting one soft-deletes it (AIP-164) so later passes don't write it again, and `List` leaves out a note of an origin the server doesn't know. Notes cascade with their project; see [`docs/architecture/annotations.md`](docs/architecture/annotations.md)
- **New versions of websites and apps**: `pug cron releases` (`internal/core/releases`, the only writer of `release_sites` and `releases`) notices an app's version by its `$appVersion`, and a website's by the names of the files its front page loads. It reads a site every 15 minutes, as PugBot, once it has found one of the project's public keys on it. Events choose the hosts, so every request goes through `siteClient`, which asks robots.txt first and refuses private addresses, and no log line names a site; see [`docs/architecture/releases.md`](docs/architecture/releases.md)
- **Goals**: up to three things a project's team wants visitors to do (`shared.goals.v1`; viewers read, members and private keys write, `authz.ResourceGoal`), each a name and a `common.v1.EventFilter` with no profile property. `Suggest` finds candidates in the project's events, `Preview` counts one before it is saved, and `List` counts them all, over the last 30 days and within the limits of an insight query (`insights.Executor.EachRow`). A goal counts within a day after a visitor arrives, and never for the page they land on. A project with none keeps pug's guess at a next step (`goals.NextStep`); see [`docs/architecture/goals.md`](docs/architecture/goals.md)
- **Saved events**: `internal/core/savedevents`, one name for several events. A chart names one as `@<id>` in an event's kind, and insights fills in its events when the chart runs. See [`docs/architecture/saved-events.md`](docs/architecture/saved-events.md).
- **Ideas**: what a project's team thinks makes people come back or reach a goal (`dashboard.ideas.v1`; viewers read, members write and test, `authz.ResourceIdea`; assistants and private keys only read them, through `shared.ideas.v1`), each tested by comparing who did something with others like them: same month, system and channel, and as active until then, or, for an event with filters, who had done as many other things of its kind. Whoever is keen does more of everything, so a comparison without that makes every action look good. `internal/core/ideas` reads people from ClickHouse, a sample in a big project, and decides in plain Go (`compare.go`, `verdict.go`). A verdict stays until a test says otherwise just as clearly, and the more ideas a project has tried for an outcome, the more the next one needs. `pug cron ideas` tests each project's once a day, in its own night. Once a week it also tests by itself what many people did, for coming back and for each goal (`search.go`, `candidates.go`). What it found is a row of `ideas` with a `delete_time`, an event and an outcome, so whatever reads that table has to say whether it means those too. A project can try an idea, one at a time for each outcome (`try.go`): every night pug then says whether more people do it than before, and whether it helps them. A try's state is stored as the API's own `Try`, so a field that changes there changes what is stored. For a project with too few people for a test, `ListJourneys` shows a few who came back or reached a goal, with what they did before. It names them, so it takes `authz.ResourceProfile` too, and never shows a visitor without cookies; see [`docs/architecture/ideas.md`](docs/architecture/ideas.md)
- **Proxies on a customer's own site**: a site can send its events to an address of its own, where a small program (`pug-sh/proxy`) passes them on and names the visitor in `X-Pug-Visitor`. Anybody can send that header, so pug believes it only in a project that has entered an address in Settings (`projects.proxies`, in the cached project row). `ProxiedInterceptor` puts the visitor's address, place and network in front of the three SDK services, and no handler knows of it. `dashboard.endpoints.v1` lists, adds, checks and removes them (`authz.ResourceEndpoint`), and `public.endpoint.v1` answers a check from behind a proxy; see [`docs/architecture/own-domain.md`](docs/architecture/own-domain.md)
- **Names on a customer's own domain** (`data.example.com`): the other kind of endpoint, only with all three `PUG_NAMES_` settings. The DNS record leads to a target that is another one for each org, so it says whose the name is, not who entered it first. Cloudflare for SaaS passes the calls on, and `edge_names` lists what it may have. A name goes in before Cloudflare hears of it, so that none is forgotten there, and is deleted only for its `drop_time`: if a missing row in `endpoints` were enough, one mistake would take down every customer's name. Whoever asks Cloudflare about a name sets its `next_ask_time` first, and nobody else asks before then. What is in front of pug lets names through on the SDKs' paths alone, so a path of another kind has to be added there; see [`docs/architecture/own-domain.md`](docs/architecture/own-domain.md)
- **Session replay**: an SDK uploads a session's recording in compressed chunks, which wait whole in the `recordings` NATS stream (`NATS_RECORDINGS_MAX_BYTES`, 1 GB unless set; a full one refuses uploads). `pug cron recordings` (`internal/core/recordings/save.go`) saves them every 5 minutes: one file per session and batch in S3-compatible file storage (`PUG_RECORDINGS_S3_*`; R2 on Pug Cloud, versitygw in dev), under `recordings/<session day>/<project_id>/<session_id>/`, and a row per chunk in ClickHouse saying where its bytes are (`recording_chunks`, plus `recording_sessions` through a materialized view; ClickHouse migration 021). A session records only when its org may make recordings (its own number from `pug billing set --recordings`, else `FreeRecordings`, 0; every org may with billing off), the developer enabled it in the SDK and the project's admin switched it on, and counts once, on reaching the project's minimum length, against the org's limit and the project's cap, if it has one, in Redis (soft; lost state is rebuilt from ClickHouse). `sdk.recordings.v1` (`GetRecordingSettings`, `UploadRecordingChunk`) is mounted only with file storage; `dashboard.recordings.v1` is always mounted and answers `FAILED_PRECONDITION` where it needs storage. `pug cron retention` deletes recordings after 30 days, or an org's own longer length (`--recordings-days`), whatever `PUG_RETENTION_ENABLED` says, so a deployment with storage must schedule it; purge and erasure delete recordings too: erasure takes files before rows, purge takes files last. Only its `eligibility` package reads billing (`ingestion-is-billing-free` in `.golangci.yml`); see [`docs/architecture/recordings.md`](docs/architecture/recordings.md), for how many and how long, and deals, [`docs/architecture/recordings-billing.md`](docs/architecture/recordings-billing.md), and for why chunks wait in NATS [`docs/architecture/recordings-storage.md`](docs/architecture/recordings-storage.md)
- **Event usage metering**: exact `uniqExact(event_id)` counts at (project, day) grain (never the over-counting rollup, never approximate `uniq()`), the `pug cron usage` one-shot pass under an advisory lock, and the org-scoped `GetUsage` read. The same pass counts session replay recordings beside the events (`web_recording_count`, `app_recording_count`), which nothing bills; replay's caps are its own, in Redis. Counting only: no quotas, limits or enforcement, and ingestion never consults it; but with billing on the billing meter bills from its day cells, so the pass is no longer optional there, and the billing meter refuses to state from counts whose newest `usage_computed_at` is absent or over 3h old. An absent `usage_computed_at` means "never metered" and must not render as zero; see [`docs/architecture/usage.md`](docs/architecture/usage.md)
- **Billing entitlement**: how much of what an org sends is free and how the rest splits into tiers, beside metering's count of what it did. A Go catalog of **usage plans** (not rows; repricing mints a new slug and retires the old), each quantities only: a monthly free allowance, tier upper bounds and a retention, while every rate lives on the provider's product. The one plan, `usage-2026-10`, is pinned by `TestCatalogIsPinned`. `free` and `custom` are states, not plans (024's `plan_slug_state_check` holds the row to them): an org with no live subscription is free on the current plan's allowance, and a negotiated deal is `custom` plus its own provider product (`custom_needs_product`), split over the base plan `set` pins when that product is set (`custom_needs_base_plan`), so a reprice never moves it; its terms apply only through its own live custom subscription. There is no trial. One nullable `billing_entitlements` row per org (migrations 019, 020, 024, 056 and 059), deal and comp terms as per-org allowance/retention/display-name/recordings overrides, an append-only history, and every status **derived at read time** from the billing switch and the live subscription (contract expiry from the clock), so there is no stored status and no sweep job; the row never grants a plan on its own. Read-only over the wire: `GetBillingStatus` sits on the viewer floor (`authz.ResourceBilling`), and `included_events` (the free allowance) and `retention_days` are `Int64Value` wrappers because **absent means no allowance / no retention bound and must never render as 0**; no plan price crosses the wire (`price_cents`, `currency` and `trial_ends_at` are reserved), only a subscriber's bill so far: the stated tiers at the rates the meter pass reads back. **Retention resolves, and `pug cron retention` enforces it once switched on** ([`docs/architecture/data-retention.md`](docs/architecture/data-retention.md)): an org's length is its `retention_days_override` (applies on its own: billing on or off, any deal, past its contract), else with billing on its plan's (5 years on the current plan) or free's year (`freeRetentionDays`), else `PUG_RETENTION_DAYS` with billing off (unset keeps everything). The job deletes on it a whole month at a time, a shorter length only after a 30-day wait, and only with `PUG_RETENTION_ENABLED` on; off (the default) it logs the events it would delete, so pug keeps every event. There is no TTL or query clamp. Enforcement is a structural invariant *against*: no ingestion path imports any billing package and no event is ever rejected, throttled or dropped for an allowance; past it an org sees a banner. `PUG_BILLING_ENABLED` off (the default, and the self-hosted shape) resolves every org with no allowance at all. The operator CLI is `pug billing` (`show`/`set`/`clear`): Postgres only, ungated by the switch so a deployment can be prepared before it goes on, and the **only** writer of `billing_entitlements`; `set` writes only `free` or `custom`, an omitted override flag keeps the stored value and its empty value clears it (bar `--events 0` on a deal, which is refused), since the common re-`set` is a renewal; see [`docs/architecture/billing.md`](docs/architecture/billing.md)
- **Payments**: taking money, beside the entitlement that says how much of what an org sends is free. A merchant of record behind `billing.PaymentProvider` (**Dodo Payments** is the only implementation, `internal/deps/dodo`), self-serve checkout and a customer portal (both admin-only RPCs; plan changes and cancellation live in the provider's portal, so there is no `ChangePlan`), a signed Standard-Webhooks inbox at `/billing/webhooks/<provider>` mounted **outside** the Connect chain, and a `cmd/cron/billing-reconcile` pass
(a standalone binary, not a `pug cron` subcommand). **A returning buyer is confirmed by `ConfirmCheckout`, not by the webhook**: it re-reads the checkout straight from the provider and applies it through the same CAS, because polling pug's own state verifies nothing and makes the checkout moment depend on a reachable webhook URL, which a self-hosted or local deployment does not have. The `session_id` it takes is a claim: the subscription must carry the `metadata.org_id` pug wrote **and** a `checkout_ref` that resolves to the same org; a ref-less confirm is refused and stays the webhook's to place, and there is no customer-id fallback. The webhook stays the authority for the lifecycle (renewal, dunning, cancellation, expiry), which has no redirect to be carried on. **Pug owns the quantities; the provider owns the money**: every rate and the monthly fee live on a Dodo usage product with one meter per tier, no price is ever written by a person, and `pug billing set --provider-product` pastes the one id a negotiated deal needs. One writer per row: the operator writes `billing_entitlements`; the payments side writes `billing_subscriptions`, and its three writers (webhook, reconcile, `ConfirmCheckout`) all go through the one CAS in `applySubscription` so no second notion of "newer" exists, under the same `pg_advisory_xact_lock` `billing clear` takes, re-reading the entitlement row inside it, or a clear between the product mapping and the write strands a live custom subscription with no row to map through. A delivery is attributed on a `checkout_ref` pug mints and stores in `billing_checkout_sessions` **before** it opens the checkout, never on `metadata.org_id` alone: a provider's static payment links accept `metadata_*` query parameters, so a payload's org id names an org rather than proving one; it counts only paired with the `provider_product_id` an operator already staged for that org. Every unapplicable delivery is stored, marked processed and NOT retried (foreign currency, no status, no customer, negative price, unmappable product, unattributable): retries fix none of them. The unmappable-product refusal is **granting-direction only**: a non-live status keeps the row's stored `plan_slug` instead of resolving one, because refusing a cancellation whose product left the config would leave the org on a plan it stopped paying for. Two deliveries ARE retried: a second *live* subscription for one org, which trips the partial unique index and whose ordinary cause is a cutover whose cancellation has not landed yet; and a body pug cannot **decode**, which is a payload shape that changed under it and which a redeploy inside the retry window fixes; consuming that one would lose the replay. The CAS tie-breaks in the withholding direction: a webhook's stamp is the whole-second `webhook-timestamp` header, so an equal stamp can end a subscription but never revive one. `past_due` is **live**: a failed card is worth a banner, never a degraded product; inside Dodo's grace period `GetBillingStatus.grace_period_ends_at` dates it (payments.md section 11). Enforcement stays out here too. **Usage is billed by the provider at its own rates**: the hourly meter pass states per-tier counts, summed from `usage_daily`, to one `max` meter per tier (`internal/core/billing/meter`, the only writer of `billing_meter_periods`), behind `billing.UsageMeter` (the seam's metering half beside `PaymentProvider`) and `GetBillingStatus.tier_usage` shows what was stated; see [`docs/architecture/payments.md`](docs/architecture/payments.md)
- **Affiliates**: Endorsely's manual integration, since Endorsely connects only to Stripe. pug.sh loads Endorsely's script only on an affiliate link (`?via=`), which sets an `endorsely_referral` cookie on `.pug.sh`; the app sends it as `affiliate_referral` on `CompleteMagicLink`, `CompleteOIDCSignIn` and `CreateCheckoutSession`. The server stores one referral per org, at sign-up only when the sign-in creates the default org, and at checkout only for an org that never subscribed; a malformed value up to the field's 64 characters is dropped and never fails either. `internal/core/affiliates` is the only writer of `affiliate_referrals` and `affiliate_payments`. `pug cron affiliates` reports the lead and each payment before tax, in USD. Endorsely adds up repeated calls and has no idempotency key, so payments are at-most-once and an ambiguous one waits for `pug affiliates resolve`. Off unless both `PUG_ENDORSELY_*` variables are set
- **Self analytics**: events about pug's own customers, from the sign-up to a paid plan, for the project that `PUG_SELF_ANALYTICS_PROJECT_ID` names. Empty (the default), nothing is read, stored or sent. `internal/core/selfanalytics` is the only writer of `self_analytics_events` (what waits, and the mark of what was told) and of `self_analytics_subscriptions`. No handler reports anything itself: `pug cron self-analytics` reads what is stored, and only what leaves no record goes through the `Sender`, which never holds up its caller. An event holds ids, categories and counts, never a personal detail or the name of a customer's event. `ListToldPersons` is the one place that leaves somebody out. See `docs/architecture/self-analytics.md`.
- **SSO & verified domains**: all three phases, the third being per-org OIDC connections and `DiscoverSignIn` (migration 022, `PUG_SSO_SECRET_KEY`). An org verifies a domain with a DNS TXT record (`_pug-verification.<domain>`) or through the operator (`pug domains verify`). Auto-join is off by default and never grants admin. It adds people whose SSO sign-in proves the domain, through Google's `hd`, a provider's `emailDomains`, or an org connection that lists it (each connection has its own `/oauth/callback/<connection id>`). Pug reads `hd` only when the provider's *configured* issuer is Google's. An email link never proves a domain. If any org that verified a domain turns off "Let members create their own orgs", nobody with an email on it can create an org, except admins of an org that verified it. Turning auto-join on or up to Member, or org creation off, re-checks the org's DNS records. Removal doesn't stick yet: while auto-join is on, a removed member is added back at their next SSO sign-in or session refresh. Auto-join also skips orgs with a pending, unexpired invite for the email. A refresh token keeps the domain its SSO sign-in proved (`proven_domain`), and `RefreshSession` re-runs auto-join after the refresh commits. A failure there is only logged. **Require SSO** (phase 2) is a per-claim switch (`UpdateDomain`); any org that verified the domain can turn it on, so the strictest wins. Turning it on needs a verified claim with `sso_seen_at` set and re-checks its TXT record. `coreorgs.CheckSignInInTx` then refuses, with `SSO_REQUIRED`, every password sign-in, email link (left unused), `SetPassword`, and provider sign-in that doesn't prove the email's domain, checking both the token's email and the account its `sub` resolves to. `RefreshSession` refuses the same way and revokes the token. It returns `Unauthenticated`, because the frontend ends a session only on that code; the demo viewer is exempt. The error's `public.auth.v1.SSORequired` detail names the providers that can sign the domain in and whether the refused link was an invite. The frontend then sends that link's token as `CompleteOIDCSignIn.invite_token`; see [`docs/architecture/sso.md`](docs/architecture/sso.md), operator config: [`docs/authentication.md`](docs/authentication.md)
- **Turnstile**: Cloudflare Turnstile on `SignInWithEmail` and `RequestMagicLink`. Off unless both `PUG_TURNSTILE_SITE_KEY` and `PUG_TURNSTILE_SECRET_KEY` are set (one alone fails startup); `GetAuthConfig` hands the site key to the browser; the handler checks the token before the service runs and fails closed (`TURNSTILE_FAILED` / `TURNSTILE_UNAVAILABLE`), operator config: [`docs/authentication.md`](docs/authentication.md)
- **SDK protocol versions**: `public.protocol.v1.ProtocolService/CheckCompatibility` (no key, GET-able, cached 5 minutes) tells an SDK, for each SDK-facing package (`sdk.*`, `shared.*`), the minor this release has and whether this server serves it. `make rpc` keeps each package's minor in `protocol.json` and `proto/public/protocol/v1/table.proto` (`cmd/protocol`, `internal/protover`), raising it by one in a PR whose contract digest changed against main; `unserved`, `internal`, `configurable`, `sunset` and the `removed` status are hand-written there. The server builds CheckCompatibility's answer at startup and refuses to start when the table and the mounted services disagree; a `configurable` package may go unmounted; see [`docs/architecture/protocol.md`](docs/architecture/protocol.md)
- **Alert emails**: `pug cron alerts` emails a project's people about each traffic gap note, and about a traffic source note once the source has sent a fifth of a usual day's visitors, at most twice in 24 hours for a project. The weekly email is a third kind: on Monday, only after a week in which something stood out, and only to people who turned it on. They go through a provider and sender of their own when `PUG_ALERT_EMAIL_PROVIDER` and `PUG_ALERT_EMAIL_FROM` are set, since a spam complaint about an alert can otherwise block that person's sign-in links. Admins and members get the two about a note by default and viewers neither; each person chooses each kind for themselves (`dashboard.alerts.v1`, or `shared.alerts.v1` through their assistant, which refuses a private key), and every alert carries a one-click unsubscribe link for its kind, served at `/alerts/unsubscribe` with no session. Account email never can be unsubscribed from. A try is counted before it is made and every try must send the same bytes; see [`docs/architecture/alerts.md`](docs/architecture/alerts.md)
- **Email templating**: templ + go-premailer rendering, the words of the sign-in and invite emails in one Go file per language (English only so far; the request and the email job carry the `language`), frozen brand tokens, preview CLI; see [`docs/architecture/email.md`](docs/architecture/email.md)
- **NATS / JetStream**: the deployed cluster, the seven-stream `schema/nats/` inventory, and the `pug nats migrate` PreSync reconciler. Note it is a **reconciler, not a migration**: it drives every stream and consumer named in the YAML to the YAML's values (`NATS_RECORDINGS_MAX_BYTES`, when set, replaces the size of `recordings`), so a manual `nats stream update` is silently undone by the next ArgoCD sync. It **deletes only the streams `removed_streams` names** in `schema/nats/streams.yaml`, each once it holds no messages (acknowledged ones count until `max_age` drops them), and warns about one it keeps. Any other stream dropped or renamed in the YAML survives on the cluster, still bound to its old subject filter and still accruing data, and so does a dropped consumer. List a stream there a release after the code stopped using it, because the job runs while the previous version is still serving. Stream **replica count is the one stream field not in the YAML**: it is `NATS_STREAM_REPLICAS` (default `1`), because the right value is per-deployment and `schema/nats/streams.yaml` is baked into the image; the job refuses `< 1` (a present-but-empty env var parses to `0`, which the server would silently coerce to 1, de-replicating every stream) and refuses `> 1` against a non-clustered server, since a standalone NATS accepts the scale-up and only loses the streams at its next restart. The DLQ retry **backoff schedule** (`defaultBackOff()`, `internal/deps/nats/worker.go`) is the one policy hardcoded in Go; `discard: new` and `max_deliver: 5` are YAML fields (`schema/nats/streams.yaml`, `schema/nats/consumers.yaml`), changeable without a code edit. Waiting out an outage uses up none of those deliveries in the events and profile workers: their `WorkerConfig.CheckStore` has them hold their messages and fetch no more until ClickHouse or Postgres is back (see [`docs/architecture/clickhouse.md`](docs/architecture/clickhouse.md)). `pug events restore` brings back what still ends up in `dlq-events`, and `pug profiles restore` what ends up in `dlq-profiles`.
- **OpenTelemetry**: `internal/deps/telemetry/` (`SetupSDK`; OTLP-vs-stdout auto-detected from the `OTEL_EXPORTER_OTLP_*` endpoint vars, no `PUG_OTEL`), per-component instrumentation, slog bridge vs stdout handler, error-recording convention and exceptions (a canceled request is not a server error: `RecordError` skips it, its ERROR logs become WARN and a server fault answers CANCELED, so new code needs no cancel check, but a `recover` or a follow-up to a committed write detaches with `context.WithoutCancel` to stay an error), and how an RPC's logs and span get its `org_id`/`project_id` (`telemetry.SetTenant`; a new public RPC that serves one tenant's data must call it, as `GetSharedDashboard` does); see [`docs/architecture/telemetry.md`](docs/architecture/telemetry.md)
- **MCP server**: the shared analytics API (`list_projects`, dashboards, chart notes, goals, ideas, email choices, tracking health, insights, findings, activity and profile reads; `upsert_dashboard`, `update_email_subscription` and the create, update and delete tools of chart notes and goals write) exposed as Model Context Protocol tools at `/mcp`. Every tool but `list_projects` (`shared.projects.v1`) takes a required `project_id` (`runtime.WithExtraProperties` in `registerTools`), even though a key already names its project, since a token call without it is refused with a message naming `list_projects`. The generator requires a field only for `google.api.field_behavior`, which pug never sets, and of protovalidate's rules reads only `(buf.validate.oneof).required`, so the renamer adds every field `(buf.validate.field).required` marks to each input schema at every depth (`required.go`), never to an output schema: clients check results against those. go-sdk doesn't check arguments against the schema, so protovalidate stays the only enforcement. A thin adapter in `internal/app/server/mcp/`: every tool call re-enters the real Connect stack in-process via a loopback client, so validation/auth/authz run identically to an external API call (no duplicated logic).
  - **`mcp.Mount(mux, loopback, repo, oauth)` is the single entry point**: it builds the tool handler, builds its own auth boundary (`WithMCPAuth`) from the repo and `oauth.Grants`, registers both `/mcp` and `/mcp/`, and fails startup on codegen drift. It does **not** accept an `authn.AuthFunc`: admitting a dashboard JWT or a public key is unrepresentable by construction, and `server.start` and the test harness go through the identical call so the endpoint can't be wired one way in tests and another in production.
  - **OAuth (`PUG_API_BASE_URL`)** makes pug the authorization server for its own `/mcp`, so Claude and ChatGPT connect by signing in. The zero `mcp.OAuth` is off: private keys only, and a plain 401. On, `Mount` also serves the protected resource metadata, the authorization server metadata and `POST /oauth/token` (`oauth.go`, CORS `*`), and a 401 at `/mcp` carries `WWW-Authenticate: Bearer resource_metadata=...`, the only thing that starts a client's sign-in. The authorization endpoint is the dashboard's consent page, backed by `dashboard.mcpgrants.v1.MCPGrantsService`; grants, codes and tokens live in `core/mcpgrants`, and clients identify themselves with a metadata document (`internal/cimd`), never DCR. The loopback presents the caller's credential again (a key in `x-api-key`, a token in `Authorization`) and marks the context, without which the shared services' `WithDualAuth` refuses a token.
  - **`toolPolicy` (`rename.go`) is the single source of truth for the tool surface**: one row per generated tool, either `expose("curated_name", "Title")`, `exposeWrite("curated_name", "Title")` or `hide("why")`. Naming and exclusion are the same cell, so they cannot disagree. Every exposed tool is registered with its title, `readOnlyHint: true`, `destructiveHint: false` and `openWorldHint: false`, except an `exposeWrite` row, which gets `readOnlyHint: false` and `destructiveHint: true` so Claude asks before each call. Claude's connector directory requires the title and the right hint, and ChatGPT's requires all three hints explicit, so a tool that writes must use `exposeWrite`. Keyed off the generated `Tool` vars, so an upstream rename/removal breaks it at **compile** time; a tool with no row, a stale row, a duplicate curated name, and a hidden tool that reaches registration all fail **startup** (`registerRenamed`, which runs `checkComplete`; the `*renamer` never escapes, so the check can't be skipped). Hidden today: the GDPR erasure RPCs (irreversible, never LLM-callable) and the WIP insights `SegmentUsers` (still served as a Connect RPC). Profiles `List` (server-streaming) is never generated.
  - **An RPC's leading proto comment becomes its MCP tool description**, shipped verbatim to the model: proto comments on these services are runtime behavior, not documentation. The server's `instructions` string is pinned against `toolPolicy` by a test, since prose has no compile-time link to the table.
  - **What an assistant has to know about one insight type goes into its guide**, `internal/core/insights/guide/<type>.md`, which `get_insights_guide` hands out, and not into the comment on `rpc Query`: clients cut a description at 4,096 characters. The comment has one line per type. Names in backticks have to exist, and each guide ends with a request that works; tests check both. See [`docs/architecture/insights.md`](docs/architecture/insights.md#guides-for-assistants)
  - **Panics must be contained** (`connect.WithRecover` + a backstop `recover` in `loopbackClient.Do`) and **tool calls are deadline-bounded** (`toolCallTimeout`): the go-sdk runs tool handlers on a jsonrpc2 goroutine with no panic recovery and with cancellation detached, so an uncontained panic would kill the process for every tenant and an abandoned call would leave its ClickHouse query running. `Stateless: true` is load-bearing: it is what binds each tool call's credential to its own request context.
- **SDK compatibility**: checking every supported SDK release against a server, by recording what it sends and replaying that. Each SDK repository's CI runs its own check script through `cmd/sdkcheck`'s capture proxy against hosted, verifies the capture (every answer as expected, every accepted event and trait readable back through the read API) and keeps it as a workflow artifact, named `sdk-capture-<sdk>-<version>` only for a release or backfill run that passed, which is all Leo imports. The proxy redacts the CI project's keys only in request headers and query, so the finish action scrubs the directory whatever happened before it and uploads only when the scrub succeeded; a `capture.json` that can't be loaded counts as holding a key. `replayCapture` (`internal/sdkcompat/replay_test.go`) replays a capture against the commit under test, its real server and workers on the test containers, holds each answer to hosted's by what the SDK does with it, and reads ClickHouse back for the exact types sent; `TestReplayFixture` replays `testdata/fixture`. Format, script contract, the replay's steps and local runs against `TestDevStack`: see [`docs/architecture/sdk-compat.md`](docs/architecture/sdk-compat.md)

## Code Style

- Standard Go conventions. Use slog for logging. Run `goimports -w` (a strict superset of `go fmt`) on edited files. A PostToolUse hook auto-runs `goimports` on every `Edit`/`Write` tool use, so manual invocation is only needed when edits bypass the hook (batch refactors, IDE edits, merge resolutions).
- Always use context-aware slog variants (`slog.InfoContext`, `slog.ErrorContext`, `slog.WarnContext`, `slog.DebugContext`) instead of `slog.Info`, `slog.Error`, etc.
- Always use `slogx.Error(err)` (from `internal/slogx`) for logging errors. Never use `slog.Any("error", err)` or `slog.Any("err", err)`.
- Never pass sentinel errors directly to `connect.NewError`. Always create an explicit client-facing message with `errors.New("...")`. Sentinel errors are internal and their strings must not leak to API consumers.
- Pair `slog.ErrorContext` with `telemetry.RecordError(ctx, err)` at the layer that **detects** the error (executor / service / worker / query helper); downstream handlers and wrappers only translate to `connect.NewError(...)`; never re-log or re-record. Full exceptions (client-input errors, defer-cleanup, wrapper disposition logs, pure-passthrough services); see [`docs/architecture/telemetry.md`](docs/architecture/telemetry.md).
