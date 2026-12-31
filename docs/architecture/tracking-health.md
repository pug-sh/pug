# Tracking health

Status: built. `internal/core/trackinghealth`, served to the app by
`dashboard.trackinghealth.v1.TrackingHealthService` and to connected assistants and private keys by
`shared.trackinghealth.v1.TrackingHealthService`.

A project's events can be wrong in ways no chart shows. An old browser SDK leaves its bots counted
as people, a device clock running ahead puts a day's events on a later day, a site that sends
people's email addresses in its events keeps data it never meant to, a release can break the
tracking of one event while all the others keep coming, page views sent as `pageview` are missing
from everything pug counts by `page_view`, and a site that sends each page view twice looks twice as
busy as it is. Tracking health checks the events a project already stored for these problems and
says what it found, so the project's owner can fix what sends them.

## The call

`GetTrackingHealth` takes the project from `x-project-id` and returns one check per kind, those
that found nothing included, in the order of `TrackingCheckKind`. Each check has a state:

- `OK`: nothing to report.
- `INFO`: worth knowing. It needs no fix, or only the project's owner can tell whether it does.
- `WARN`: something to fix.
- `UNKNOWN`: the check could not run, because a read failed or it took longer than 8 seconds. The
  others still answer, and the call fails only when none could run.

A check that ran gives the events it found: how many, and when the earliest and the latest were
dated. The one about events that stopped has none to give, and the one about names gives them for
each name. A check's details say more, for its kind. The server returns numbers and names only; the
app words them, so the same answer can read as a panel line or a longer explanation.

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

An event whose name pug has its own name for, as the next check knows them, hasn't stopped when that
name took over from it: after a rename, or once a site that sent both drops the other one. That goes
by how often pug's name comes from the first day it came after the stop, for each of the project's
visitors, against the two names together over the four weeks. What one visitor sent under both names
on a day counts once.

- It must come at least three quarters as often as the two did.
- At least half of what came under the other name must go on. Where pug's name already brought four
  in five, it comes often enough by itself, and only what it gained tells a rename from a break.

A server's `order_completed` that breaks while the browser's `purchase` goes on stays on the list:
the two come under different visitor ids, so together they were more than the browser's alone. The
server's ids go when its event does, though. The project then seems to have fewer visitors, and for
those the browser's can look like enough. So when pug's name brought more than a quarter of the two,
fewer visitors count only as far as those who sent something else got fewer too, and not at all when
nobody sends anything else. With a quarter or less, what is left can't pass for both: an event only
counts as stopped while about half of the usual visitors or more keep coming, and for those at least
three eighths of the two would have to be left. A site that sent both names from the same page loses
no visitors with one of them. So where three quarters or more of what came under the other name also
came under pug's, fewer visitors count in full.

The rule can be wrong both ways, since how often an event comes changes from week to week. The less
came under the other name, the closer a break and a rename look, and the more often one is taken for
the other. Right after a rare event's rename a quiet week can show the event as stopped, until more
of them come. When pug's name stops as well, the old one is listed again only while pug's has been
sent for too short a time to be judged by itself.

It can't see everything. An event that breaks on one page or in one app version goes on elsewhere.
And a cookieless visitor has a new id each day, so where people decline cookies one person can count
as several.

`StoppedIn` answers the same for a past week, or any span of the project's days: the events that
counted as stopped when the span ended and not yet when it began, 20 at most, those that the most
visitors sent first. An event that had stopped before the span, came back in it and stopped again is
among them: that stop is the span's. So is one that pug's name had taken over from before the span
and that counts as stopped when it ends, since then that name stopped too. One that people sent
again within 2 days after the span isn't, since it only took a break. That goes by the events pug
has when it looks. The weekly email is worked out on the Monday morning, so an event that comes back
on the Tuesday is still in it.

When a read of what came under pug's own names fails, the check doesn't judge an event that may only
have been renamed: it is neither on the list nor among the events that the check says it judged.
`StoppedIn` then goes by each event's own name alone, and says that it isn't sure. An event that was
only renamed in the span is in its list. One that was renamed before the span is not, even if pug's
name for it stopped in the span. To have that one too, the list would need every event that pug has
its own name for and that was renamed or removed in the 90 days before, and each week would tell them
again as new. Whoever asks for such a week gets an error, as after any failed read, and the weekly
email's job asks again before it stores one ([alerts.md](alerts.md#which-weeks)).

**Nonstandard names.** Events that pug has its own name for (`proto/common/events/v1`) and that came
under another one, and properties of pug's own events that came spelled another way. pug knows what
its own names mean, and can only guess at others: it counts arrivals, pages and traffic sources by
`page_view` and `screen_view` alone.

An event's name is another one for pug's own when either:

