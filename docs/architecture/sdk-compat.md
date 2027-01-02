# SDK compatibility

> **Status: THE RECORDING SIDE AND THE REPLAY ARE BUILT.** Written 2026-12-08 with
> `cmd/sdkcheck`, `internal/sdkcompat` and the two composite actions in `.github/actions/`, then
> the replay of a capture against a pug build. The first captures and the release gates come
> next, and this doc grows with them.

## Why

Each SDK release talks to pug in its own way: the requests it builds, the encodings it sends,
the answers it relies on. To know before a server release that every supported SDK release
still works with it, pug keeps a recording of what each release really sent, a capture, and
replays it against the new server. This doc covers how a capture is made: the check each SDK
repository runs against hosted (`https://api.pugs.dev`), the `sdkcheck` tool that records and
verifies it, and the format pug keeps; then how pug replays one.

## How a check runs

An SDK repository's workflow runs three steps:

1. **`pug-sh/pug/.github/actions/sdk-check-start`.** It builds `sdkcheck` with pug's Go, mints a
   run ID (`sdkcheck runid`: `sdkcheck-` and 16 hex digits), and starts the capture proxy on
   `127.0.0.1:8787`, pointed at hosted. It exports `PUG_CHECK_BASE_URL` (the proxy) and
   `PUG_CHECK_RUN_ID` to the job.
2. **The SDK's check script**, against `PUG_CHECK_BASE_URL`. The proxy forwards each request to
   hosted, except a main run's erasures, which it answers itself, and records each request with
   its answer.
3. **`pug-sh/pug/.github/actions/sdk-check-finish`.** It stops the proxy, which writes
   `capture.json`, builds the SDK's protos from the BSR at its `PROTO_COMMIT`, verifies the
   capture, scrubs the directory of any key, and keeps it as a workflow artifact. Given the check
   script's outcome, it then fails the job for a failed script, unless hosted was behind.

The artifact of a release or backfill run that passed, whose check script's outcome was passed as
`success` and whose hosted wasn't behind, is named `sdk-capture-<sdk>-<version without v>`, the
only name Leo imports into pug. Every other run's is `sdk-check-<sdk>-<run ID>-<run attempt>`.

### The actions

| Action | Input | |
|---|---|---|
| start | `sdk` | the SDK's repository name, such as `sdk-go` |
| start | `version` | the version under check, with or without its leading v |
| start | `proto-commit` | the BSR commit of pug's protos the SDK is generated from, its `PROTO_COMMIT` |
| start | `mode` | `main` for a push to main or a same-repository pull request, `release` before a publish, `backfill` for a release captured later |
| start | `upstream` | where the proxy forwards to; `https://api.pugs.dev` |
| start | `listen` | where the proxy listens; `127.0.0.1:8787` |
| finish | `sdk`, `version`, `proto-commit`, `mode` | as for start |
| finish | `hosted-behind` | `warn` or `fail` when hosted is behind; empty warns in a main run and fails in any other |
| finish | `check-outcome` | the check script's `outcome`, for a script run with `continue-on-error`; empty leaves the job's result to the workflow and names no capture |

start's outputs are `base-url`, `run-id` and `dir`, the capture directory
(`$RUNNER_TEMP/sdk-check`). It exports `PUG_CHECK_BASE_URL`, `PUG_CHECK_RUN_ID` and
`PUG_CHECK_MODE` to the steps after it.

```yaml
jobs:
  check:
    runs-on: ubuntu-latest
    env:
      PUG_CHECK_PUBLIC_KEY: ${{ secrets.PUG_CHECK_PUBLIC_KEY }}
      PUG_CHECK_PRIVATE_KEY: ${{ secrets.PUG_CHECK_PRIVATE_KEY }}
    steps:
      - uses: actions/checkout@<commit> # vN
      - uses: pug-sh/pug/.github/actions/sdk-check-start@<commit> # vX.Y.Z
        with:
          sdk: sdk-go
          version: v0.0.3
          proto-commit: 8b5d0680b10c4693b4d9d15d3dbfc663
          mode: main
      - uses: actions/setup-go@<commit> # vN
        with:
          go-version-file: go.mod
      - id: check
        continue-on-error: true
        run: go -C check run .
      - if: ${{ !cancelled() }}
        uses: pug-sh/pug/.github/actions/sdk-check-finish@<commit> # vX.Y.Z
        with:
          sdk: sdk-go
          version: v0.0.3
          proto-commit: 8b5d0680b10c4693b4d9d15d3dbfc663
          mode: main
          check-outcome: ${{ steps.check.outcome }}
```

