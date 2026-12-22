# The notes pass

Status: built, with five sources, traffic sources, traffic gaps, milestones, page launches and
cookieless shifts, each off by default.

`pug cron notes` writes chart notes about a project's own traffic: a referrer that brought far more
visitors than usual, visitors that fell far below usual for two days, a milestone such as the
project's best day yet, a new page that drew many visitors, or a share of cookieless visitors that
moved far. Each kind of note is a source.
Burst notes, about automated traffic, have a pass of their own, `pug cron bursts`
([annotations.md](annotations.md)).

A note the pass writes is an annotation of its source's origin ([annotations.md](annotations.md),
"Data"). People can dismiss it but not edit it, and a later pass extends a dismissed note without
showing it again.

## The pass

A k8s CronJob runs it every 5 minutes (image `cron-notes`, `cmd/cron/notes`), under its own
advisory lock (`cron.JobNotes`) and a 3-minute timeout. It exits 0 when another pass holds the
lock, and non-zero when a source fails.

Each pass:

1. Checks that the 30-minute rollup is built, since the sources read it, and which build it is, by
   its view's UUID (`rollup30m.BuildIDQuery`). Until a build has finished, the pass logs a warning and
   judges nothing. It checks again before each note, and skips the note when that build is gone, even
   if another has finished since: a rebuild drops the view before it empties the table, and makes
   another with a UUID of its own, so counts read in between can be short. A pass after the rebuild
   writes the note, unless the rebuild took so long that a traffic source's day is no longer today or
   yesterday.
2. Reads the live projects, each with its reporting zone. A zone this server can't load is UTC,
   with a warning that names the project.
3. Runs each source over them. A source that fails has logged and recorded its failure, and the
   next one still runs.
4. Logs one line for each source: its switch, and what it counted (candidates, notes written,
   notes extended, skips).

Every note goes through `annotations.WritePugNote` ([annotations.md](annotations.md)), which
extends the live note of the same group key instead of writing a second one, and only if it is
still the note the source read, at the version read. A note of the key that another write made,
changed or dismissed since the source read it is a skip, which the next pass, reading the note
again, makes good. So is a project deleted since the pass read it. A new note that would span less
than a minute, as in the first minute of its first half hour, is a skip too, and the next pass
writes it: `annotations_span_length` holds every note but a burst note to a minute at least.

A source looks only at its own notes, so one surge can get several, each saying something
different: a traffic source note says who sent the visitors, a best day note that the day is a
record, a first AI visit note that AI assistants have begun to send visitors, and a page launch
note which page took off.

Each note a source writes, or would write, gets a log line with its project, its origin, its start
and end, and a digest of its group key: the first 12 hex digits of the key's sha256. The key holds
what a client sent, such as a referrer domain, and a log is out of reach of any erasure.

## Who counts

A visitor is a distinct id in the rollup's rows with `bot = 0`. Cookieless ids count, so on a site
where many visitors reject consent, a note's count can be higher than the default chart's, which
leaves cookieless ids out.

For traffic sources, first AI visits and page launches, each pass judges yesterday, up to its end,
and then today. So the visitors who come in a day's last 5 minutes, after that day's last pass,
count the next day, and a day that meets a source's rule only then gets its note. A best day note
takes its last day's count again the next day, but a day that beats the best before it only in
those 5 minutes gets no note.

## Traffic sources

A traffic source note (`ORIGIN_TRAFFIC_SOURCE`, group key `referrer:<domain>`) says that a referrer
domain brought a project far more visitors in a day than on its usual day: "64 visitors from
news.example.com on Mar 4, usually about 1 a day. Top landing page: /blog/launch. Campaign: spring
(newsletter, email)." Its emoji is a megaphone (U+1F4E3), in the Traffic category.