- the two have the same letters, whatever their case and the `_`, `-` or `.` between them, as
  `PageView` and `page-view` have. That leaves out `click`, `rage_click`, `dead_click`, `scroll`,
  `form_start` and `form_submit`: pug-web sends those for every click, scroll and form, and a site's
  own `Click` is usually one certain button's;
- it is among the names that Google Analytics, Segment or PostHog give the same action, and plain
  variants of those: `begin_checkout` for `checkout_started`, or Segment's Order Completed for
  `purchase`. The list, `otherNames`, leaves out a name that can mean something else, as `view_item`
  can.

It doesn't guess at typing errors. A property goes by its letters alone, spaces left out too, and
only on an event that came under pug's own name. The SDKs send `productId`, and the proto's spelling
`product_id` is right as well.

`INFO` on any, never `WARN`: only the project's owner knows what an event of theirs means. There is
no least number of visitors, since a wrong name is as wrong for the first one. The details list 20
events at most, those that the most visitors sent first, and 20 properties, the most recently sent
first: how often a property came is only kept by month, so it would count what came before the window.
Each event comes with how many events came under either name, which say what to do:

- none came under pug's name: send that instead;
- `duplicate`: nine in ten or more have one under pug's name from the same visitor on the same day.
  So the same actions probably come under both names. Only the code that sends them can show that,
  and then the other one can go;
- otherwise someone has to look first. A browser's `purchase` and a server's `order_completed` come
  under different visitor ids, and one name for both would count each order twice. Or an app's older
  versions still send the old name.

A name leaves the list once pug's own was last sent 2 days or more after it, and otherwise 30 days
after it last came. The stored events keep the name they came under, so charts, dashboards and goals
that use the old name then need pug's as well.

**Repeated page views.** Sites where one page view in ten or more repeats the one before it: the
same page again, by the same visitor in the same visit, less than 10 seconds later. Each repeat is
an event like any other. So the site's page views and the project's usage are too high, and a visit
to a single page no longer counts as a bounce. The browser SDK's releases before 0.1.16 cause this
by themselves: they send a page view whenever a site writes its address again, as many routers do
right after they changed it.

A page is its path, its query and its hash route, as in `#/about` or `#!/about`. A slash at the end
or an anchor makes no other page. The query counts here, though the SDK sends no page view when only
that changes: a site can load a page for each query, and its page views would otherwise look like
repeats that nobody can fix. A copy of an event that hasn't merged away yet is neither a page view
nor a repeat here. Only the project's total, `page_view_count`, has it, as every raw count.

A site is a host, with or without the dot that a DNS name may end in, and each is judged by itself. A
host that isn't on the public web, such as `localhost`, is left out, and so are page views without
one, as an app's. The check judges a site by the last 7 days of the project's reporting zone, today
included. If those hold fewer than 50 page views or 10 visitors, it takes as many more of the window's
days as it needs. A site with too few in all of them isn't judged, and the details say how many were,
so that `OK` for a site that nobody can judge yet doesn't read as a clean one. Of a project's sites it
judges the 100 with the most page views, and lists 20 at most, the largest share of repeats first. At
least 5 visitors have to have sent them, since fewer can be one team's habit.

After an update of the SDK, a site's older page views would keep it on the list for days. So once
more than half of its latest 20 page views come from a release that counts each page once, those of
the releases before no longer count.

`WARN` when at least half of a listed site's repeats come from those releases, since an update fixes
them, and `INFO` when something else sends them: a `page_view` sent by hand beside the SDK's own, or
the tracking code twice on a page. Only the project's owner can find that.

Two more were considered and left out, because events rarely carry them: property names a filter
can't name (the filter's name pattern is stricter than what ingest stores), and a property that
holds numbers in some events and text in others.

## Cost

The checks read the project's events one after the other, each check for at most 8 seconds, so that
all of them fit in the minute a client waits, and each read under `max_memory_usage` of 2 GiB:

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
  answer without a version would say that there was none. When an event is overdue that pug has
  another name for, two more reads go from the first day of its four weeks on: one counts the
  visitors who sent something else on each day, the other what came under both names. The two get 3
  seconds together, and when one fails the check only doesn't judge that event. `StoppedIn` makes the
  same reads, and one more to see whether an event came back. It has 15 seconds for all of them,
  because no other check has to fit in the same minute;
- the names reads: the window's events under pug's own names and under others for them, and the
  project's property names, which have a table of their own and hold bots' too. Only once an event
  came under another name than pug's does a second read of the window's events count both names, for
  each visitor and day;
- the repeated page views reads: how many page views and visitors each host had on each day of the
  window, which says which days to judge it by. For that it counts them by their IDs, without
  copies, and only up to the 50 that a site needs. Only for the hosts that had enough does a second
  read compare each page view of those days with the one before it in the same visit. It compares
  hashes, since whole URLs would take over a kilobyte of memory for each page view, and it alone
  reads which release sent them, from the properties, the costliest column.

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
