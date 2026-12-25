# Tracking health

Status: built. `internal/core/trackinghealth`, served to the app by
`dashboard.trackinghealth.v1.TrackingHealthService` and to connected assistants and private keys by
`shared.trackinghealth.v1.TrackingHealthService`.

A project's events can be wrong in ways no chart shows. An old browser SDK leaves its bots counted
as people, a device clock running ahead puts a day's events on a later day, a site that sends
people's email addresses in its events keeps data it never meant to, and a release can break the
tracking of one event while all the others keep coming. Tracking health checks the events a project
already stored for these problems and says what it found, so the project's owner can fix what sends
them.

## The call

`GetTrackingHealth` takes the project from `x-project-id` and returns one check per kind, those
that found nothing included, in the order of `TrackingCheckKind`. Each check has a state:

- `OK`: nothing to report.
- `INFO`: worth knowing. It needs no fix, or only the project's owner can tell whether it does.
- `WARN`: something to fix.
- `UNKNOWN`: the check could not run, because a read failed or it took longer than 11 seconds. The
  others still answer, and the call fails only when none could run.

A check that ran gives the events it found: how many, and when the earliest and the latest were
dated. The one about events that stopped has none to give. A check's details say more, for its kind.
The server returns numbers only; the app words them, so the same answer can read as a panel line or
a longer explanation.

Every role reads it (`authz.ResourceTrackingHealth`, on the viewer floor), and there is nothing to
write.

The app's call needs a signed-in person. The same call in `shared.trackinghealth.v1` also takes a
private key, and `/mcp` exposes it as `check_tracking_health`. Its messages are copies of the app's,
since `shared/` can never lose a field, and a test (`TestEveryFieldReachesAssistants`) fails once the
app's answer holds something they don't. An assistant sees the fields' names but none of their
comments, so the RPC's own comment, which becomes the tool's description, says what each check means
and what to do about it.

## The checks

Each check counts the events dated in the 30 days before the call, the window the response states,
except where it says otherwise. None reads with `FINAL`, so a copy of an event that hasn't merged
away yet counts twice, as it does in every raw count.

**Old browser SDK.** Web events, with a URL starting with `http`, from the pug-web releases that
send no `$platform`: 0.0.1 to 0.0.3, by `$sdkVersion`. Ingest tags bots only on events that say
they are web (`docs/architecture/bot-detection.md`), so a site on one of these counts every bot as
a person. Nothing else that reports a page without `$platform` is flagged: an API caller has no SDK
to update, and a server's SDK, which can be at the same version, names itself in `$lib`. The
details list the releases found and the first one that fixes it. `WARN` on any event.

**Email addresses.** Where events hold addresses:

- a custom property whose whole value is an address;
- a click's text that is an address, as pug-web sends the text of a `mailto:` link on `click`. A
  `dead_click` repeats that text cut at 20 characters, which would turn one address into two, so
  its text is left out;
- a page's URL, with every address anywhere in it, encoded or not.

For each place the check counts the events and the distinct addresses, lowercased, and never
returns an address. It also counts how many of the addresses are external: on an event whose page is
at another domain, or that has no page. The rest are taken for the site's own, as in a contact link:
`hello@shop.example.com` on `www.shop.example.com`. Profile traits are left out: an address there was
sent on purpose, as identify's email. A property's name can hold an address itself, which reads
`[email]` in the answer.

Each place also gives the time of its latest event with an external address. A `WARN` stays for up to
30 days after a site stops sending people's addresses, and a contact link that is still clicked keeps
the check's newest event recent, so that time is what shows that a fix worked.

`WARN` when one place holds two external addresses or more, which are usually people's. `INFO` for
any others: one external address alone is often a contact link's at a mail provider. The site's own
are only `INFO` however many they are, so a company's tool on its own domain gets no warning for the
staff addresses it sends. The details list 20 places at most, those with two external addresses or
more first.

`OK` is no promise that events hold no address. The check doesn't look for one inside a longer
text, nor in a property's name, a page's title or `$referrer`. An image path such as `/logo@2x.png`
in a page URL reads as an address; page URLs rarely hold one.

**Clocks ahead.** Events dated 5 minutes or more after they arrived (`occur_time` against
`insert_time`), as when a clock runs ahead or a server sends its local time as UTC. It counts from
the window's start with no end, so an event dated after the call counts too. It judges a day of the
project's reporting zone when:

- it starts at or after the window's start, since the window holds only the end of a day that starts
  before it;
- it has 100 events or more, since a few events on a quiet day would make any share;
- 3 visitors or more sent an event ahead, since fewer are their own devices' clocks, which a site
  can't fix.

`WARN` when 5% or more of such a day's events were ahead; `INFO` when any event was. The details
give the events checked, those dated after the window, and the judged day with the largest share.
The share of the window's events ahead is
`(event_count - future_event_count) / checked_event_count`.

