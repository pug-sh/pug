# Shared links

Status: built. `public.dashboards.v1.SharedDashboardsService`, `internal/core/sharelinks`,
`internal/core/dashboards` (`shares.go`, `public.go`), `internal/core/insightshares`,
`internal/core/rollingrange`.

A dashboard can have a link that opens it for anyone, without signing in, and so can a single chart
from Insights. A link can have a password.

## A dashboard's link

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
  query doesn't run. `ListsPeople` says which charts these are, and lint fails until a new insight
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

## Links to one chart

`dashboard.insightshares.v1.InsightSharesService` keeps a project's links to single charts, in
`insight_shares`. Members make, change and delete them, and viewers read the list. The links belong
to the project: they stay when whoever made them leaves, and end with it. A link holds the chart as
a dashboard's tile does: its query, its view and its options. What somebody changes on Insights
later doesn't reach it, and another chart needs another link.

The page asks the same `Query` and `Unlock`, which look for a chart when no dashboard has the
address. The answer is a dashboard with one tile, so all of the above holds for it too, and its
`single_chart` says which dates it has. A deleted link gets the same `DASHBOARD_NOT_FOUND` as one
that never was.

`Create` refuses what the page couldn't show: a chart that lists people, and one that can't be drawn
over its dates. It also refuses a formula that reads a hidden event, because the page works formulas
out by itself and would need the numbers that somebody has hidden. A project has at most 100 links
to charts, counted under a lock on its row, so two calls at the same time can't both take the last
place.

### Its dates

A link has dates that stay, or a range that moves along, such as the last 30 days, which is stored
by its name (`common.v1.RollingRange`). `internal/core/rollingrange` turns a name into dates in the
project's time zone, and picks the bars, as the app does for Insights. If they differed, so would
the numbers of a chart and its link. `testdata/cases.json` there holds what the app's code answers
in several time zones, at moments such as a month's end and a change of the clocks.

- The first bar is a whole one: by the week, a range that starts on a Thursday is counted from the
  Monday before.
- A range that outgrows its granularity gets the finest one that still fits, as this month by the
  hour does after two weeks.
- New and lost needs whole days, so by the hour it gets days, as it does on a dashboard.
- Weekday and hour, and a retention by 24-hour days, can have at most 365 days. A range that moves
  along and grows longer, as a year with a 29 February in it does, then starts at the first day that
  fits.
- A range that ends now ends at the start of the minute. Everybody who opens the link within that
  minute asks the same question, and the rollups can answer it.

### When others may change them

`allow_date_changes` is off unless whoever shares the chart turns it on. While it is off, `Query`
answers any `time_range` or `granularity` with `SHARE_DATES_FIXED`, even the link's own. While it is
on, whoever has the link can see the chart over the project's whole history. Links are read from the
primary database, so a switch turned off, a new password and a deleted link count from the next
question on.

## Passwords

The tables hold a bcrypt hash. `Dashboard.has_share_password` and `InsightShare.has_password` say
that there is a password, and no call returns the hash.

Until a visitor is in, `Query` answers `SHARE_PASSWORD_REQUIRED` and nothing else, so nobody learns
the name of what is shared, or whose it is. `Unlock` takes the password and returns a
`viewer_token`, which the visitor's browser sends with each `Query`. The token is good for 7 days,
for this link, and only until its password changes. That holds for a password that is taken away and
set again too.

The token is an end time and an HMAC over that time, the link's address and the password's hash, so
the server stores nothing for it. Its key comes from `PUG_JWT_SECRET_KEY` through HKDF: no other
token pug makes opens a link, and this one opens nothing else. After that secret is changed,
everybody enters the password again.

`SharedLink` and `GetSharedDashboard` are the only ways to a dashboard's link, and `SharedLink` and
`Open` to a chart's. `GetSharedDashboard` and `Open` take a `sharelinks.Viewer`, and an empty one
opens only links without a password, so no caller can leave the check out.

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

A server from before links to charts knows none of those either, so they answer
`DASHBOARD_NOT_FOUND` until the newer release is back. Migrating down drops `insight_shares`, and
the links with it, for good.
