# Events through the customer's own site

Status: the header, a project's list of proxies, the check, and the job with its emails are built.
`internal/visitor`, `internal/core/endpoints`, `dashboard.endpoints.v1.EndpointsService`,
`public.endpoint.v1.EndpointService`, `internal/app/server/sdkfiles`, `pug cron endpoints`, and
`ProxiedInterceptor` in `internal/app/server/rpc`. Not yet: the proxies themselves (`pug-sh/proxy`).

A shop at www.example.com can run a small proxy at `www.example.com/data` that passes the browser
SDK's calls on to pug. For a browser and an ad blocker, the site then only talks to itself.

To pug, every such call comes from the proxy. So everybody would be in the proxy's city, and visitors
without a cookie would be one if they use the same browser. A proxy at Amazon or Google would make
bots of them, since hardly anybody browses from there. All the site's recordings would share one
address's limit. That is why the proxy says who the visitor is.

## The header

```
X-Pug-Visitor: ip=203.0.113.7&country=DE&region=Berlin&city=Berlin&asn=3320&by=cloudflare/1&at=www.example.com/data
```

It is written like a URL's query, percent-encoded where that is needed, and holds at most 1 KiB.

| Name | What it says |
| --- | --- |
| `ip` | the visitor's address. Without one, pug ignores the header |
| `asn` | the number of the visitor's network |
| `continent`, `country`, `region`, `city`, `postalCode`, `metroCode`, `latitude`, `longitude`, `timezone` | where the visitor is, as in the event properties of these names |
| `by` | the kind of proxy and its version |
| `at` | where the proxy runs, as host and path |

`ip` is all that a proxy has to send, so a customer's own nginx needs one line:
`proxy_set_header X-Pug-Visitor "ip=$remote_addr";`. Pug skips a name that it doesn't know, so
a newer proxy can say more to an older pug.

- **What the proxy leaves out is never filled with the proxy's own place or network.** It stays as the
  event brought it, or empty.
- **A server with `PUG_GEOIP_FILE` takes no place from the header.** It looks up the visitor's address
  in that file, as it does without a proxy.
- **It isn't `X-Forwarded-For`.** Cloudflare adds to that one, and a load balancer may rewrite it, so
  nobody can tell what the proxy wrote. A name of our own arrives as it was sent.
- **The address goes nowhere,** as with any visitor's: it isn't stored, logged, or part of an answer.
  An error about the header doesn't quote it.

## Whom pug believes

Anybody can send the header. It counts only with a project's public key, and only while the project
has a proxy in its list. For all others pug deletes it and goes by the connection.