- **The keys go in the job's environment.** The proxy, the verifier and the scrub read them
  there; the script uses them to set up the SDK. They are the CI project's on hosted.
- **The start action puts pug's Go first on `PATH`.** A Go SDK sets up its own Go after it, as
  above.
- **Run the script with `continue-on-error`, and pass its outcome as `check-outcome`.** A failed
  script then still gets its report and a scrubbed capture, and the finish action's last step
  fails the job for it, unless hosted was behind: the SDK held what the script needed, and verify
  has said so. Such a run's artifact is never named `sdk-capture-*`, and neither is the artifact
  of a workflow that doesn't pass `check-outcome`: under `continue-on-error` the job's status
  can't say the script failed.
- **Say how a hosted that's behind counts.** A main run warns by default, so a check isn't red for
  days until hosted is upgraded to a release that serves the minor, and a release run fails, since
  that release would hold for every hosted customer. An SDK whose main commits must pass before
  they can be tagged, as sdk-go's and sdk-ios's must, passes `hosted-behind: fail`. A run told to
  warn still passes, but its artifact is never named `sdk-capture-*`: the SDK held what the
  capture should exercise.
- **Give both actions the same `mode`, and leave `PUG_CHECK_MODE` to start.** Only release and
  backfill runs may erase. In a main run the proxy answers the profiles service's `Delete` and
  `DeleteDataSubject` itself, with `permission_denied` (HTTP 403), and forwards nothing. The
  check then fails, since its exchange failed and a main run asked to erase. A mode that differs
  between the actions fails the check the same way.
- **Pin both actions to a commit** with the release tag in a comment, as with any action.

## The check script

The script is the SDK's own code, in its language, driving its public API the way an app
would. It reads:

| Variable | |
|---|---|
| `PUG_CHECK_BASE_URL` | the capture proxy, which the SDK takes as its base URL |
| `PUG_CHECK_PUBLIC_KEY` | the CI project's public key |
| `PUG_CHECK_PRIVATE_KEY` | its private key |
| `PUG_CHECK_RUN_ID` | the run ID |
| `PUG_CHECK_MODE` | `main`, `release` or `backfill`, start's `mode` |

What it must do:

- **Set up** the SDK with the key an app of its kind uses: the public key for browser, mobile
  and Flutter, the private key for server SDKs and crawlers.
- **Tag the run.** Distinct IDs are `<run>-user-<n>`, external IDs `<run>-profile-<n>`, and the
  profile made only to be erased `<run>-erase`. Every event carries the custom property
  `sdkcheck_run` set to the run ID, where the SDK allows custom properties. An identify may carry
  it as a trait too, which lets a server SDK's list read filter to the run.
- **Send events** covering every `PropertyValue` case the SDK can send, the int
  9007199254740993 (above 2^53) among them, and at least one typed event from `common.events`.
- **Send one event the server refuses** and the SDK lets through, marked with the custom property
  `sdkcheck_expect` set to `refused`: a string property over 1024 characters is one. The batch's
  answer must list exactly that event invalid and accept the rest. Leave it out only where the
  SDK's own validation stops every such event.
- **Identify** with traits, and call every other write hosted serves at least once. Leave out
  writes to a package hosted doesn't serve, such as `sdk.devices.v1`.
- **Server SDKs read.** Call every read method at least once, filtered to the run where the
  method allows. Paginate only a run-filtered read, with a page size smaller than what the run
  wrote. Erase `<run>-erase` only when `PUG_CHECK_MODE` is `release` or `backfill`: each erasure
  runs mutations on hosted's ClickHouse, and the proxy of a main run refuses one.
- **Finish.** Flush, shut down, and exit non-zero if the SDK logged any error or warning other
  than the refused event's.

## What verify checks

`sdkcheck verify` passes a capture when:

1. The SDK could run, if it asked `CheckCompatibility`: every answer it acted on serves each
   package it required, at that minor or a later one, as served or deprecated. Otherwise the SDK
   held what needs the package, so nothing is read back. When hosted is behind, listing the
   package at an earlier minor, not at all or turned off, or not serving `CheckCompatibility`,
   `hosted-behind` decides: a warning that passes, or a failure. A package hosted no longer
   serves, a status the SDK doesn't know, or no answer but refusals the SDK retries fails in
   every mode.
2. Every exchange but `CheckCompatibility`, which the SDK retries, was answered with success,
   except the batch holding the refused event, whose answer lists exactly that event invalid.