**Days.** A project's days are its reporting zone's (`""` is UTC). A day starts at local midnight,
or at the start of the UTC half hour holding it when the zone's offset isn't a whole number of half
hours (Asia/Kathmandu's, say), up to 15 minutes early, so that every day is whole rollup buckets. A
day the clocks change on is as long as it is locally, and where the clocks skip midnight, the day
starts where they land. The reads put each half hour in a day by these starts, which the query is
given, never by ClickHouse's zone functions.

Each pass judges two days by the rule below: yesterday, up to its end, then today, the last day that
has started, up to now. A day's last pass runs up to 5 minutes before the day ends. If only that
day's passes judged it, a surge that meets the rule in those minutes would get no note, and a note
would leave their visitors out.

**The rule**, for each zone in use, over the zone's projects:

1. **Candidates:** a referrer domain (`$referrerDomain` not empty) with 15 or more visitors to a
   project on the day judged.
2. **Not judged**, each a skip:
   - one of the project's own hostnames: the `$hostname`s of its page views over the day and the 28
     days before, compared without case, one leading `www.` or a trailing dot, which a DNS name
     may end in and ingest keeps;
   - a search engine, by `attribution.IsSearchReferrer` on the domain without a trailing dot, so
     the channel taxonomy stays the one list;
   - a domain without a DNS name's shape (`attribution.ValidHostname`);
   - a domain past the project's 20 with the most visitors that day, once the others are out. Every
     project's notes share the pass's 3 minutes, and one project's domains could otherwise use them up.
3. **History:** the domain's visitors on each of the 28 days before the day. Only the days that start
   at or after the project's first events count: its first half hour with an event, read from a
   day before the first of the 28. The usual day averages the days that count, a day with none
   counting zero. A project with no day that counts isn't judged, or a new project's regular
   referrers would be surges against the days before it existed.
4. **Surge:** the day's visitors are at least 15, and at least 5 times the usual day. A domain
   with a live note (below) is judged against the usual day stored when that note started
   instead: a campaign's own days raise the later days' averages, and would otherwise end its
   note while it still runs.

**The note.** A note of the domain is live when it had a visitor on the day before the one judged, or
later: it ended after that day started, dismissed or not. One that ended as that day started had its
last visitor earlier, so a surge that runs to midnight and one two days later are two notes.

- A live note keeps its start and moves its end to the day's (below) when that is later, so a surge
  over several days is one note, and its text names the days: "Mar 4 to 9". It grows to 90 days
  after its start at most, as a gap note does. A pass that can't move its end writes it again only
  when it has more visitors, or a landing page or campaign with more (below), as when events arrive
  late, and never for a day the note doesn't cover.
- Otherwise a new note starts at the day's first half hour with at least twice a usual half hour's
  visitors (a 48th of the usual day), and at least one.
- For a note, the day ends 30 minutes after the start of its last half hour with a visitor from the
  domain, or now if that is earlier.

Its details (`TrafficSourceDetails`) hold the whole domain, the visitors over the note's span with
each counted once, the busiest day's visitors, the days from its first to its last, and
the usual day as it was when it started. The text keeps saying that usual day while the surge
raises later days' averages. It names the domain cut to 100 characters, and a domain with a DNS
name's shape holds no NUL.

**Landing page and campaign.** For each note, the pass also reads the day's page views from the
domain that ingest didn't tag as a bot's, from events, since the rollup holds one dimension a row:

- the path (`pathname`, not empty) that the most distinct visitors landed on;
- the campaign that the most arrived with: `utm_campaign`, not empty, with its `utm_source` and
  `utm_medium`, the three counted as one value.

A tie goes to the first value in order. A value counts only when 15 or more of the domain's
visitors had it that day: fewer could single a person out, and no erasure reaches a note. A live
note keeps, for each, whichever day's value had the most visitors, the stored one on a tie, so a
value it names cleared the bar on a day of its own. The details hold each value with its busiest
day's visitors, and the text adds "Top landing page: /blog/launch." and "Campaign: spring
(newsletter, email).", leaving out a source or medium that is empty.

The values are a client's, and anyone holding a project's public key can make up the 15 visitors a
value needs. Before they are stored, bytes that aren't UTF-8 are replaced (the details' encoding
refuses them), control characters (NUL among them, which Postgres refuses) and line and paragraph
separators are removed, and each is cut to 100 characters. A value holding `://` is left out: the
app draws a note's text as Markdown, where an address is a link, so a value could otherwise put a
link in a note in pug's voice; with line breaks removed, a value can't start a heading or a list
either. The rule fits the app's renderer, which links only `http://` and `https://` addresses.
CommonMark and GFM also link `//host`, `https:/host` and `www.host`, so a note's text shown anywhere
else, such as in MCP output or an email, must be escaped or shown as plain text. Leaving out a
campaign's source or medium keeps the rest of the campaign. Logs never print
the values. A sentence that would take the text past an annotation's 500 characters is left out,
and the details still hold its value.