The public key is in the source of every page, so anybody can already send made-up events to any
project. In a project with a proxy they can also choose the place and the network of a made-up
visit, get past the limit on recordings from one address (the project's own limits hold), and add to
the visit of somebody without a cookie, if they know that person's address and browser. They can read
nothing with it. If that ever matters, the header has room for a key.

`ProxiedInterceptor` writes what the header says over the request's own headers, before a handler
reads them. The place, the identity without a cookie, the bot marks and the brake on recordings
therefore need to know nothing about proxies. It is on the three SDK services alone. An attempt at
a shared link's password counts for the address that it really comes from, whatever it says.

`sdk.proxied_requests_total` counts the calls with the header by what became of them.

## The list

A row in `endpoints` is a proxy's host and path. It needs a path, since a proxy at `/` would answer in
place of the whole site. Every role reads the list. Admins alone write it, because it decides whom pug
believes. A project can have 20.

`projects.proxies` holds the same addresses, written in the same transaction. An SDK's call has its
project's row at hand from the cache, so it costs no lookup to know whether to believe the header, or
which row an event came through. Everything that changes the list also drops the cached row.

`at` finds the row. With and without `www.` is the same place, unless both are in the list. A proxy
that doesn't say where it runs is the project's only one, or no row gets the event. An `at` that isn't
in the list changes nothing about whether pug believes the header: a site may answer under names that
nobody thought of.

If a project without a proxy gets events with the header, `ListResponse.unlisted_proxy` is true for a
day. It doesn't say which address the proxy gave, because anybody can make one up, and an owner might
paste it into their site.

## The check

`EndpointsService.Check` has pug call `/public.endpoint.v1.EndpointService/Check` below the proxy's
address, with random bytes. Whichever pug is at the other end signs them with a key that only its own
servers have, and says whether the visitor's address came along. So pug knows whether it reached
itself, and nobody has to keep a secret.

| What comes back | Problem |
| --- | --- |
| the right signature, with a visitor | none |
| the right signature, without one | `NO_VISITOR` |
| another signature | `OTHER_PUG` |
| a refusal: 401, 403, 429, or Cloudflare's bot protection | `REFUSED` |
| no answer within 10 seconds, or an error of the site: 500 and above | `UNREACHABLE` |
| anything else, a redirect too | `OTHER_ANSWER` |

A visitor's address must be a public one, because a proxy behind a load balancer often sees only that
one's private address. `PUG_PROXY_ALLOW_PRIVATE` allows private ones, for a pug on an internal
network. And `X-Forwarded-For` must not list another visitor's address before it. If it does, the
address is that of a machine on the way: the proxy's own, or a CDN's in front of the site.

Nothing else proves that a proxy names itself, so pug then takes its word: a proxy that works must
never count as broken. `CF-Connecting-IP` may be what the site's own Cloudflare said and the proxy
passed on. Where the proxy and pug run on one machine, pug's own call comes from the address that the
connection has too.

The address is whatever an admin typed. So pug's call follows no redirect, never reaches a private
address unless that setting allows it, and is made at most once in 5 seconds. If a slow call ends after
a later one has begun, only the later one's result counts. What the site said goes into no answer and
no log, only which problem it was.

Anybody can make the call, a person in a browser too:
`https://www.example.com/data/public.endpoint.v1.EndpointService/Check?encoding=json&message=%7B%7D`.
It says only what came with that same call.

## The SDK's files

With `PUG_SDK_CDN_URL` set, the API's address also has the browser SDK's files, so a proxy has one place
to go to. `/v0.1.16/main.js` is `pug.min.js` under a name that says nothing. A file is fetched from the
CDN when it is first asked for and stays in memory, 32 of them at most. It has to come over https,
redirects included, since customers' sites run it. Anybody can ask for versions that don't exist, so at
most 4 are fetched at once, and nothing remembers that a file is missing.

## What a proxy can reach

A customer's nginx or load balancer may pass every path on, not only the SDK's. To a browser, pug's
sign-in and its own pages would then be a part of the customer's site. So a request with the header
gets an answer only for the SDKs' calls, `CheckCompatibility`, the check and the SDK's files, and a 404
for anything else.

`/d/` and all below it gets through too, though nothing is there. If a block list ever names the SDK's
calls, a release can give them other names there, and no customer has to change their proxy.

## How a proxy is doing

An event says more than a call of pug's, since a site's bot protection can refuse the call and still
let every visitor through. So `Endpoint.State` goes by events first:

| State | When |
| --- | --- |
| `WAITING` | neither an event nor a call of pug's has come through |
| `READY` | a call came through, and no event has |
| `WORKING` | an event came through in the last 24 hours |
| `QUIET` | events came through, but none in the last 24 hours |
| `BROKEN` | it worked once. Now at least three calls in a row failed, over 8 minutes or more, and no event came since the first of them, or pug itself answered that the proxy leads to another pug or doesn't say who the visitor is |

When a site moves, some visitors still find it at the old place for a while. So events in the first day
after the calls began to fail only put `BROKEN` off until none has come for a day. Events after that
show that only the calls don't get through, and a quiet weekend stays `QUIET`.

The time of the last event is written once a minute for each proxy. Each server remembers when it last
did, and for which `update_time` of the project: a proxy that is deleted and entered again is a new
row, whose first event has to be written at once.

## The job and its emails

`pug cron endpoints` calls every proxy, as Settings' button does, and then has people emailed. A k8s
CronJob runs it every five minutes (image `cron-endpoints`, `cmd/cron/endpoints`), under its own
advisory lock (`cron.JobEndpoints`) and a 4-minute timeout, and `pug scheduler` runs it by itself. A
proxy that has failed for a day is called every hour, and after 30 days once a day. While none is due,
the job needs only Postgres. For a call it needs the server's `PUG_JWT_SECRET_KEY`, or every proxy would
seem to lead to another pug.

| Email | To whom | When |
| --- | --- | --- |
| ready | whoever entered the proxy | the first right answer, or the first event. Not when they saw it in Settings first |
| stopped | the org's admins | it is `BROKEN`, worked before, and was in use: its last event came less than a week before the calls began to fail or, if events went on after that, less than a week ago. At most once a day for each proxy |
| works again | the org's admins | after "stopped", once the calls get the right answer again, or events come a day or more after they began to fail |

`endpoints.told` holds what people last heard, so an email that couldn't be queued goes out with the next
pass, and what was over before anybody heard of it never does. It is written before the first email is
queued, and `telling` is true from then until the last one is. A pass that is cut short in between leaves
people who heard of it and people who didn't. The next pass then queues it for all of them again, with
the same keys, so that nobody gets it twice. Or it tells all of them what has become of the proxy since:
whoever heard "stopped" also hears "works again".

A site that refuses pug's calls may well let its visitors through, so "stopped" then waits until no event
has come for a day. Someone who hasn't confirmed their address gets none, and neither do the demo's
accounts.

**When the fault may be pug's own, nobody hears of it.** A proxy passes on whatever pug answers, so a
broken pug looks like many broken proxies. The pass therefore notes no failure when proxies of three or
more orgs fail at once and those are at least half of the orgs where one worked. It counts orgs, since
one customer's site can take the proxies of several projects down with it. It also notes none when pug
doesn't give the right answer at its own address (`PUG_API_BASE_URL`). In both cases even good news waits
for the next pass that is sure, and a pass in which a working proxy fails ends with an error, for the
CronJob's alert.

`misc.email.jobs` takes the emails to `pug worker email`, whose texts are in
`internal/core/email/endpoint_news.go`. A server without that worker, or without an email provider,
sends none.

`ListResponse.regular_checks` says whether the job has run in the last hour. Settings promises an email
only then.

## When an address fails

With `fallbackEndpoint`, browser SDK v0.1.17 and later send to a second address, mostly pug's own, when the
first doesn't answer as pug. The events keep arriving, so nobody would notice that the customer's address is
blocked or down. The SDK marks these calls with `fallback=1` in the query, and
`sdk.fallback_requests_total` counts them by project. A few are normal: a page whose script came from
cdn.pugs.dev, and that is left before its first answer, sends there at once.

## Older servers

A server without `ProxiedInterceptor` ignores the header, so while a release rolls out, enter a proxy
only once every server has it. Otherwise some of a visitor's events belong to somebody at the proxy.
