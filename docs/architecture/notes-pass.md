# The notes pass

Status: built, with one source, traffic sources, off by default.

`pug cron notes` writes chart notes about a project's own traffic, such as a referrer that brought far
more visitors than usual. Each kind of note is a source. Burst notes, about automated traffic, have
a pass of their own, `pug cron bursts` ([annotations.md](annotations.md)).

A note the pass writes is an annotation of its source's origin ([annotations.md](annotations.md),
"Data"). People can dismiss it but not edit it, and a later pass extends a dismissed note without
showing it again.

## The pass

A k8s CronJob runs it every 5 minutes (image `cron-notes`, `cmd/cron/notes`), under its own
advisory lock (`cron.JobNotes`) and a 3-minute timeout. It exits 0 when another pass holds the
lock, and non-zero when a source fails.

Each pass:

1. Checks that the 30-minute rollup is built (`rollup30m.BuiltQuery`), since the sources read it.
   Until a build has finished, the pass logs a warning and judges nothing.
2. Reads the live projects, each with its reporting zone and when it was created. A zone this
   server can't load is UTC, with a warning that names the project.
3. Runs each source over them. A source that fails has logged and recorded its failure, and the
   next one still runs.
4. Logs one line for each source: its switch, and what it counted (candidates, notes written,
   notes extended, skips).

Each pass starts one project further on than the last, so that when passes run out of their 3
minutes, they don't all leave out the same projects.

Every note goes through `annotations.WritePugNote` ([annotations.md](annotations.md)), which
extends the live note of the same group key instead of writing a second one, and only if it is
still the note the source read, at the version read. A note of the key that another write made,
changed or dismissed since the source read it is a skip, which the next pass, reading the note
again, makes good. So is a project deleted since the pass read it.

Each note a source writes, or would write, gets a log line with its project, its origin, its start
and end, and a digest of its group key: the first 12 hex digits of the key's sha256. The key holds
what a client sent, such as a referrer domain, and a log is out of reach of any erasure.

## Who counts

A visitor is a distinct id in the rollup's rows with `bot = 0`. Cookieless ids count, so on a site
where many visitors reject consent, a note's count can be higher than the default chart's, which
leaves cookieless ids out.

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
   - of the domains without a live note (below), one past the project's 200 with the most visitors
     that day, since each takes a read of its history.
3. **Usual day:** the average of the domain's visitors over the 28 days before the day, a day with
   none counting zero. Only the days since pug began to track the site count, or its regular
   referrers would be surges against the days before: those that start at or after the project's
   first page view since its creation, to the half hour and read from a day before the first of the
   28. So a server's events, a crawler's page views and a page view dated before the project
   existed are no history of the site. A project with no day that counts isn't judged.
   A domain with a live note is judged against the usual day stored when that note started instead:
   a campaign's own days raise the later days' averages, and would otherwise end its note while it
   still runs.
4. **Surge:** the day's visitors are at least 15, and at least 5 times the usual day.
5. **Places:** at most 20 of a project's notes cover part of a day, dismissed ones too. Anyone
   holding a project's public key can make domains up, which could otherwise fill its chart, and use
   up the 3 minutes every project's notes share. A domain whose note already covers part of the day
   keeps its place. The places left go first to the domains with a live note from the day before,
   then to those with the most visitors. A surge without a place is a skip, and each pass logs how
   many a project has. So once 20 sources have notes on a day, one that surges later that day gets
   none, however many visitors it brings.

**The note.** A note of the domain is live when it had a visitor on the day before the one judged, or
later: it ended after that day started, dismissed or not. One that ended as that day started had its
last visitor earlier, so a surge that runs to midnight and one two days later are two notes.

- A live note keeps its start and moves its end to the day's (below) when that is later, so a surge
  over several days is one note, and its text names the days: "Mar 4 to 9". It holds 90 of the
  project's days at most, counted by date: a limit in hours could fall within a day, whose visitors
  are counted whole. A pass that can't move its end writes it again only when it has more visitors,
  or a landing page or campaign with more (below), as when events arrive late, and never for a day
  before the note's first or past its last. More visitors alone don't make it write a note that runs
  on into the day after: it judges that day next, and counts the note's whole span again.
- Otherwise a new note starts at the day's first half hour with at least twice a usual half hour's
  visitors (a 48th of the usual day), and at least one.
- For a note, the day ends 30 minutes after the start of its last half hour with a visitor from the
  domain, or now if that is earlier. A new note that would span less than a minute, as in the first
  minute of its half hour, waits for the next pass: `annotations_span_length` holds every note but a
  burst note to a minute at least.

Its details (`TrafficSourceDetails`) hold the whole domain, the visitors over the note's span with
each counted once, the busiest day's visitors, the days from its first to its last, and
the usual day as it was when it started. The text keeps saying that usual day while the surge
raises later days' averages. It names the domain cut to 100 characters, and a domain with a DNS
name's shape holds no NUL.

**Landing page and campaign.** For each note, the pass also reads the day's page views from the
domain that ingest didn't tag as a bot's, from events, since the rollup holds one dimension a row:

- the path (`pathname`, not empty) that the most distinct visitors landed on, the first of each
  session's page views that day. On a single-page site the pages a visitor opens next carry the
  same referrer, and counting those would name a page like `/pricing` that they went on to;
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

- for each zone, one read of the day's referrer rows of its projects, 5,000 of them at a time, since
  a read names each and ClickHouse takes 256 KiB of query text by default;
- for the projects with a candidate, their hostnames, and one Postgres read of their sources' live
  notes;
- for the candidates without a live note, their projects' first page views, with one more read for a
  project that has any from before its creation, and their history, at most 200 domains a read;
- for each surge with a place, at most 20 a project, two reads of the one domain's rows, the day's
  half hours and the span's visitors, and two reads of events, one for the landing page and one for
  the campaign, over the one project's page views that day.

Past the pass's 3 minutes, this source stops with one error, rather than fail on every read it has
left. The notes it wrote stay. It writes a day's new notes before it extends the live ones, which
would otherwise keep passes that are cut short from ever getting to a new one.

## Switches

Each source has its own switch, off by default:

| Source | Switch |
|---|---|
| Traffic sources | `PUG_TRAFFIC_SOURCE_NOTES_ENABLED` |

Off, a source reads and judges as it would on, and logs each note it would write or extend, so its
notes can be checked against the logs before it goes on. Nothing is stored, so each pass that judges
the day logs its note again, on the next day too.

## Cost

The pass itself reads one count from ClickHouse's `system.tables`, and the live projects from
Postgres. Each source's section says what its own reads cost.
