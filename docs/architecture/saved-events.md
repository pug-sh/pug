# Saved events

Status: the table and its service are built. `shared.savedevents.v1.SavedEventsService`,
`internal/core/savedevents`. No insight takes one yet, so the MCP server hides their tools.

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
