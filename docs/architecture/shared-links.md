# Shared links

Status: built. `public.dashboards.v1.SharedDashboardsService`, `internal/core/sharelinks`,
`internal/core/dashboards` (`shares.go`, `public.go`).

A dashboard can have a link that opens it for anyone, without signing in. The link can have a
password.

## The link

`DashboardsService.Update` makes it: `is_public` switches it on and off, and `share_password` sets
its password, where an empty one takes it away. What a call leaves out stays as it is, so a link can
be made with its password in one call and is never open in between. The row in `dashboard_shares`
keeps its address and its password while the link is off, and both come back with it.

The address holds 32 random bytes, and whoever has it has the link. So the server never logs it, and
its errors name the dashboard instead. A link that is off, and one that never was, get the same
`DASHBOARD_NOT_FOUND`.

## What it shows

`Query` returns the dashboard as `QueryDashboard` does, over the dates the visitor picks, with the
project's time zone and nothing else about the project. A visitor can read the whole answer, not
only what the page draws from it. `RenderedDashboardToRPC` therefore takes out what the page doesn't
draw, unless `DashboardQueryOverrides.SignedIn` is set. A handler that forgets to set it shows too
little, not too much.

- **A chart that lists people**, which is a ranking by `DIMENSION_USER`, isn't shown. Its tile keeps
  its name, description, position and header, and has an `error_message` that says so, with the
  reason `PERMISSION_DENIED`. Of its query it has only the insight type and the dimension, and the
  query doesn't run. `listsPeople` says which charts these are, and lint fails until a new insight
  type or dimension is added there.
- **What a filter looks for** is replaced by a number, wherever the query has a filter. Equal values
  get the same number, since the page asks whether two of its events are the same.
- **A hidden line that no formula reads** goes, with its event's name and filters. The event keeps
  its place, because formulas and the other lines go by it, and is called `(hidden)`. It keeps its
  own name where a line that is drawn has the same one, because the page numbers such lines.
- **The message of a query that was refused** can quote the query, so the page gets a general one
  instead. The messages about limits, such as a query that took too long, stay.

A chart split by a property still shows that property's values, as its lines do.

All of this happens on the way out. The query runs as it was saved, so a stored answer serves the
dashboard and its link alike.

`TestEveryTextOfAQueryIsDecided` lists every text that a saved query can hold, as drawn or as taken
out. A new one fails it until somebody decides.

## Passwords

The table holds a bcrypt hash. `Dashboard.has_share_password` says that there is a password, and no
call returns the hash.

Until a visitor is in, `Query` answers `SHARE_PASSWORD_REQUIRED` and nothing else, so nobody learns
the dashboard's name, or whose it is. The check comes before the dashboard is read. `Unlock` takes
the password and returns a `viewer_token`, which the visitor's browser sends with each `Query`. The
token is good for 7 days, for this link, and only until its password changes. That holds for a
password that is taken away and set again too.

The token is an end time and an HMAC over that time, the link's address and the password's hash, so
the server stores nothing for it. Its key comes from `PUG_JWT_SECRET_KEY` through HKDF: no other
token pug makes opens a link, and this one opens nothing else. After that secret is changed,
everybody enters the password again.

`SharedLink` and `GetSharedDashboard` are the only ways to a dashboard's link.
`GetSharedDashboard` takes a `sharelinks.Viewer`, and an empty one opens only links without a
password, so no caller can leave the check out.

## Tries

A link takes 5 wrong passwords from one address in 15 minutes, and 50 in a day from all of them
together, since an address is easily changed. Then `Unlock` answers `SHARE_UNLOCK_LIMIT`, for the
right password too. An IPv6 address counts by its first 64 bits, which is what one home or server
gets. Where no proxy says who asks, only the link's 50 count.

One Redis script takes a try from both counts, or from neither, before bcrypt runs, so tries made at
the same time can't slip past. The right password gives its try back. The keys hold a hash and never
the link or the address. They change with the password, so a new one starts at none.

Whoever has the link can use up its 50 tries and keep new visitors out for up to a day. Those who
are in stay in, and a new password opens it for the others at once. Without Redis nobody new gets
in.

## Going back to an older release

A server from before passwords knows none, so it opens a link that has one without asking.
Migrating down switches such links off and drops their passwords. To keep the passwords, leave the
column there and switch the links off by hand before the older server starts:

```sql
update dashboard_shares set enabled = false where password_hash is not null;
```