**Cost.** Every ClickHouse read is under a 2 GiB `max_memory_usage`, and all but the last two are
of the 30-minute rollup. For each of the two days:

- for each zone, one read of the day's referrer rows of its projects;
- for the projects with a candidate left, their hostnames and their first events, and the
  candidates' history, at most 200 domains a read, since ClickHouse takes 256 KiB of query text by
  default;
- for each candidate whose project has a usual day, one Postgres read of its live note, which the
  rule needs;
- for each note, two reads of the one domain's rows, the day's half hours and the span's visitors,
  and two reads of events, one for the landing page and one for the campaign, over the one project's
  page views that day.

## Traffic gaps

A traffic gap note (`ORIGIN_TRAFFIC_GAP`, group key `project`) says that a project's visitors fell
far below usual for two days, which most often means its tracking stopped: "Visitors fell to 6 and 1
in two days from Mar 4, usually about 170 a day. Tracking may have stopped." Its emoji is a warning
sign (U+26A0), in the Data category.

**Blocks.** No zone: the blocks are 24 hours long and end on the last whole half hour, `end`, which
is now floored to the half hour. Block 0 is the latest 24 hours, block 1 the 24 hours before it, and
blocks 2 to 29 are the history. Only the note's text uses the project's zone, for its dates.

**The rule**, over every live project at once:

1. **Read:** each project's visitors in each block, of every kind of event, and its first half hour
   with events in the 31 blocks before `end`. A project with no rows there has no visitors in any
   block.
2. **History:** a block counts when it starts at or after the project's first events. One before
   them is left out, not counted as zero, so a project that breaks in its first week is still
   judged, and at least 2 history blocks must count. The usual day is the smaller of two medians,
   the upper middle value when the count is even: of the counted blocks among 2 to 8, the week
   before, and of all counted blocks. A single surge day can't move a median, and the smaller one
   keeps the end of a surge of several days from looking like a stop.
3. **Gap:** the usual day is at least 20, and blocks 0 and 1 each hold at most a fifth of it. Each
   must also hold at most a fifth of the same block a week before, block 7 or 8, when that block
   counts: a project whose weekends are a tenth of its weekdays would get a note every Monday
   otherwise. A block with no visitors is compared as if it had one, so a weekend with none isn't a
   fall from one with four or fewer. A real stop passes, since the week before was normal. On a site
   with no weekend visitors that stops on a Friday, it passes once both blocks are weekdays.
4. **Older projects:** before a new note, one more read looks for events before those 31 blocks. A
   project that has any is judged again with all 28 history blocks counted, so that a week of
   visitors after months of silence doesn't end in a gap note.

This source's candidates are the projects with a usual day of at least 20 at step 2.

**The note.** A project's gap note is live when it ended no earlier than block 1's start, dismissed
or not. One Postgres read finds every project's live note, so a project with no rows left in the
blocks still has its note extended.

- A new note spans blocks 1 and 0.
- A live note is extended to `end` while blocks 0 and 1 each hold at most a fifth of the usual day
  stored on it, never a new usual day, which the gap itself drags down. It is written only when its
  end moves.
- Once block 0 holds more, the note ends where it stands, a few hours into the recovery, and stays
  ended: it isn't extended once any 24 hours that ended after it did, on a half hour, held more than
  a fifth. Otherwise a note on a site with quiet Saturdays, whose tracking is fixed on a Friday,
  would run on across the recovery. Each pass reads those hours again, so passes that didn't run
  neither end a note nor hide a recovery. If visitors stay away for another two days, that is a new
  gap, with a note of its own.
- A note grows to 90 days at most.
- A project that stays dead gets no second note while the pass runs: its note runs on, and by the
  time it stops, the project's medians are far under 20. If no pass writes for two days, with the
  job stopped or the switch off, the note is no longer live, and a gap still going on after that
  gets a second note, over its latest two days. Both notes are right about the days they cover.

