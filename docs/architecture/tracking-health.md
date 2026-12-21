# Tracking health

Status: built. `dashboard.trackinghealth.v1.TrackingHealthService`, `internal/core/trackinghealth`.

A project's events can be wrong in ways no chart shows. An old browser SDK leaves its bots counted
as people, a device clock running ahead puts a day's events on a later day, and a site that sends
people's email addresses in its events keeps data it never meant to. Tracking health checks the
events a project already stored for these problems and says what it found, so the project's owner
can fix what sends them.

## The call

`GetTrackingHealth` takes the project from `x-project-id` and returns one check per kind, those
that found nothing included, in the order of `TrackingCheckKind`. Each check has a state:

- `OK`: nothing to report.
- `INFO`: worth knowing, with nothing to fix.
- `WARN`: something to fix.

and the events it found: how many, and when the earliest and the latest were dated. Its details
say more, for its kind. The server returns numbers only; the app words them, so the same answer
can read as a panel line or a longer explanation.

Every role reads it (`authz.ResourceTrackingHealth`, on the viewer floor), and there is nothing to
write. It needs a signed-in person: a private key can't call it, since only the app shows it.

## The checks

Each check counts the events dated in the 30 days before the call, the window the response states,
except where it says otherwise. None reads with `FINAL`, so a copy of an event that hasn't merged
away yet counts twice, as it does in every raw count.

**Old browser SDK.** Web events that carry no `$platform`: a URL starting with `http`, no
platform, and not a crawler request (a site's server reports those, and they carry none). pug-web
sends `$platform` from 0.0.4 on, and ingest tags bots only on events that say they are web
(`docs/architecture/bot-detection.md`), so a site on an older release counts every bot as a
person. The details list the releases found, by `$sdkVersion`, and the first release that fixes
it. `WARN` on any event.

**Email addresses.** Where events hold addresses:

- a custom property whose whole value is an address;
- a click's text that is an address, as pug-web sends the text of a `mailto:` link, on `click`
  and `dead_click`;
- a page's URL with an address anywhere in it, its `@` as it is or encoded as `%40`.

The check counts, for each place, the events and the distinct addresses, lowercased and with an
encoded `@` decoded, and never returns an address. `WARN` when one place holds two addresses or
more, which are people's; `INFO` when each place holds one, which is usually the site's own, as in
a contact link. The details list the 20 places with the most events, and the state judges every
place. Profile traits are left out: an address there was sent on purpose, as identify's email.
An image path such as `/logo@2x.png` in a page URL reads as an address; page URLs rarely hold one.

**Clocks ahead.** Events dated 5 minutes or more after they arrived (`occur_time` against
`insert_time`), as from a device whose clock runs ahead. It counts from the window's start with no
end, so an event dated after the call counts too: no chart shows it until its date comes. Days are
the project's reporting zone's. `WARN` when, on a day of the window with 100 events or more, 5% of
them or more were ahead; `INFO` when any event was. The details give the events checked, those
dated after the window, and the worst day with its share. A small day is never judged, since a few
events on a quiet day would make any share.

**Before the project.** Events dated before the project was created, as from an import or a
backfill. Unlike every other check it counts all of the project's events, not only the window's,
since an import is usually older than 30 days. `INFO` on any event, never `WARN`: an import is
deliberate, and the check only says why a chart starts before the project did.

Two more were considered and left out, because events rarely carry them: property names a filter
can't name (the filter's name pattern is stricter than what ingest stores), and a property that
holds numbers in some events and text in others.

## Cost

Four reads of the project's events, one after the other, each under `max_memory_usage` of 2 GiB:

- the old SDK read: the window's events, grouped by `$sdkVersion` where platform is empty;
- the email read: the window's events, reading each custom property's text values and the URL,
  and property names only of the events with an `@` in either (the costliest of the four on a
  project that sends many properties);
- the clocks read: the project's events from the window's start on, grouped by day;
- the before-project read: the project's events dated before its creation, which the monthly
  partitions keep short for a project that imported nothing.

Nothing stores the answer: each call runs the reads again. That suits a panel someone opens. A line
on the Overview, read on every page load, would need the answer kept first, as a dashboard tile's
is (`max_age`).

## Not yet

Events ingest refuses (a bad name, a property past a limit) are counted only in each batch's
response and in metrics, so a project's owner never sees them. A later check would count them at
ingest per project, day and reason, kept for 31 days, and show them here.
