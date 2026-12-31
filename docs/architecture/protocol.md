# SDK Protocol Versions and CheckCompatibility

Detailed reference for SDK protocol versions (`proto/public/protocol/v1`,
`internal/protover`, `cmd/protocol`, `internal/app/server/rpc/public/protocol`).
Read this when you change a proto under `proto/sdk/` or `proto/shared/`, when
you deprecate, configure or remove an SDK-facing package, or when `make rpc` or
CI complains about protocol minors.

An SDK built against a newer server can send what an older server can't read,
and until now it found out by losing data: an older server drops an event whose
new value type it doesn't know, and answers a call it doesn't have with
`unimplemented`, on which every SDK drops the batch for good. CheckCompatibility lets an SDK
ask first. Each SDK-facing package carries a minor, raised whenever its contract
changes, and CheckCompatibility says which minor this server serves, so an SDK that needs
more keeps its data until the server is upgraded.

The words are the same everywhere: in the SDKs' messages, on the compatibility
page (https://compat.pugs.dev) and in the server's log. A version is
"sdk.events.v1 minor 4", and an SDK that keeps its data until the server is
upgraded is "holding".

## 1. CheckCompatibility

`/public.protocol.v1.ProtocolService/CheckCompatibility`, in
`proto/public/protocol/v1/protocol.proto`. The request names the SDK as its
repository (`sdk: "sdk-go"`), its release (`sdk_version: "0.2.0"`), and in
`required_minors` each package its enabled operations call, with the minor it was built
against; an opt-in feature that is switched off is absent. The answer is the
same for every caller: each SDK-facing package of this release with its minor
and status, and `server_version`.

- **No key.** Services under `sdk/` require a key, and calls without one live
  under `public/`. Without a key, an SDK also learns the protocol when its key
  has been revoked. CheckCompatibility is mounted with the SDK CORS rules (any origin, no
  credentials) and `authzspec.Public`.
- **GET, and cached.** `idempotency_level = NO_SIDE_EFFECTS` lets Connect
  clients send it as a GET, which a browser sends as a simple request, with no
  preflight:

  ```
  GET /public.protocol.v1.ProtocolService/CheckCompatibility?connect=v1&encoding=json&message=%7B%7D
  ```

  The answer carries `Cache-Control: public, max-age=300`, since it changes only
  with a deploy. The URL carries the request, so each SDK release caches its own
  answer, and a browser serves repeat page loads from its HTTP cache. POST works
  too, in JSON or binary; the browser and sdk-crawlers use JSON and need no
  generated code.
- **It never refuses a future SDK.** The request's only rules are sizes: `sdk`
  and `sdk_version` up to 64 characters, at most 64 `required_minors` entries, each
  name up to 128. Unknown fields are ignored. `required_minors` never changes the
  answer; the server reads it only to warn and count (section 7).

Each package in the answer has one of four statuses:

- `PACKAGE_STATUS_SERVED`: served at the minor given. An operation whose package is
  served at the minor it needs or higher runs; below that the server is behind,
  and the SDK holds the operation.
- `PACKAGE_STATUS_DEPRECATED`: still served, and going away. `sunset_date`, once decided, is
  the first day a pug release may stop serving it. The SDK runs, and warns once.
- `PACKAGE_STATUS_DISABLED`: this release has the package, but this server isn't
  configured to serve it (section 5). The SDK holds an always-on operation and
  turns an opt-in feature off.
- `PACKAGE_STATUS_REMOVED`: no longer served, so the SDK is behind. It holds, and says
  to upgrade the SDK.

Any other status, `PACKAGE_STATUS_UNSPECIFIED` included, holds too, with a message to
upgrade the SDK: holding loses nothing, and running on a status the SDK can't
read might. So a status added later holds every SDK release with CheckCompatibility
(section 5).

A package missing from the list means the server is behind: a removed package
keeps its entry forever, so a server that doesn't list a package is older than
it. A server older than CheckCompatibility answers CheckCompatibility itself with `unimplemented` (HTTP
404), and SDKs read that as behind too. How each SDK holds, retries and words
its messages belongs to the SDKs; this page covers the server.

## 2. Packages and minors

A package has a minor when it has a service under `proto/sdk/` or
`proto/shared/`: those are the packages an SDK calls. The first release with
CheckCompatibility versions seven, all at minor 1: `sdk.events.v1`, `sdk.profiles.v1`,
`shared.activity.v1`, `shared.dashboards.v1`, `shared.insights.v1`,
`shared.profiles.v1` and `shared.projects.v1`. Three more are compiled in but
not served (`sdk.devices.v1`, `shared.campaigns.v1`, `shared.delivery.v1`):
`protocol.json` lists them as `unserved`, and each gets a version, starting at
1, in the release that serves it. `shared.findings.v1`, `shared.annotations.v1`,
`shared.goals.v1`, `shared.trackinghealth.v1`, `shared.alerts.v1`, `shared.ideas.v1`,
`shared.savedevents.v1` and `sdk.recordings.v1` have joined since, each at minor 1.

A package's major is the version in its name, `v1` in `sdk.events.v1`. A new
major is a new package, with minors of its own.

Other packages have no minors. `public/` and `dashboard/` serve the dashboard
app, which ships in lockstep with the server. `public.protocol.v1` holds CheckCompatibility
itself, which only ever gains fields and never gets a v2. `workers/` holds the
messages the server and its workers exchange, which no SDK sees.

A package's minor rises when its contract digest changes. The digest
(`protover.Digest`) is sha256 over a canonical rendering of the package's files
and every pug file they import, transitively, read from the built descriptors.
It covers every message, field, enum, service and method:

- fields: name, number, JSON name, type, cardinality, presence, packing, map key
  and value, oneof, default, UTF-8 validation and delimited encoding;
- enums, open or closed, with their values;
- methods: name, input, output, streaming and idempotency level;
- every option on those, protovalidate rules included.

It leaves out:

- comments, and file options such as `go_package`, which never reach the wire;
- `deprecated` markers, since deprecating changes no contract;
- edition features as written: their effect is rendered field by field, so a
  wire-identical move to a new edition changes nothing;
- files under `google/`, `buf/` and `public/protocol/`;
- the package's `internal` messages and everything nested in them (section 3).
  What they contain still counts wherever an SDK-facing message uses it.

So, with today's imports:

- a new value type in `common/v1/property_value.proto` raises `sdk.events.v1`,
  which imports it, and nothing else;
- a new filter in `common/v1/filters.proto` raises `shared.activity.v1`,
  `shared.goals.v1`, `shared.ideas.v1`, `shared.insights.v1`, `shared.profiles.v1` and
  `shared.savedevents.v1`, which import it, and `shared.dashboards.v1` and
  `shared.findings.v1`, which import insights, but not `sdk.events.v1`;
- `shared.dashboards.v1`, `shared.findings.v1` and `shared.profiles.v1` import
  `shared/insights/v1/insights.proto`, because a dashboard's tiles, a finding and
  a list of a funnel's people hold insight queries, so every raise of
  `shared.insights.v1` raises all three too. That is by design;
- a typed event added to `common/events/v1` raises nothing, since no versioned
  package imports it;
- tightening or loosening a validation rule raises the minor (section 5 says
  when it also needs a new major).

A pull request raises a package by exactly one, however many times it changes
it, because minors count from main (section 4).

## 3. protocol.json

`protocol.json`, at the repository root, is the lock. CI compares it, the
server's version table is generated from it, and the compatibility page reads it
from every pug tag.

```json
{"format": 1, "unserved": ["sdk.devices.v1", "shared.campaigns.v1", "shared.delivery.v1"], "packages": {
"sdk.events.v1": {"minor": 1, "status": "served", "internal": ["EventBatch"], "digest": "sha256:933c9f6c..."},
"shared.activity.v1": {"minor": 1, "status": "served", "digest": "sha256:35638d5c..."}
}}
```

Each package is on one line, sorted by name, so two pull requests that raise the
same package conflict in git instead of merging into one raise.

`make rpc` keeps the file. Never edit a minor or a digest by hand: a person
writes only `unserved`, `sunset`, `configurable`, `internal` and the `removed`
status, and runs `make rpc` afterwards.

- `format`, written by the tool: `1`. A reader stops at any other value:
  `protover.ParseLock` refuses it, and the page stops collecting.
- `unserved`, written by a person: packages with a service under `sdk/` or
  `shared/` that no release serves yet. They get no entry. The tool refuses a
  name no such package declares, and a package main already versions: once SDKs
  may call a package, it leaves only as `removed`.
- `minor`, written by the tool.
- `status`, written by the tool except for `removed`: `served`, or `deprecated`
  while the package's service carries `option deprecated = true`. A person
  writes `removed` (section 5), and the tool keeps it. `disabled` is never
  written here: it depends on each server's configuration, and only CheckCompatibility says
  it.
- `sunset`, written by a person: `YYYY-MM-DD`, the first day a pug release may
  stop serving the package. Only on a deprecated package; the tool refuses one
  anywhere else.
- `configurable`, written by a person: a few words saying what a server needs to
  serve the package, such as `"S3-compatible storage"`.
- `internal`, written by a person: the package's top-level messages that only
  the server and its workers exchange, such as `EventBatch`, which the digest
  leaves out. They are listed by hand because nothing in the protos tells them
  apart: leaving out every message no method reaches would also leave out
  `IncomingEvent`, the rules each event an SDK sends is validated against. The
  tool refuses a name that isn't a top-level message of the package, and one a
  method takes or returns at any depth, since leaving that out would hide a
  change an SDK sees.
- `digest`, written by the tool: `sha256:<hex>`.

A field never changes once it ships in a tag. The page reads every tag forever,
so no field is renamed, removed or given a new meaning.

`proto/public/protocol/v1/table.proto`, generated beside it, holds the same
table as file options: one `option (public.protocol.v1.packages) = {...}` per
package, with its name, minor, status, sunset_date and configuration_requirement. It is a proto
file so that the server compiles it in and reads its own versions from the
generated descriptor at run time, and so that every SDK receives it through
`buf export --path public/protocol/v1` and generates the minors it needs from
it.

## 4. The base

`make rpc` runs `make protocol` before `buf generate`. `buf build` writes an
image of `proto/`, and `cmd/protocol` digests each package, reads
`protocol.json` at the base commit, and writes `protocol.json` and
`table.proto`. It prints each package whose minor differs from the base's:
`shared.projects.v1: minor 2 (main has 1)`, or `(new)` for one the base doesn't
have.

Minors always count from main:

- Locally, and in a pull request's CI, the base is the merge base of `HEAD` and
  `origin/main`. A pull request's checkout already contains main, so there the
  base is main itself. `PROTOCOL_BASE` overrides it.
- On a push to main, CI sets `PROTOCOL_BASE=HEAD^1`. `HEAD` is the pull
  request's merge commit, and its first parent is main before the pull request,
  since pug lands every pull request as a merge commit.

For each package, no entry at the base gives minor 1, the base's digest gives
the base's minor, and a different digest gives the base's minor plus one.

`origin/main` is only as new as your last fetch, and the tool can't tell a stale
main from a current one, so run `git fetch origin main` before `make rpc`. CI's
drift job fails a pull request whose `protocol.json` or `table.proto` differs
from what `make rpc` writes:

```
Generated protos or protocol minors are stale. Run: git fetch origin main && make rpc (merge main first if the PR conflicts)
```

**Stacked pull requests.** A pull request stacked on another counts from main
too, so if both change a package, they raise it once between them. When the
lower one lands, main has that raise, and the upper one, if it changed the same
package again, is one raise short. Its base becomes main without a push, so the
rest of CI doesn't rerun: `.github/workflows/protocol.yaml` runs on the base
change instead, and fails it. The fix, on the upper branch: `git fetch origin
main && make rpc`, merging main first if the pull request conflicts.

## 5. Procedures

**Serving a package.** A new package under `sdk/` or `shared/` gets minor 1 at
its first `make rpc`. If no release serves it yet, list it under `unserved`.
When a release does, take it out of `unserved`, run `make rpc`, and mount its
service in the same pull request: the startup checks refuse a versioned package
the server doesn't mount, unless it is configurable.

**Deprecating.** Add `option deprecated = true;` to the package's service, so
generated clients show it too, and run `make rpc`: the status becomes
`deprecated` and the minor doesn't change. The package stays served. Once its
removal date is decided, add `"sunset": "YYYY-MM-DD"` to its entry: the first
day a pug release may stop serving it. CheckCompatibility reports both, and SDKs warn. Before
removing it, read its traffic in the RPC metrics, which carry the service in
otelconnect's `rpc.service` attribute.

**Configuring.** A package the server serves only when configured carries
`"configurable"` in `protocol.json`: a few words saying what it needs, such as
`"S3-compatible storage"`. Two do: `sdk.recordings.v1`, and `sdk.profiles.v1`, which
`PUG_PROFILES_ENABLED=false` turns off. `start()` mounts its service only when the server is
configured for it. Left unmounted, CheckCompatibility reports it as disabled, and both
startup checks accept it (section 6). CheckCompatibility says only what the server can serve;
per-project switches stay in the package's own API.

**Adding a status.** The four statuses are all that the SDK releases know.
Every SDK release with CheckCompatibility holds a package whose status it doesn't know, so a
status added later holds that package in every one of them, until each SDK
ships a release that knows it. The release check is meant to stop such a server
before it ships: its replay half (`docs/architecture/sdk-compat.md`) passes a
captured CheckCompatibility only when each package the SDK requires is served or deprecated
at the minor it needs or higher.

**Removing.** Removing a major is a decision, never a side effect of deleting
files. Its protos stay, frozen, because buf's FILE breaking rules forbid
deleting a file. In one pull request:

1. Mark its entry `"status": "removed"`, drop its `sunset`, and run `make rpc`.
   The entry stays forever, with the last minor and digest it was served at, so
   CheckCompatibility says removed instead of leaving the package out.
2. Unmount its service, and take it out of `servedServices` and the permission
   registry: the startup checks refuse a removed package the server mounts, and
   a registered service it doesn't.
3. Mount a stub in its place. A removed major's paths answer `unimplemented`
   with `sdk.events.v1 is no longer served by this server; upgrade the SDK:
   https://compat.pugs.dev/#sdk.events.v1`, under the SDK CORS rules so browsers
   can read it. An SDK from before CheckCompatibility drops its batch on it, as it would on a
   404; an SDK with CheckCompatibility never calls it. The stub is not a served service:
   mount it on the mux directly, not through `start()`'s `handle`, which records
   what it mounts for the startup checks.
4. Delete that major's SDK captures. The release check replays every supported
   SDK release's captures, and a removed major's releases are no longer
   supported.

**Refusing what was accepted needs a new major.** A change that makes the server
refuse something it used to accept, such as a tighter validation rule, breaks
older SDKs of the same major, even though buf's breaking check lets it through.
It goes into a new major. The digest raises a minor for it, but a minor promises
only additions.

**Except a size limit that no real value reaches.** A maximum length added to stop
abuse stays in the same major, where the digest raises the minor as usual. Check
everything hosted stores first and leave a wide margin, since self-hosted servers
can't be checked. The pull request gives the length of the longest real value, never
the value, and the release notes name the limit.

## 6. Startup checks

`start()` builds CheckCompatibility's answer once, after mounting every other service, from
the table compiled into the binary (`protocolrpc.Table`) and the services it
mounted (`protocolrpc.Answer`). It refuses to start when:

- a mounted `sdk.` or `shared.` service's package has no table entry, or one
  marked removed;
- a table package that is neither configurable nor removed isn't mounted;
- the table holds a status other than served, deprecated or removed, which
  `make rpc` never writes.

The answer lists the table's packages in order: mounted ones as served or
deprecated, with the sunset; configurable ones left unmounted as disabled;
removed ones as removed. It ends with `server_version`.

The check that the mounted services are exactly the authz registry's
(`assertServedServicesMatch`) allows one exception, which the version table
defines: a registered service may go unmounted when its package is configurable
and not removed. The procedure-level check
(`rpc.AssertRegistryMatchesServedProcedures`) is unchanged, and gRPC reflection
advertises only what is mounted.

Tests catch the same mismatches before a deploy does:
`TestVersionTableMatchesServedServices` runs `Answer` over every service the
registry lists, and `TestPermissionRegistryCoversAllProcedures` covers the
procedures.

## 7. Operating

**The warning.** When a caller's `required_minors` names a package this server lacks,
or a higher minor than it serves, CheckCompatibility logs a warning:

```
sdk-browser 0.2.0 needs sdk.events.v1 minor 5; this server serves minor 4. Those clients won't call it until the server is upgraded. https://compat.pugs.dev/#sdk-browser
```

For a package the server lacks, it says "this server doesn't serve it" instead.
Its attributes are `sdk`, `sdk_version`, `package`, `need_minor` and, when the
server serves the package, `serve_minor`. It is a warning, not an error, under
pug's telemetry rules: the cause is the caller's version, not a fault in the
server. The fix is to upgrade the server; the link names the releases that SDK
works with, and for a name that isn't one of pug's SDKs it is the page itself.

CheckCompatibility takes no key, so a caller can claim any SDK, release and
package, and the warning is limited by what a caller can't make up: at most
once an hour per SDK and package this server serves, and once an hour per SDK
for the packages it doesn't serve at all. A name that isn't one of the ten SDKs
pug publishes counts as `other`, as on the counter. Made-up names can neither
flood the log nor crowd a published SDK's warning out of it; the release a
warning names is the first to ask within that hour.

**The counter.** `protocol.check_compatibility_total` counts CheckCompatibility calls by `sdk`, one of the
ten SDKs pug publishes or else `other`, so a caller can't mint series, and by
`outcome`, the worst across the caller's `required_minors`: `server_behind` (a package
missing, or below the minor needed), then `sdk_behind` (a package removed), then
`disabled`, then `ok`. A rising `server_behind` means clients are holding.