3. In a release or backfill run, every erasure the run asked for completes within
   `--erasure-timeout` (20m), as `GetDeletionRequest` reads it with the private key, before the
   read-back starts. Hosted completes an erasure some time after answering the request for it,
   and until then the profile's events still read back. The wait reads each request at most
   every 15 s, and tries a failed read again until the timeout, unless hosted refused it as
   `unauthenticated`, `permission_denied` or `invalid_argument`, which asking again can't change.
   Each read has a quarter of the timeout, up to 30 s, so a read that stalls fails on its own and
   the wait goes on to the other requests.
4. The read-back finds the run's data through the read API with the private key, within
   `--timeout` (3m): every accepted event with its kind, distinct ID and each property the script
   set, every identify's traits on its profile, and every erased profile gone. Every read passes
   `include_bots: true`, since hosted tags some of the checks' traffic as bots.
5. A main run asked to erase nothing, whether or not its proxy let the request through.
6. The directory holds no key and is under 1 MiB.

The read-back goes to the server the capture was made against, its `server.url`, unless
`--read-url` names another. The read API returns properties as a `google.protobuf.Struct`, so it
can't show exact types or an int64 above 2^53; the replay checks those.

A release or backfill job waits for its erasures and then for the read-back, so the job's
`timeout-minutes` must cover both timeouts on top of its other steps.

## The capture

A capture is a directory of three files:

- **`capture.json`**, the recording.
- **`descriptors.binpb.gz`**, the SDK's protos for the packages the capture calls, a gzipped
  `FileDescriptorSet`, so a body decodes as that SDK release built it.
- **`readable.json`**, `capture.json` with every body decoded through those descriptors, for a
  person to read. It is derived: `sdkcheck readable --dir D` writes it again.

`capture.json`, format 1:

| Field | |
|---|---|
| `format` | `1`; a reader refuses any other |
| `sdk`, `version` | the SDK's repository name, and its version without the leading v |
| `proto_commit` | the BSR commit the SDK's protos come from |
| `captured_at` | when the proxy stopped |
| `server.url`, `server.version` | the server the capture was made against, and the version its `CheckCompatibility` answered; verify fills the version |
| `run_id` | the run ID |
| `requires` | each package's minor the SDK said it needs in its first `CheckCompatibility`; verify fills it, leaving out a negative minor with a note |
| `exchanges` | in order: `request` (`method`, `path`, `query`, `header`, `body`) and `response` (`status`, `code`, `header`, `body`); `code` is the Connect code, empty on success; a body is base64 of the bytes as sent, compressed if they were |

CORS preflights are exchanges too.

**Streams.** The proxy reads each answer whole before handing it on, so the SDK gets a
server-streaming answer all at once, after the stream has ended. A check script's streams end,
so this changes when their messages arrive, not what they are.

**Keys.** The proxy replaces the CI project's two keys in each request's header values and
query with `{{public_key}}` and `{{private_key}}`, as written. A key the query carries
percent-encoded, as `prv%5F...`, which the server decodes before it reads it, stays, and so does
a key anywhere else, such as a path, a body or an answer. Either fails verify, and
`sdkcheck scrub` then deletes `capture.json` and `readable.json`, the two files an exchange can
put it in. The finish action runs the scrub whatever happened before it and keeps the directory
only when the scrub succeeded, so a run whose scrub couldn't run keeps nothing. A proxy the stop
step didn't see exit, as when a cancellation cut that step short, is killed before the scrub
looks, since it writes the capture when it ends. A file the scrub can't read, or a
`capture.json` it can't load, counts as holding a key.

**Size.** The directory stays under 1 MiB. Bodies are never trimmed, since the replay sends the
SDK's exact bytes; the script keeps uploads small instead.

## Running a check locally

`TestDevStack` runs pug's real server and workers on the test containers until interrupted:

```sh
GOFLAGS=-trimpath=false go test ./internal/sdkcompat -run TestDevStack -dev-stack -timeout 0 -v
```

It prints `PUG_CHECK_UPSTREAM`, `PUG_CHECK_PUBLIC_KEY` and `PUG_CHECK_PRIVATE_KEY`; export all
three. An SDK's `make sdk-check` builds `sdkcheck` from `PUG_DIR` (`../pug` by default) and runs
the proxy, the script and verify against `PUG_CHECK_UPSTREAM`. It isn't `check`, which an SDK
may already have, as sdk-go does for its lint and tests. By hand, from pug:

