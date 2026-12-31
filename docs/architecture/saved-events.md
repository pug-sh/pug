# Saved events

Status: built. `shared.savedevents.v1.SavedEventsService`, `internal/core/savedevents`, and
`EventQuery` in `shared.insights.v1`. The MCP server hides the service's tools until its guidance says
how a query names a saved event.

A saved event is one name for several events that mean the same. A shop's website shows `/welcome`
after a sign-up, and its app sends `account_created`: "Signed up" is either. Somebody on the team
says so once, and everybody can pick it like an event. It also helps with an event that was renamed
(`signin`, later `login`) and with a click that means something (a `click` on "Buy now").

## What a saved event is

It has a name and one to ten events, each a `common.v1.EventFilter`: an event's kind, and property
filters if it takes some. An event that comes in and fits any of them counts, and one that fits
several counts once.

- **None can filter by a profile property.** A saved event is something people did, not who did it,
  and a profile changes later.
- **None is a saved event itself.** Whoever changes one would change others that they can't see.
- **It's worked out when it's used,** so it holds for the past too, and a change reaches everything
  that uses it at once. Nothing about it is written to ClickHouse.

## Names

People pick a saved event from the list that has the project's events, so its name has to tell it
apart there. Two saved events can't have the same name, whatever their capitals, and none can have
the name of an event that has come in. An event that comes in later under a saved event's name
changes nothing: both stay, and the saved event can still change.

The rule about capitals is Postgres's own `lower()`, in the unique index and in the check before it,
so the two never disagree about a letter.

## In a chart

A chart has one as the kind of an event: `@` and the id, like `@d5l0a1b2c3d4e5f6g7h8`. No event can
come in under such a kind. A server from before saved events refuses it by its rule for kinds, so it
never answers with a 0 that looks like a number.

- **Trends, segmentations, funnels, and weekday and hour take one,** wherever they take an event. The
  chart can add filters: an event then has to fit one of the saved event's events and all of those
  filters.
- **Everything else that takes an event refuses it** by the rule `saved_event_only_in_charts`, or it
  would look for an event called `@d5l0…`, find none, and say 0. `TestSavedEventsOnlyInCharts` looks
  through every request for a field with an event, and fails on a new one until somebody decides.
- **"Why did this move?" and a note's before and after refuse one too.** Both count a single event
  by the rollups' dimensions. A note can still be written on such a chart.
- **It reads raw events.** The rollups know an event by its kind alone, and can't tell who did two of
  them.

### Who fills it in

`insights.Service.Query` reads the chart's saved events from Postgres, and writes their events into
`EventQuery.one_of` on a copy of the request. The builders read that field and nothing else, and
refuse a saved event without it. The request itself stays as it came, and three things rest on that:

- **What is saved follows a change.** Tiles, links and notes keep the `@` and the id, also when they
  are made from a chart that has just been counted.
- **What it stands for never leaves the server.** Its filters can hold what somebody typed. An answer,
  its `chart_url` and a shared page have the `@` and the id. No request may set `one_of`, and the
  tools of the MCP server don't show it.
- **A change asks every chart again.** The key of a stored answer (`tilecache.NewQuestion`) is made
  from the copy.

The answer says what each saved event is called in `event_names`. That is set once a stored answer
has been read, so a new name shows at once and asks nothing again. A shared page gets the names of
the lines it draws, and no others.

`pug cron tiles` fills in a tile's saved events before it looks for the tile among the slow ones, or
it would look for another question than the dashboard asks. A saved event that can't be read costs
only the tiles that have it, and they keep their places on its list.

### When it is gone

A chart of a deleted one is refused with `SAVED_EVENT_DELETED` and its name, and one of an id that
the project never had with `SAVED_EVENT_NOT_FOUND`. On a dashboard only that tile says so. A shared
page gets the reason with a general message. A dashboard with such a tile can still be saved, or
nobody could change its other tiles.

`List` counts the tiles and links that have each saved event, for whoever is about to delete one.

## The preview

`Preview` counts the last 30 days, bots left out, for the person who is making one:

- **How often each event came in, and all of them as one.** An event with no count may have a wrong
  name or filter. The numbers are a chart's: events of visitors without a cookie count, but not as
  users, and users are counted by the id that each event came with.
- **How many people did more than one,** by person rather than by id (`insights.md`, "Identity
  Resolution"). If the website sent `account_created` too, each sign-up there is a page view and an
  event, and a chart's total has two. If nearly everybody did both, one of them is enough.

The second number goes by the person because a chart's users don't: somebody who sees `/welcome`
before the site knows them, and whose account a server reports under their own id, is two of a
chart's unique users and one person here. For this number an event that fits several is the first of
them, or a view of `/welcome` from India would be two things that somebody did.

One query counts all of it. It reads each event once, under the limits of an insight query
(`Executor.EachRow`).

## Limits

- **50 for a project.** The app's list of events and an assistant's hold all of them.
- **10 events in one, and 8 KiB for them as JSON.** A chart takes up to 20 events, and ClickHouse
  refuses a query of over 256 KiB.
- **40 characters for a name,** on one line.

## Changing and deleting one

An etag is the number of writes. A change or a delete at an old one is refused, so of two people who
edit at once the second is told. A create sent twice says that the name is taken, also when the
project is full by then or an event of that name has come in, so that whoever sent it can tell that
the first one worked.

A deleted one keeps its row without its events, for `ListRequest.show_deleted`: a chart that still
uses it can be told which one is missing. The project's last 100 stay, and the older ones go with
each delete.

## Who can change them

Viewers read, and members, admins and private keys write (`authz.ResourceSavedEvent`), as with goals.

## Erasure, deletion, retention

A filter can name a person, and data-subject erasure doesn't look there (`erasure.md`). Somebody on
the team takes the name out or deletes the saved event, which drops its events. Deleting the project
takes the rows with it. Retention doesn't touch them.