**Before the project.** Events dated before the project was created, as from an import, a backfill
or a device whose clock is far behind. Unlike every other check it counts all of the project's
events, not only the window's, since an import is usually older than 30 days. `INFO` on any event,
never `WARN`: an import is deliberate, and the check only says why a chart starts before the
project did.

**Events that stopped.** Events that visitors sent regularly, and that stopped while people kept
visiting. The check judges an event by the four weeks up to the day it was last seen, by the days of
the project's reporting zone, when:

- it was last seen within 90 days;
- it was first seen on the first of those days, or before;
- 15 different visitors or more sent it on them. Counting visitors rather than events keeps one
  person's habit from making an event look common;
- it isn't `rage_click` or `dead_click`, since fewer of those is no problem.

An event has stopped once it has been silent for 2 days, for twice its longest silence in the four
weeks, and for as long as 15 visitors usually take to send it: 2 days when 8 visitors a day send it,
5 days at 3 a day, 15 days at 1 a day. What is usual is the lower of the last week's daily average
and all four weeks'. In both a day counts for at most twice the median of the days that had any, so
neither a launch nor busier weeks before make an event look overdue. The project must also have had
half its usual visitors a day since then, or the event stopped because the people did. Bots count
neither as senders nor as visitors.

`INFO` on any, never `WARN`: only the project's owner can tell a break from a removal. The details
list 20 events at most, those that the most visitors sent first, with how many stopped in all. An
event leaves as soon as it comes back, or 90 days after it was last seen, so one removed on purpose
needs no dismissing. They also give how many events the check could judge. With none, `OK` says
nothing about the project, and a client should say so instead of calling it fine.

Each also names the new version of the project's websites and apps that went out last before the event
would usually have come again (`last_release`, [releases.md](releases.md#the-version-before-a-fall)),
since a version that removed or broke the event is the likeliest cause. That moment is one visitor's
usual wait after the event was last seen: 3 hours when 8 visitors a day send it, 30 minutes at least and
a day at most. The version must have been first seen at most a day before the event was last seen. A
server with `PUG_RELEASE_NOTES_ENABLED` off names none, and the weekly email's pass never does.

It can't see everything. An event that breaks on one page or in one app version goes on elsewhere.
And a cookieless visitor has a new id each day, so where people decline cookies one person can count
as several.

`StoppedIn` answers the same for a past week, or any span of the project's days: the events that
counted as stopped when the span ended and not yet when it began, 20 at most, those that the most
visitors sent first. An event that had stopped before the span, came back in it and stopped again is
among them: that stop is the span's. One that people sent again within 2 days after the span isn't,
since it only took a break. That goes by the events pug has when it looks. The weekly email is worked
out on the Monday morning, so an event that comes back on the Tuesday is still in it.

Two more were considered and left out, because events rarely carry them: property names a filter
can't name (the filter's name pattern is stricter than what ingest stores), and a property that
holds numbers in some events and text in others.

## Cost

The checks read the project's events one after the other, each check for at most 11 seconds and each
read under `max_memory_usage` of 2 GiB:

- the old SDK read: the window's events without a platform, and the `$sdkVersion` and `$lib` of
  those;
- the email read: the URL and the custom properties' text values of the window's events, the
  costliest of all on a project that sends many properties;
- the clocks read: the project's events from the window's start on, grouped by day;
- the before-project read: the project's events dated before its creation. The table is sorted by
  project and time, so it reads almost nothing for a project that imported nothing;
- the stopped events read: the name, visitor and time of the last 118 days' events, the 90 days a
  stop is reported for and the four weeks before. Whether an event sent only now and then was seen
  earlier comes from the 30-minute rollup's totals, back to the project's creation: an older date is
  an import's or a wrong clock's. Only when an event is overdue does a second read count the
  project's visitors on each of those days, and only when one stopped does a third, of Postgres, list
  the versions near the events shown. When that one fails the check answers `UNKNOWN` too, since an
  answer without a version would say that there was none.

Distinct addresses and visitors are counted with `uniq`, whose memory has a limit where
`uniqExact`'s grows with every address: a project can send one in every event. It is exact for the
few the thresholds ask about, and past some 50,000 it is an estimate, within about 1%.

On each server, a project's checks run once at a time, however many ask for them: whoever asks while
they run gets the same answer. A run ends with the request that started it, and a request that was
waiting for its answer then starts another. So does one whose project has changed its time zone since
that run began, because the checks count days in it.

Nothing stores the answer: each call runs the reads again. That suits a panel someone opens. A line
on the Overview, read on every page load, would need the answer kept first, as a dashboard tile's
is (`max_age`).

## Not yet

Events ingest refuses (a bad name, a property past a limit) are counted only in each batch's
response and in metrics, so a project's owner never sees them. A later check would count them at
ingest per project, day and reason, kept for 31 days, and show them here.