Extended past two blocks, the text gives the span's visitors a day, 24 hours of the span rounded
half up: "Visitors far below usual from Mar 4 to 9, about 2 a day, usually about 170. Tracking may
have stopped." Below 1 it says "under 1 a day", and "no visitors" for none.

Its details (`TrafficGapDetails`) hold the usual day, both blocks' visitors as they were when the note
was written, and the visitors over the note's span, each counted once.

**Late events.** An app that sends a day's events late lowers block 0 for a while. The two-day rule
absorbs that.

**Cost.** Every read is of the 30-minute rollup's `$__total__` rows, under a 2 GiB
`max_memory_usage`:

- one read of every live project's 31 blocks;
- for each note written, one read of its project's visitors over the span;
- for each new one, one read of its project's history before the 31 blocks;
- for each live one that blocks 0 and 1 would extend, one read of every 24 hours that ended after it
  did.

## Milestones

A milestone note (`ORIGIN_MILESTONE`) marks a milestone of a project's own. Its emoji is a trophy
(U+1F3C6), in the Traffic category, and its details (`MilestoneDetails`) hold one kind of
milestone.

### Best days

A best day note (group key `best-day`) says that a day was the project's best yet: "Best day yet:
240 visitors on May 14, past 180 on Apr 2." A day that is also the first to reach a round number of
visitors (100, 500, 1,000, 5,000, 10,000, 50,000 or 100,000) says that instead: "First 100-visitor
day: 130 visitors on May 14, past 90 on Apr 2." Its days are the project's, as a traffic source's
are, and a day's visitors are of every kind of event.

**The rule**, for each zone in use, over the zone's projects:

1. **Read:** each project's visitors on today and on each of the 28 days before it, and the start
   of each day's last half hour with any, in one read.
2. **Candidates:** a project with no live note (below) whose today passes the best of those 28
   days, by the rule in step 4. Only the candidates are read further back, in one read for the
   zone: their visitors on each of the 400 days before today.
3. **History:** a project needs at least 28 days with visitors among the 400, or a new project's
   every day would be its best yet. Only days since the project was created count toward the 28,
   its creation day included: a wrong clock or an import dates events before the project existed.
   Its best day before today is the one of all 400 with the most visitors, the latest on a tie, as
   the chart shows the days before its creation too.
4. **Best day:** today has at least 20 visitors, and at least a tenth more than the best day
   before it, or it reaches a round number that day didn't. The floor and the tenth keep a small
   project's slow climb from a note every few days. A project that passes is read once more, for
   its best day before the 400. When that day had more visitors than the best of the 400, it may
   have reached the round number, so only the tenth counts, and the note says "Best day in over a
   year" instead. Older events that made no better day, such as a wrong clock's, change nothing.

This source's candidates are the projects that step 2 reads further back, and those of first AI
visits (below).

**The note.** A best day note spans its days, from the first's start to 30 minutes after the
last's last half hour with a visitor, or now if that is earlier. Its last day is always its best.

- It is live, dismissed or not, while it reaches into yesterday or today, however little: one whose
  last day was the day before yesterday ended by yesterday's start, and today can't join it.
- Yesterday is over, so a live note whose last day is yesterday takes that day's count and end
  again when they moved, as they do with a day's last minutes and with events that come late.
- Today joins a live note when it is a best day past the note's best day, by step 4, and the note
  then reads "Best days yet, May 14 to 15: 260 visitors on May 15, past 180 on Apr 2."; a round
  number one of its days reached and no earlier day did gets a sentence of its own: "No earlier day
  reached 1,000."
- A note keeps the best day before it as stored when it started, holds 90 days at most, so that a
  best day after them doesn't join it, and is written only when its best day's visitors or its end
  move.

Its details (`BestDay`) hold the best day's visitors and start, the best day before the note's and
its start, the round number reached, the note's days, and whether a day before the 400 was better
than the best of them.

**Cost.** Every read is of the 30-minute rollup's `$__total__` rows, under a 2 GiB
`max_memory_usage`:

- for each zone, one read of its projects' 29 days, and one Postgres read of their live notes;
- for each zone with a candidate, one read of the candidates' 400 days, and, for those that pass,
  one of all their older rows.