```sh
go build -o bin/sdkcheck ./cmd/sdkcheck
run=$(bin/sdkcheck runid)
bin/sdkcheck proxy --dir /tmp/sdk-check --sdk sdk-go --version 0.0.3 \
  --proto-commit 8b5d0680b10c4693b4d9d15d3dbfc663 --run-id "$run" --mode main \
  --upstream "$PUG_CHECK_UPSTREAM" &
# run the SDK's script with PUG_CHECK_BASE_URL=http://127.0.0.1:8787, PUG_CHECK_RUN_ID="$run"
# and PUG_CHECK_MODE=main, then stop the proxy, which writes the capture as it exits:
kill %1 && wait
go tool buf build buf.build/pugsh/pug:8b5d0680b10c4693b4d9d15d3dbfc663 --exclude-source-info \
  -o /tmp/sdk-protos.binpb
bin/sdkcheck verify --dir /tmp/sdk-check --descriptors /tmp/sdk-protos.binpb --mode main
```

verify prints its report and exits 1 on any problem. `TestToolRoundTrip` runs the same tool
against the same stack with a Go client standing in for an SDK; `-update` rewrites
`internal/sdkcompat/testdata/fixture`.

## Reading a failure

The report goes to stdout and the job summary: a title saying passed or failed, the run ID and
server, the problems, the notes, then a table of every exchange with its HTTP status and Connect
code. Under Actions, stdout stops workflow commands for the report, behind a token new each run,
so nothing hosted answered, such as its version, can run as one; the warnings print after it.
The finish action prints the proxy's log in its first step, where a request upstream
failed appears by its exchange number, with any key in its method, path or error replaced, and
the artifact holds `readable.json` with every body decoded. Each problem says where it is:

- **`exchange N (POST /path) answered <code> (HTTP <status>)`.** Hosted refused a request; the
  answer's body is in `readable.json`.
- **`event N refused: ...`** or **`identify N refused: ...`.** A batch's answer listed an item
  invalid that the script didn't mark refused.
- **`the refused event was accepted`.** Hosted took what it should have refused.
- **`the refused event wasn't listed invalid`.** Hosted also dropped an event it didn't list, so
  the refusal went unchecked. Hosted lists an event that breaks a rule before anything else can
  drop it, so the drop is never taken for the refusal.
- **`dropped without being listed invalid`.** Hosted dropped an event for a reason of its own,
  such as `salt_unavailable`; the problem names each reason.
- **`the answer counts ...`.** An answer's counts don't add up to what was sent.
- **`sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69) serves 3`.** Hosted is behind: it
  serves an earlier minor than the SDK needs, or doesn't serve the package, has it turned off, or
  doesn't serve `CheckCompatibility` at all, so the SDK held what needs it. As a warning, the run
  passes and the job shows it as an annotation; it clears once hosted is upgraded to a release
  that serves the minor.
- **`api.pugs.dev (0.0.69) no longer serves sdk.events.v1, which ...`** or **`marks
  sdk.events.v1 with status N`.** The SDK is too old for hosted, or hosted answered a status the
  SDK doesn't know; either fails in every mode.
- **`hosted never answered CheckCompatibility with a success`.** Every answer was a refusal the
  SDK retries, so it held everything.
- **`not readable after 3m0s`.** Accepted, but never readable through the read API: ingestion is
  behind, or the data went somewhere the read-back doesn't look.
- **`properties["k"]: sent X, read back Y`.** A value changed between the SDK and the read API.
- **`erasure request "R" (exchange N): still PENDING after 20m`**, or `still PROCESSING`. Hosted
  hadn't completed the erasure the exchange asked for, so it is behind on erasures.
- **`erasure request "R" (exchange N): FAILED (reason)`.** Hosted gave up on the erasure, for the
  reason given.
- **`erasure request "R" (exchange N): not found`.** The server read from doesn't know the
  request the answer named, such as when `--read-url` names another server.
- **`erasure request "R" (exchange N): unauthenticated: ...`**, or `permission_denied` or
  `invalid_argument`. Hosted refused to read the request, typically for the private key. It is
  reported at once, since the answer won't change.
- **`erasure request "R" (exchange N): unread after 20m: ...`.** The last read of the request
  failed, for the error given, and none succeeded after it before the timeout. When an earlier
  read had found the request open, the problem ends with what it found, such as
  `(it last read PENDING)`: the erasure may have completed while the reads failed, so look at the
  error before the backlog. With no error after the timeout, the wait ran out while the request's
  first read was still waiting for an answer.
- **`the erasure's answer carries no request id`.** The answer can't say when the erasure
  completed, so the check doesn't wait for it.
