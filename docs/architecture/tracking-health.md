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
- `UNKNOWN`: the check could not run, because its read failed or took longer than 15 seconds. The
  others still answer, and the call fails only when none could run.

A check that ran gives the events it found: how many, and when the earliest and the latest were
dated. Its details say more, for its kind. The server returns numbers only; the app words them, so
the same answer can read as a panel line or a longer explanation.

Every role reads it (`authz.ResourceTrackingHealth`, on the viewer floor), and there is nothing to
write. It needs a signed-in person: a private key can't call it, since only the app shows it.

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

Two more were considered and left out, because events rarely carry them: property names a filter
can't name (the filter's name pattern is stricter than what ingest stores), and a property that
holds numbers in some events and text in others.

## Cost

Four reads of the project's events, one after the other, each under `max_memory_usage` of 2 GiB and
stopped after 15 seconds:

- the old SDK read: the window's events without a platform, and the `$sdkVersion` and `$lib` of
  those;
- the email read: the URL and the custom properties' text values of the window's events, the
  costliest of the four on a project that sends many properties;
- the clocks read: the project's events from the window's start on, grouped by day;
- the before-project read: the project's events dated before its creation. The table is sorted by
  project and time, so it reads almost nothing for a project that imported nothing.

Distinct addresses and visitors are counted with `uniq`, whose memory has a limit where
`uniqExact`'s grows with every address: a project can send one in every event. It is exact for the
few the thresholds ask about, and past some 50,000 it is an estimate, within about 1%.

Nothing stores the answer: each call runs the reads again. That suits a panel someone opens. A line
on the Overview, read on every page load, would need the answer kept first, as a dashboard tile's
is (`max_age`).

## Not yet

Events ingest refuses (a bad name, a property past a limit) are counted only in each batch's
response and in metrics, so a project's owner never sees them. A later check would count them at
ingest per project, day and reason, kept for 31 days, and show them here.