The read of 400 days merges each half hour's visitors first, then puts each half hour in its day,
so it looks up a day once a half hour rather than once a row. The read of older rows has ClickHouse
find each half hour's day in the project's zone instead, since an event can be dated decades back:
the day of its last second, so that a day starts where it does in the other reads. A project whose
today passes its 28 days but not its 400 is read again on every pass that day.

### First visitors from AI assistants

A first AI visit note (group key `first-ai`) marks the day a project's first visitors from AI
assistants came: "First visitors from AI assistants: 3 on May 14." A visitor is an AI assistant's
when the referrer domain or the utm_source of one of their page views is, as the channel taxonomy
tells them: a referrer domain that is one of `attribution.AIDomains` or a subdomain of one, or a
utm_source, without case, that is one of `attribution.AISources` or such a domain. The pass
matches the rollup's `$referrerDomain` and `$utmSource` rows itself rather than reading
`$channel`, which events stored before the taxonomy had an AI channel lack. A utm_medium doesn't
matter here, though a paid one files the visit in a paid channel.

**The rule**, for each zone in use, over the zone's projects, on yesterday and then on today:

1. **Read:** each project's visitors from AI assistants on the day, and its first and last half
   hours with any.
2. **Once:** a project with a first AI visit note of any age, dismissed or not, gets no other. One
   Postgres read finds every project's.
3. **Candidates:** a project with no such note and no visitor from an AI assistant in the 28 days
   before the day.
4. **First:** it had none before those 28 days either, back to its first events, and it has at
   least 28 days with visitors among the 400 before the day, counted from its creation, as a best
   day needs.

**The note** spans the day's first half hour with a visitor from an AI assistant to 30 minutes after
the last, or now if that is earlier, and grows while the day lasts. The next day's passes give it
the day's last visitors. Its details (`FirstAiVisit`) hold its visitors from AI assistants. It
names no assistant: on a day an assistant's domain brings 15 or more visitors, a traffic source
note names it.

**Cost.** For each zone and each of the two days, one read of the day's referrer and utm_source rows
of its projects, and, when one of them has visitors from AI assistants, one Postgres read of the
first AI visit notes. For each zone with a candidate, a read of its 28 days of those rows, and only
for a candidate with none, one of every older row and one of its 400 days. A project with such
visitors every day stops at the 28 days.

## Page launches

A page launch note marks a new page that drew a crowd in its first week: "New page /blog/launch
drew 150 visitors on May 14, first viewed May 12." A page is a `$pathname` of page views that ingest
didn't tag as a bot's, and its visitors are counted once a day, cookieless ones included.

**The rule**, for each zone in use, over the zone's projects, on yesterday and then on today:

1. **Busy:** a page that drew 15 or more visitors on the day. 15 is also the bar a client value
   passes before a note prints it.
2. **Screen:** a busy page with a view in the 28 days before the day, before the window's first
   day, is an old page, and drops out. The window is the day of the page's first view and the 6
   days after it, so its first day is 6 days before the day judged.
3. **At most 20:** of each project's pages left, the pass judges the 20 with the most visitors on the
   day, since every project's notes share its 3 minutes. The rest are skips, and one that has a note
   keeps it as it was. A path that holds `://` is a skip too, and takes none of the 20 places: a
   note can't print it.
4. **Once:** a page gets one launch note, ever, found by its key: `page:` and a digest of its path.
   A busy page with a note, dismissed or not, extends it while the note's first view is in the
   window, but not back to a day before the note's start. One with none is a candidate.
5. **New:** a candidate is noted when it has no view at all before the window's first day, and its
   first view came 14 or more days after the project's first day: the day of its first events or of
   its creation, whichever is later. A page viewed in a project's first days was there before pug
   saw it, and a project's creation day outweighs events dated earlier, such as a wrong clock's or
   an import's.

**The note** spans the day's first half hour with a view of the page to 30 minutes after the last,
or now if that is earlier. Each later day of the window that draws 15 or more grows it to cover that
day, and becomes its peak day when it drew more than the peak, so a note can span a quieter day
between two busy ones. Its details (`PageLaunchDetails`) hold the path, cut to 100 characters, the
half hour of its first view, its visitors since then, and its peak day. The text names the first
view's day only when it came before the peak day.

