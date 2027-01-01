# Events through the customer's own site or domain

Status: built, apart from the proxies themselves (`pug-sh/proxy`). It is in `internal/visitor`,
`internal/core/endpoints`, `dashboard.endpoints.v1.EndpointsService`,
`public.endpoint.v1.EndpointService`, `internal/app/server/sdkfiles`, `pug cron endpoints`, and
`ProxiedInterceptor` in `internal/app/server/rpc`.

A shop at www.example.com can run a small proxy at `www.example.com/data` that passes the browser
SDK's calls on to pug. Or it can have pug answer at a name such as `data.example.com`, which takes a
DNS record and no server ([below](#names-on-the-customers-domain)). For a browser and an ad blocker,
the site then only talks to itself. Everything up to that part is about proxies.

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

## Names on the customer's domain

`data.example.com` is a name below the customer's domain, whose `CNAME` record leads to pug. Cloudflare
takes the calls and gets the certificate (Cloudflare for SaaS), and passes them on to pug. To pug, such a
call looks like one at its own address, apart from the host. Cloudflare says who the visitor is, so there
is no header to believe. Whatever is in front of pug has to let all hosts through on the SDKs' paths, and
should let them through on no other.

A browser may send a name the cookies that the site has set for its whole domain, its sign-in among them.
Pug reads none of them. Whoever runs it for other people's sites should have Cloudflare remove the `Cookie`
header from every request, with a transform rule in the zone, so that they never get to the server.

It takes three settings: `PUG_NAMES_DOMAIN`, a domain at Cloudflare that is there for nothing else,
`PUG_NAMES_CLOUDFLARE_ZONE_ID`, and `PUG_NAMES_CLOUDFLARE_API_TOKEN` with the right to edit that zone's
certificates. A server with none of them has no names: `ListResponse.names_enabled` is false, and
`Create` refuses one. A server with only some of them doesn't start, and neither does one without
`PUG_SDK_CDN_URL`: a site loads the SDK by its name too, and no check would notice that it isn't there.

**The record says whose a name is.** For each org, the same name has another target: ten characters made
from the org's ID and the name, below `PUG_NAMES_DOMAIN`. Two orgs can enter one name, and it is theirs
to whom the record leads, so nobody can take a name by being first. A target never changes, since it is in
the customers' DNS. For the same reason, whoever runs pug must never give the domain up.

A name is a row in `endpoints` with that `target`, and is in `projects.names`, as a proxy is in
`projects.proxies`. An org can have 10, and one that several of its projects have counts once. The domain
itself can't be one, since no such record can stand there, and neither can a name that starts with `www.`,
where the site is.

**With billing on, adding a name takes a live subscription**, or an operator's yes to an org without one
(`pug billing set --domain-names`). With billing off it takes nothing, and a proxy never does.
`ListResponse.names_need_plan` says that the org has neither, and `Create` then refuses with
`ENDPOINT_NAME_NEEDS_PLAN`, whatever the name. It is the dashboard's handler that asks for the plan.
`internal/core/endpoints` can't, since the SDKs' calls import it, and nothing that takes events may ask
billing ([`billing.md`](billing.md) section 2).

**The names that are there stay, also after the subscription ends.** The customer's site may load pug by one,
so each works, is checked and can be removed as before. The dashboard tells the org's people about them, for
which `GetBillingStatusResponse.names_without_plan` says that the org has names and couldn't add one now. It
may never have paid, since a name can be older than this rule.

### What the check does

`Check` first looks where the record leads. It asks the domain's own name servers, since others remember
for a while that there was no record, and then others if those don't answer. Once the record is right, pug
calls itself by the name, as it does through a proxy. If nobody answers there, it has Cloudflare set the
name up.

| What it finds | Problem |
| --- | --- |
| no record | `NO_RECORD` |
| a record that leads somewhere else, which is in `found_target` | `OTHER_TARGET` |
| an address of Cloudflare's. The record is there with the proxy on, so nobody can see where it leads | `PROXIED` |
| the right record, and Cloudflare has no certificate yet | `CERTIFICATE` |
| the same, and a `CAA` record of the domain forbids one | `CAA` |
| the right record, and Cloudflare doesn't take the name | `NAME_REFUSED` |
| the right record and a certificate, and a wrong answer or none | `INTERNAL`, since that is pug's own fault |
| the same, where the customer's own Cloudflare proxy hides the record | as for a proxy, since it may be that one's fault |

With the right record and no right answer yet, the state is `SECURING`. That takes a few minutes, in which
`INTERNAL` can come up for a moment. Once pug has seen the right record, Cloudflare's proxy may be on.

Pug asks Cloudflare about a name at most once in 30 seconds. A check in between still looks at the record and
calls pug by the name, so it sees at once when the name works. If it doesn't, the problem is what Cloudflare
last said was missing, or what the check itself finds if nothing was. A check while Cloudflare fails says the
same, and only pug's log has the failure.

A name that worked becomes `BROKEN` after as many failed checks as a proxy. When its record is gone or
changed, events don't put that off: they come from visitors who still remember the old one, and soon
nobody does. If they still come a day later, only the check is wrong. That day, and the number of checks,
count from the first one that found the record wrong, even if pug's calls had failed before and events
came all the same.

If no check ever got the right answer, pug can't know that the old record was right. Events may then come by
another org's record for the same name, and put `BROKEN` off as they do for a proxy.

### What Cloudflare has

`edge_names` has each name that Cloudflare may have, with the target that pug last saw at it. A row goes in
before Cloudflare hears of the name, and out once Cloudflare has deleted it. So Cloudflare never has a name
that pug has forgotten.

Whoever asks Cloudflare anything about a name first sets its `next_ask_time` to 30 seconds from now, and until
then nobody else does. That covers two calls of at most 10 seconds each, which is all that one of them needs.
So nobody has a name deleted while Cloudflare sets it up, or takes it again while Cloudflare deletes it. A
lock would do that too, but it would hold a connection to the database while Cloudflare takes its time, and a
server has only a few. It also goes easy on Cloudflare's limit, which is for all names together: after 1,200
calls in five minutes, it takes none for five minutes.

Cloudflare deletes a name only if somebody deleted it here, which `drop_time` says, and if no other project
of the org has it. That `endpoints` has no row for a name is no reason. Otherwise one mistake in that table
would take down every customer's name at once.

A delete in Settings has Cloudflare do so right away. If that fails, takes more than 10 seconds or comes too
soon after the last question, the endpoint is gone all the same, and the row stays with its `drop_time`.
Deleting a project only sets `drop_time` for its names, in the transaction that hides it. The job does the
rest: each pass begins with the rows that have a `drop_time`, and takes 30 seconds at most for them, so that
proxies don't wait while Cloudflare hangs. Names that the last pass tried come last, so that a few that take
all that time don't keep the others waiting.

So the name of an erased project, or of an erased org, stays in `edge_names` until Cloudflare has confirmed
that it deleted it. That takes until the next pass, and longer only while Cloudflare fails. Nothing else of
the customer is in that table.

**Pug gives a name up** once it has failed for 30 days, for whatever reason, its record is wrong, and no event
has come by it in that time. Somebody whose domain is at Cloudflare too may have moved the record and still
have the name lead to pug. The job sets `drop_time`, and the next pass has Cloudflare delete the name. It
stays in Settings, and once its record is right again, the next check sets it up again. Events count, because
a domain can answer pug otherwise than it answers the site's visitors.

### What the job does for names

With the three settings, `pug cron endpoints` checks names as well, as Settings' button does, and emails the
same people about them at the same times. It differs from proxies in this:

- **Nobody is emailed about `CERTIFICATE` and `INTERNAL`.** Only pug can do anything about them, or Cloudflare
  for it. Such a name is checked in every pass, however long it takes, and each time the job logs a warning
  with the endpoint's ID: "a name's record is right, and the name doesn't lead to pug yet". It does so even
  when so many names fail at once that it notes nothing. A few in a row are a name that is being set up. An
  hour of them for one endpoint is worth an alert.
- **Names and proxies count apart** when the job asks whether the fault is pug's own, since they come to pug by
  different ways.
- **When DNS doesn't answer,** a name has no record as far as pug can tell. Three such checks in a row are
  needed before anybody hears of it, as for a proxy that doesn't answer.
- **When Cloudflare's API fails,** nothing is noted about the name, and the run ends with an error. If nothing
  else failed, the run still counts for `ListResponse.regular_checks`, since proxies were checked as promised.
- **No answer by a name may set a cookie,** because the customer's site would then have one of pug's. If one
  does, even the answer to a call that fails, the check logs an error. It doesn't while the customer's own
  proxy is on, which may set its own, or until Cloudflare has the name, since a page of Cloudflare's answers
  until then.

## When an address fails

With `fallbackEndpoint`, browser SDK v0.1.17 and later send to a second address, mostly pug's own, when the
first doesn't answer as pug. The events keep arriving, so nobody would notice that the customer's address is
blocked or down. The SDK marks these calls with `fallback=1` in the query, and
`sdk.fallback_requests_total` counts them by project. A few are normal: a page whose script came from
cdn.pugs.dev, and that is left before its first answer, sends there at once.

## Older servers

A server without `ProxiedInterceptor` ignores the header, so while a release rolls out, enter a proxy
only once every server has it. Otherwise some of a visitor's events belong to somebody at the proxy.
