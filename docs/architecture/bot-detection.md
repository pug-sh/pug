# Bot detection

> **Status: TAGGING AND TOGGLE BUILT.** Written 2026-08-29; migration 012,
> `internal/botdetect`, `enrichBot` and the `include_bots` toggle
> (`internal/core/insights/bot.go`) were built the same day. The FE toggle
> shipped 2026-08-30, and the SDK check shipped as the opt-in
> `excludeAutomatedBrowsers`. A Cloudflare Transform Rule turns signal 2 on
> (rollout step 3). Signal 4 was added 2026-10-29. One thing changed in
> implementation and is marked **Amended** below: the signals are scoped to
> browser traffic.

## The problem

Some "visitors" are programs: uptime monitors loading a page every minute,
scrapers driving a real Chrome with no screen, SEO tools, Lighthouse runs. They
execute our JavaScript, so they send events exactly like a person, and pug has
no way to tell them apart. They land in every dashboard, mostly as Direct
traffic with one-page sessions.

Classic crawlers (Googlebot, GPTBot) are *not* this problem for the browser SDK:
they mostly don't run JavaScript, so they rarely reach it (Googlebot's rendering
pass is on the list anyway). They only matter for a server-side ingest path,
which `crawler_request` events on `sdk.events` add.

## Today