**Cost.** For each zone and each of the two days, one read of its projects' page rows over the day
and the 22 days before the window. Then a Postgres read for each page judged: one first viewed in
the window, or one back after 22 days or more away. For candidates, a read of their projects' every
page row, which is the costly one, and one of their `$__total__` rows. A page that the full read
rules out, such as one back after weeks away, is read again on every pass that day and the next. A
read names 20 pages at most, and more take more reads: a path can take 4 KiB, and ClickHouse takes
256 KiB of query text by default.

## Cookieless shifts

A cookieless shift note (`ORIGIN_COOKIELESS_SHIFT`, group key `project`) marks the day a project's
share of cookieless visitors moved far, up or down: "From Mar 9, 60% of visitors are cookieless, up
from 5%. Without them, visitors went from about 38 to 20 a day; with them, from 40 to 50. The
consent banner or SDK setup may have changed." Charts leave cookieless visitors out unless someone
includes them, so on such a day they jump or fall though the site's traffic may not have. The text
gives both counts, so a reader can tell which it was. Its emoji is a cookie (U+1F36A), in the Data
category.

Its days are the project's, as a traffic source's are, and whole ones only. Each day's visitors are
counted on their own and then summed: a cookieless visitor's id changes every day, so distinct ids
over several days would count that visitor once a day and any other only once.

**The rule**, for each zone in use, over the zone's projects:

1. **Read:** each project's visitors on each of the last 43 whole days, and the cookieless ones
   among them, in one read.
2. **Shift:** two days in a row with 20 or more visitors each, and a cookieless share that is on
   both at least 30 percentage points above the share of the days before them, or on both at least
   30 below. One odd day makes none.
3. **Days before:** the 14 days before those two, with 50 or more visitors in all. Days before the
   project's first visitors don't count. Nor do the days up to the first day of the shift before
   this one, so a change that lasts is one shift, and a change back is another, judged against the
   days between the two.
4. **Fresh:** a shift is noted when its second day is one of the last 7, so passes that failed for a
   few days still note it, on the right day. The read lets a pass look for shifts over 28 days,
   oldest first. One that is no longer fresh gets no note, but still ends the days before the next:
   with the source switched on 10 days after a change, the pass writes nothing, where one that
   looked back a week alone would name a later day.

This source's candidates are the fresh shifts that have no note yet.

**The note** spans the first of the two days. It is written once the second is over, one to three
days after the change: a change late in a day moves that day's share too little, and the next day is
then the first. A site with under 20 visitors a day on weekends that changes on a Friday can get a
note dated Monday. A shift's note is never extended, and a dismissed one counts as noted.

Its details (`CookielessShiftDetails`) hold the visitors of the two days and of the days before
them, the cookieless ones among each, and how many days before were counted.

**What it doesn't say.** Pug sees the share move, not why, so the text says what may have changed.
The other sources count cookieless visitors, so a change in how visitors are counted can look like
traffic to them: a site that sent nothing for visitors who hadn't consented, and starts to count
them as cookieless, gains visitors it had all along, and can get a best day or a traffic source note
for it. They aren't held back on such a day, since a shift is known only once its second day is
over.

**Cost.** For each zone, one read of its projects' `$__total__` rows over 43 days, under a 2 GiB
`max_memory_usage`, and one Postgres read of the last cookieless shift notes.

## Switches

Each source has its own switch, off by default:

| Source | Switch |
|---|---|
| Traffic sources | `PUG_TRAFFIC_SOURCE_NOTES_ENABLED` |
| Traffic gaps | `PUG_TRAFFIC_GAP_NOTES_ENABLED` |
| Milestones | `PUG_MILESTONE_NOTES_ENABLED` |
| Page launches | `PUG_PAGE_LAUNCH_NOTES_ENABLED` |
| Cookieless shifts | `PUG_COOKIELESS_SHIFT_NOTES_ENABLED` |

Off, a source reads and judges as it would on, and logs each note it would write or extend, so its
notes can be checked against the logs before it goes on. Nothing is stored, so each pass that would
write a note logs it again: a traffic source's, a first AI visit's and a page launch's on the next
day too, and a cookieless shift's for a week.

## Cost

The pass itself reads one row of ClickHouse's `system.tables`, again before each note, and the live
projects from Postgres. Each source's section says what its own reads cost.