- **`a main run asked to erase, at exchange N`.** Erasure belongs in release and backfill runs.
  When the proxy answered it, the exchange also failed with `permission_denied` (HTTP 403); when
  start was given another mode, it went through to hosted.
- **`Cloudflare challenged the runner ...`.** Hosted's Cloudflare blocked the runner; no SDK is
  at fault.
- **`capture.json: exchange N request body holds an API key`.** The SDK sent a key outside the
  header and query the proxy redacts. `capture.json` and `readable.json` are deleted, and a note
  says so.
- **`the check couldn't finish: ...`.** verify stopped part way, such as on descriptors that
  can't decode the capture.

Notes say what a check left unchecked and why, such as an int64 above 2^53.

## Replaying a capture

`replayCapture`, in `internal/sdkcompat/replay_test.go`, replays one capture against the pug of
the commit under test: its real server and workers on the test containers, as `TestDevStack`
runs them. `TestReplayFixture` replays `testdata/fixture`; the SDKs' captures join it with the
release gates.

1. **What hosted promised.** The replay reads from hosted's answers which events it accepted,
   which identifies it took and which profiles it erased. A capture in which hosted accepted no
   event would pass having checked nothing, so it is refused before the stack is used.
2. **A project of its own.** Each replay makes a fresh project and puts its keys where the
   capture has `{{public_key}}` and `{{private_key}}`.
3. **Each exchange in order, as the SDK sent it.** The method, path, query, headers and body
   bytes go as captured, compressed if they were. The replay adds no header of its own, neither
   Go's `User-Agent` nor an `Accept-Encoding`, so a request with no `User-Agent` reaches the stack
   without one, as the proxy sent it to hosted. It follows no redirect. Two things change, and a
   body that changes is encoded again as it was:
   - every `google.protobuf.Timestamp` the SDK sent moves forward by the whole seconds since
     `captured_at`, so it lands as long before now as it did before the capture stopped, and a
     cookieless event still falls in the today-or-yesterday window ingest keeps;
   - a value hosted minted that a later request sends back, such as a profile ID, becomes the one
     the stack minted in its place. One the stack didn't mint is a problem at the exchange whose
     answer should have carried it.
4. **Before each read**, a path under `/shared.`, the replay waits up to 30s for ClickHouse to
   show what the exchanges before it wrote. A read that goes ahead unsettled says what it missed.
   It then refreshes `property_keys_profile_current_mv`, the view `GetFilterSchema` lists profile
   keys from, which otherwise refreshes every five minutes and rebuilds from every profile, the
   run's included. Event keys need no refresh, since they fill on insert.
5. **Each answer is held to hosted's** by what the SDK does with it. A change that makes the SDK
   do worse fails: a code it treats worse, an item hosted accepted that the stack refuses, a value
   hosted answered that the stack answers otherwise or not at all. A change toward success passes,
   since an old SDK always meant its requests to succeed. `CheckCompatibility` is held to what the
   SDK asked: each package it requires must be served or deprecated, at the minor it needs or a
   later one, since the SDK holds everything that needs any other. A read is held only to what the
   run wrote: an item counts when it carries the run ID, and in it a string the run sent and a
   property or trait under a key the run sent. What the server makes up, such as an ID or a time,
   isn't compared. Nor are the items of a project-wide read, such as the filter schema's keys,
   which carry no run ID: hosted's list holds keys earlier runs sent, which a fresh project can't
   have.
6. **The stores are read back** after the last exchange, for up to 1m, from ClickHouse rather
   than the read API, so a value reads as stored: every event hosted accepted, each property in
   the type and with the value the SDK sent, an int64 above 2^53 included; each profile with its
   traits; and each erased profile gone, with the events it had before.

A problem names the SDK release and where it is, with the SDK's row on the compatibility page:

```text
sdk-go 0.0.3, exchange 1 (POST /sdk.events.v1.EventsService/BatchCreate): hosted answered 8 accepted; the candidate answered 7
  https://compat.pugs.dev/#sdk-go
```

A read-back problem names the item too, as `exchange 1, event 0 (<event ID>): not stored after
1m`. Problems hosted had of its own were verify's to report when the capture was made, so the
replay leaves them out: a capture that failed is never imported.

## Retiring a major

A capture leaves pug's tree in one way only: the PR that retires the major its SDK release calls.
That PR adds the major's `unimplemented` stub for its paths and deletes every capture that calls
them, each a directory under `testdata/sdk-captures/<sdk>/<version>/`, where Leo's import PRs put
them. The PR is the record of the decision. A capture's expected answers are never edited, and a
deprecated major's captures stay, and keep passing, until that PR.