The ingest handler already reads `CF-Bot-Score` and `CF-Verified-Bot` into the
`bot_score` and `verified_bot` columns. Both need Cloudflare Bot Management, an
Enterprise add-on we will not buy, so both columns are empty and nothing filters
on them. They stay as they are; their meaning ("Cloudflare's score", "a
known-good bot") is not what this design records.

## Design: four signals, one tag, one toggle

Three server-side signals (the user agent, the origin network, the screen
size) and one in the browser. The server *tags*, never drops, what it finds, so
a project owner can include or exclude the traffic per query.

### Signal 1: user-agent list (server)

`github.com/monperrus/crawler-user-agents` (MIT, 1,500 patterns, updated
monthly) as a normal Go dependency. Its Go package pre-parses every pattern at
init (nearly all collapse to plain-string matches in one `strings.Replacer`,
the rest to Go's backtracking-free `regexp` behind a literal pre-filter), so
matching is bounded on a user agent an attacker controls; `botdetect` also caps
the scanned length at 2 KB, since those few regexps rescan per literal hit.
It knows HeadlessChrome, Playwright, Puppeteer, Selenium, Datadog Synthetics,
Checkly and Lighthouse: the things that actually run our JavaScript. Checked once per request (a batch shares one `User-Agent`), not once
per event. The reason recorded is one stable name per list entry
(`HeadlessChrome`, `Googlebot`, `DatadogSynthetics`), derived at startup from the
entry's own example user agent, never the pattern itself (the list stores regex
source, `Googlebot\/`, `S[eE][mM]rushBot`) and never text from the live request,
which would be attacker-chosen.

### Signal 2: datacenter network (server, via Cloudflare)

Cloudflare knows which network (ASN) every request comes from. A Transform Rule
on the zone puts it in a request header (`X-Pug-ASN` set to
`to_string(ip.src.asnum)`), free on every plan, with no IP-range list to
download or keep fresh. The name can't start with `cf-` or `x-cf-`: Cloudflare
refuses to set those. The handler compares the number against a short Go list,
`datacenterASNs`, of networks that only host servers. Unlike `CF-IPCountry`,
which Cloudflare writes itself, a client can send this header too. The rule's
Set overwrites it, so the rule must cover every ingest host, and the origin must
be reachable only through Cloudflare. Without the rule, the header is whatever
the client sent, which can only tag the sender's own events.

Membership rule: a network goes on the list only if essentially nobody browses
from it. Starter list:

| ASN | network | note |
|---|---|---|
| 16509, 14618 | Amazon (AWS) | AWS has dozens of ASNs; these two carry the bulk. Tail: AWS WorkSpaces desktops. |
| 396982 | Google Cloud | Cloud VMs only. |
| 8075 | Microsoft (Azure) | Also Windows 365 / AVD desktops and corporate egress: a human tail we accept. |
| 24940 | Hetzner | |
| 14061 | DigitalOcean | |
| 16276 | OVH | |
| 63949 | Linode (Akamai cloud) | Not Akamai's CDN ASNs (see below). |
| 20473 | Vultr | |
| 31898 | Oracle Cloud | |
| 12876 | Scaleway | |
| 51167 | Contabo | |
| 8560 | IONOS | |
| 40509 | Fly.io | |
| 45102 | Alibaba Cloud | |
| 132203 | Tencent Cloud | |

Kept off on purpose: **15169 Google** (Googlebot, but also Chrome's IP
Protection proxy and Google Fi's VPN: real people), **13335 Cloudflare, 54113
Fastly, 20940 Akamai** (WARP, iCloud Private Relay and Edge Secure Network exit
there: real people), and every commercial VPN network. The list is "most of the
cloud", not all of it, and that is fine.

### Signal 3: automation flag (browser SDK)

In `@pug-sh/browser` (the `sdk-web` repo), behind the opt-in
`excludeAutomatedBrowsers` (default off): if `navigator.webdriver` is true, or
the user agent / `navigator.userAgentData.brands` contains `HeadlessChrome`,
don't send at all. It costs nothing, stops Playwright/Puppeteer/Selenium before
they use any ingest or metered quota, and a bot that hides it is caught by
signal 1, 2 or 4 if it can be caught at all. Not sending (rather than tagging) is
deliberate: a client-sent "I am a bot" flag can't be trusted anyway, and nobody
has asked to analyse their own automation traffic.

### Signal 4: headless screen (server)

Added 2026-10-29. A bot can drive a real Chrome, hide `navigator.webdriver`,
send a normal user agent and rotate through residential proxies. That passes
signals 1 to 3. One such bot faked a referrer on pug.sh for days, untagged. It
still reported headless Chrome's default screen, 800x600, on every event.

So `enrichBot` also tags a web event whose `$screenWidth` x `$screenHeight` is
exactly 800x600, with `bot_reason` = `screen:800x600`. It runs per event, since
the screen travels on each event, and only when signals 1 and 2 found nothing.

Checked on real traffic before shipping: most 800x600 sessions were
already tagged by signals 1 and 2, and none of the rest looked human (mostly one
page, en-US, often a Mac, an iPhone or a 2015 browser). Other headless defaults
stay off: Playwright's 1280x720 is also what a 1080p laptop at 150% scaling
reports.

### Amended: which traffic the signals apply to

The server signals run only on **public-key requests**, and within those tag
only events with **`$platform = web`**. The crawler list also names HTTP-client
libraries (`okhttp` and `Go-http-client` are exactly what the React Native
(Android) and Go SDKs send, neither setting a User-Agent of its own; the Node
SDK sends none at all), and datacenter networks are where every customer
backend lives. A private-key request is the customer's own server and a non-web
event is a native or server SDK; neither is a visitor, so neither is tagged. A
bot that runs the web SDK cannot avoid `$platform = web`: the SDK re-asserts it.

### What gets stored

Two promoted columns on `events` (migration 012), written by `enrichBot` right
after `enrichUserAgent` in the chain: `bot Bool DEFAULT false` and
`bot_reason LowCardinality(String) DEFAULT ''`, the crawler's name
(`HeadlessChrome`, `Googlebot`, ...), `asn:24940` or `screen:800x600`; when
several fire, the user agent wins, then the network. Both are server-only
auto-properties (`$bot`, `$bot_reason`): a client-sent value is stripped before
enrichment, like `$referrerDomain`. `$bot_reason` is a promoted string column,
so the filter picker lists it and a dashboard can already break down by it. The
counter `events.bot_tagged_total{project_id, signal}` counts tagged events by
signal (`user_agent` / `asn` / `screen`); an unparseable `X-Pug-ASN` counts on
`events.cdn_header_parse_failed_total`. Nothing is dropped.

### Query toggle

`include_bots` on `InsightQuerySpec` (field 14), default false = bots excluded.
It mirrors `include_cookieless` but is wider: it applies to every metric and
every insight, because a monitor's pageviews are wrong in a pageview count just
as much as in a visitor count. `internal/core/insights/bot.go` holds
`excludeBots(spec)` and `botExclusionCond` (row-level `bot = 0`, `e.bot`
under the identity join), which delegates to `chq.BotFilter` in
`internal/core/clickhouse/bot.go`, shared with the activity readers.
`chq.SessionsOf` beside it is session-level (below). The raw
path is `WHERE bot = 0`. The rollup fast path reads the `bot` key column
migration 012 added to `dashboard_event_rollup_daily`
exactly the way 011 added `cookieless` (new UInt8 in the ORDER BY, no DEFAULT,
MODIFY QUERY on the MV, computed as `toUInt8(bot)`): exclusion is `WHERE bot =
0`, inclusion is no predicate (states merge across both key values), so both
toggle states stay fast-path. Rows from before the migration read `bot = 0`, so
older history counts as human: the same kind of split as the channel history,
accepted the same way. A session's events can straddle `bot = 0/1`:
`$platform` is client-supplied, sessions are in flight at the deploy, the ASN is
per request. The session predicate is therefore session-level, `HAVING max(bot)
= 0` after grouping by `session_id`, on the raw session CTE and user flow alike:
a row-level `WHERE bot = 0` would return half a session, with a false bounce and
truncated entry/exit values. `HAVING` only sees what `WHERE` lets through, and
sessions go by [active](ingestion.md#passive-events) events, so
`chq.SessionsOf` reads a bot's passive ones too: one of them takes its session
out like any other. `SegmentUsers` carries no spec and excludes
unconditionally, like cookieless. Pinned per builder by `TestBotExclusion_EveryInsightType`
and `TestBotExclusion_EverySessionMetric` and end to end by
`TestIntegrationBotTagging` (counts, toggle, rollup-vs-raw parity, a straddling
session dropped whole).

`shared.activity.v1` carries the same toggle as a per-request field on five
reads: four event reads (`GetActivityFeed`, `GetEventExplorer`,
`GetActivityHeatmap`, `GetProfileStats`) sharing the row-level predicate via
`chq.BotFilter`, plus `GetProfileSessions` via the session-level
`chq.SessionsOf`.
Four consequences are deliberate. The four event reads are row-level (including
when the request scopes to one `session_id`), so an event list shows the human
half of a straddling session that session *metrics* drop whole: an event list is
not a session judgement, and those four agree with each other on the same profile
page. `GetProfileSessions` is judged the other way, and for the same reason: its
rows *are* sessions, so it drops a straddling session whole rather than returning
one with an understated duration and count. That leaves it shorter than the
profile's row-level session count when the toggle is off; the dashboard's profile
pages currently send `include_bots` true, where the two agree on the bot
judgement (the `uniq` approximation below is separate).
`GetFilterSchema` and `GetPropertyValues` carry no toggle at all: they
enumerate what exists in the project, not what a metric counts. And
`GetProfileStats` returns no stats for a profile whose every event is tagged:
close to indistinguishable from an id that does not exist, though profile
properties still come back for an identified one; the RPC comment says so, since
it ships to MCP clients.

`ProfilesService` carries it too (`Get`, `GetByExternalId` and `List`) because
012 keyed only the two dashboard rollups, so a crawler still materialized as a
derived anonymous person with unfiltered counts sitting above the bot-filtered
heatmap and event list on the same profile page. **Migration 013** adds the
`bot` key column and `MODIFY QUERY` to `distinct_id_activity_states`, the shape
012 used for the dashboard rollups. Here a row-level `bot = 0` is exact: the
table is keyed per `distinct_id`, not per session, so an id with both kinds of
traffic splits into two rows that merge back when bots are included. A bot-only
distinct_id therefore stops listing as a person by default, and an identified
profile's summary stops counting its tagged events. Erasure stays deliberately
bot-blind: `hasErasableActivity` and the `ALTER ... DELETE` name no `bot`, so a
tagged id is still discoverable and erasable. Pinned by
`TestProfilesBotExclusion` and `TestErasure_ByID_BotTaggedIsErasable`.

## What it misses, and what it gets wrong

**Misses:** automation using a normal Chrome user agent from a residential or
mobile IP; bot networks doing exactly this exist. Signal 4 catches it only
while it keeps the default 800x600 screen.

**False positives:** people on a VPN or Tailscale exit node hosted in
Hetzner/DigitalOcean/AWS, corporate proxies on Azure/AWS, Windows 365 or AWS
WorkSpaces desktops; and, tenant-wide rather than a tail, a customer that
proxies the collector through its own site or backend: Cloudflare sees the
proxy's network as `ip.src`, so every event it forwards is tagged, unless the
proxy says who the visitor is and the project has it in its list
([`own-domain.md`](own-domain.md)). This is why the tag is not a drop: a project
owner can flip `include_bots` and see the traffic. If it ever matters, the fix
is a per-project "never tag" list, not a smaller global one.

## Rollout order (the app is live)

Every step below is done.

1. Migration 012: `bot` and `bot_reason` on `events`, `bot` key column on
   both rollups. Lands via PreSync before anything writes them; bump the
   migrate image digest in the same gitops commit as the server and worker
   images, or the new INSERT fails `NO_SUCH_COLUMN` and every batch goes to
   the DLQ while SDKs still see 200 (see web-analytics.md's deploy runbook).
2. Server: the dependency, `datacenterASNs`, `enrichBot`, the two
   auto-properties, the counter. Tagging starts; queries unchanged until step 4.
3. Cloudflare: the Transform Rule. Signal 2 goes live by itself.
4. API: `include_bots` and its predicate on the raw and rollup paths, in
   insights and then on the four `shared.activity` event reads plus
   `shared.profiles` (migration 013). This is the one
   step where dashboards change (the default applies at this deploy with no
   FE change), worth a release note. `proto/shared` is private-key or JWT, so
   external API consumers and the MCP tools change with it.
5. FE: the toggle control, so a project owner can see the tagged traffic.
6. SDK: the webdriver check, on the SDK's own release cadence.
7. Server: signal 4, the headless screen (2026-10-29).

## Later, separately: hostname allowlist

Public keys are extractable, so anyone can paste a project's snippet onto
another site (or a staging domain) and pollute its data. The answer is a
per-project list of allowed hostnames: a project setting checked against
`$hostname` at ingest, dropping (there is nothing to analyse) and counting the
rejects. Its own change: Postgres column, RPC, cache invalidation.

## Open questions

- 8075 (Microsoft) and 16509 (Amazon) in or out? **In** (shipped): that is
  where the automation runs, accepting the desktop-in-the-cloud tail.
- Revive `verified_bot` via the free `cf.client.bot` field? Not for the browser
  SDK: verified bots mostly don't run JavaScript.
