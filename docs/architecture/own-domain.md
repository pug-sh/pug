# Events through the customer's own site

Status: the header and a project's list of proxies are built. `internal/visitor`,
`internal/core/endpoints`, `dashboard.endpoints.v1.EndpointsService`, and `ProxiedInterceptor` in
`internal/app/server/rpc`. Not yet: pug's own calls to a proxy, so none is `READY` or `BROKEN`, and
the proxies themselves (`pug-sh/proxy`).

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

## How a proxy is doing

An event says more than a call of pug's, since a site's bot protection can refuse the call and still
let every visitor through. So `Endpoint.State` goes by events first:

| State | When |
| --- | --- |
| `WAITING` | neither an event nor a call of pug's has come through |
| `READY` | a call came through, and no event has |
| `WORKING` | an event came through in the last 24 hours |
| `QUIET` | events came through, but none in the last 24 hours |
| `BROKEN` | it worked once. Now three calls in a row failed and no event came since the first of them, or pug itself answered that the proxy leads to another pug or doesn't say who the visitor is |

The time of the last event is written once a minute for each proxy. Each server remembers when it last
did, and for which `update_time` of the project: a proxy that is deleted and entered again is a new
row, whose first event has to be written at once.

## Older servers

A server without `ProxiedInterceptor` ignores the header, so while a release rolls out, enter a proxy
only once every server has it. Otherwise some of a visitor's events belong to somebody at the proxy.