**server_version.** The pug release the binary was built from, such as
`0.0.72`. It is `internal/version.Release`, stamped at link time with
`-ldflags "-X github.com/pug-sh/pug/internal/version.Release=..."`:
`release.yaml` passes the tag without its `v` as the Dockerfile's `VERSION`
build arg. A binary built from source without the flag has none, and CheckCompatibility
leaves the field out. Nothing depends on it; it labels captures and support
questions. The linker ignores `-X` for a symbol that doesn't exist, so
`TestReleaseIsStampedAtBuild` builds a binary the way the Dockerfile does and
checks that the release shows up.

**Rolling back.** After a rollback to a server with lower minors, an SDK that
checked within the hour keeps sending until its next check or an
`unimplemented`, and the older server drops what it can't read in that window.

**Self-hosted operators:**

- Route `/public.protocol.v1.ProtocolService/` to the server like the other API
  paths. A proxy that answers 404 there makes a current server look older than
  CheckCompatibility, and SDKs hold everything.
- Upgrade the server first. Each SDK's first release with CheckCompatibility holds everything
  against a server older than CheckCompatibility, so move the server to a release with CheckCompatibility
  before any SDK moves to its first release with CheckCompatibility or a later one.
- Upgrade the server and the workers together. CheckCompatibility speaks for the server
  binary, and an events worker older than the server still dead-letters what it
  can't read.
