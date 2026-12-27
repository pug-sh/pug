# The notes pass

Status: built, with seven sources, traffic sources, traffic gaps, milestones, page launches, new
content, cookieless shifts and new versions, each off by default.

`pug cron notes` writes chart notes about a project's own traffic: a referrer that brought far more
visitors than usual, visitors that fell far below usual for two days, a milestone such as the
project's best day yet, a new page or new content in an app that drew many visitors, or a share of
cookieless visitors that moved far. It also notes when a new version of the project's website or app
went out. Each kind of note is a source.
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
   judges again on whole counts, and writes the note if it still holds. A real one is lost if its
   time has passed by then: a best day is over, a gap's visitors are back, or the day of any other
   note is no longer today or yesterday.
2. Reads the live projects, each with its reporting zone and when it was created. A zone this
   server can't load is UTC, with a warning that names the project.
3. Runs each source over them, one after the other. New content comes behind the other sources of
   new notes, since its reads are the heaviest and all of them share the 3 minutes. A source that
   fails has logged and recorded its failure, and the next one still runs.
4. Logs one line for each source: its switch, and what it counted (candidates, notes written,
   notes extended, skips).

Each pass starts one project further on than the last, so that when passes run out of their 3
minutes, they don't all leave out the same projects.

Every note goes through `annotations.WritePugNote` ([annotations.md](annotations.md)), which
extends the live note of the same group key instead of writing a second one, and only if it is
still the note the source read, at the version read. A note of the key that another write made,
changed or dismissed since the source read it is a skip, which the next pass, reading the note
again, makes good. So is a project deleted since the pass read it. A new note that would span less
than a minute, as in the first minute of its first half hour, is a skip too, and the next pass
writes it: `annotations_span_length` holds every note but a burst note to a minute at least.

No source looks at another's notes, so one surge can get several, each saying something
different: a traffic source note says who sent the visitors, a best day note that the day is a
record, a first AI visit note that AI assistants have begun to send visitors, and a page launch or
content launch note what took off.

Each note a source writes, or would write, gets a log line with its project, its origin, its start
and end, and a digest of its group key: the first 12 hex digits of the key's sha256. A key can hold
what a client sent, such as a referrer domain, and a log is out of reach of any erasure.

### A look at a past day

`Service.Look` runs the sources over one project, as a pass at the time its caller gives would have. It
is there for the demo ([demo.md](demo.md)), whose history is written at once: a look at each past day
writes the notes that pug would have written that night. The caller also says when the project was
created, since the demo's project is younger than its history.

One look a day is enough when it is at the day's end, as at its last millisecond. A surge's visitors have
a day to reach a goal, and only the look at the next day's end sees all of them have it. It counts a best
day's late visitors too. An hour after midnight would be too early: some would still have time, and no
later look comes back to them. Only a day that becomes the best in its last hour and a half gets no note.

A look counts no goal and no next step at or after its time, since pug would not have known of it. A pass
does count one that a wrong clock dates ahead.

The days are looked at in their order. A look at an earlier day would write over what a look at a later one
has counted. Another look at the last one is fine, as after a restart.

A look never finds new content. That source counts only events that had arrived by the day it judges, and
all of a history that is written at once arrives today. The job is not misled either: it asks first whether
the app's ids had arrived three weeks before. A look also leaves notes alone that older passes wrote without
their usual number (`older_traffic_source`, below).

While the 30-minute rollup is not built, `Look` fails where a pass only warns, since no later look comes
back to the day. It also fails when a rebuild of the rollup began before it was done.

## Who counts

A visitor is a distinct id in the rollup's rows with `bot = 0`. Cookieless ids count, so on a site
where many visitors reject consent, a note's count can be higher than the default chart's, which
leaves cookieless ids out.

For traffic sources, first AI visits, page launches and new content, each pass judges yesterday, up
to its end, and then today. So the visitors who come in a day's last 5 minutes, after that day's
last pass, count the next day, and a day that meets a source's rule only then gets its note. Best
days run at least 65 minutes behind, so a day's last visitors are counted before the next day is
judged.

## Traffic sources

A traffic source note (`ORIGIN_TRAFFIC_SOURCE`, group key `referrer:<domain>`) says that a referrer
domain brought a project far more visitors in a day than on its usual day, and what they did: "64
visitors from news.example.com on Mar 4, usually about 1 a day. 6 of them (9%) took a next step
within a day, on top of the usual 2 in that time. Top landing page: /blog/launch. Campaign: spring
(newsletter, email)." Its emoji is a megaphone (U+1F4E3), in the Traffic category. `pug cron alerts`
emails the project's people about one that is big for the project, while its visitors still come
([alerts.md](alerts.md), "Which surges").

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
  a landing page or campaign with more, as when events arrive late, or news of their next steps (both
  below), and never for a day before the note's first or past its last. More visitors or more steps
  alone don't make it write a note that runs on into the day after: it judges that day next, and
  counts the note's whole span again.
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

**Outcome.** Each note also says how many of the domain's visitors took a next step, so a surge
that brought customers reads apart from one that brought only visitors. A next step is an event that
ingest didn't tag as a bot's, by fixed rules (`outcome.go`):

- a conversion of pug's event catalog (`proto/common/events/v1`): `signup`, `trial_started`,
  `trial_converted`, `subscription_started`, `checkout_started`, `add_to_cart`, `purchase`,
  `payment_succeeded`, `app_install` or `file_downloaded`;
- an event of the site's own, a kind the catalog doesn't hold, whose name reads as a conversion that
  went through. The name is read word by word, however it joins its words (`tour_booked`,
  `tourBooked`), so `tour_booked` and `user_signed_up` count and `bookmark_added` doesn't. A name
  that only looked at something (`quote_hovered`), failed (`signup_failed`), was called off or
  undone (`booking_cancelled`, `newsletter_unsubscribed`), or set a list's filter or order
  (`apply_filter`) doesn't count either;
- a click on a text of at most 40 characters that reads as a call to action ("Book now", "Start
  free", "Pricing"): a button's, not a paragraph's, nor one that offers to share the page ("Share on
  WhatsApp");
- a click on a link that calls or writes to somebody (`tel:`, `sms:`, `mailto:`, WhatsApp, Telegram,
  Skype, FaceTime) or books a time (Calendly, Cal.com), by the click's `href`, which only newer
  browser SDKs send. A link that shares the page by email, text message or WhatsApp names nobody, so
  a click on it never counts, even when its text is "WhatsApp". A public Telegram name isn't such a
  contact either, nor is the invite to a WhatsApp group. A Telegram group's invite reads as a number
  does, so it counts. For the 28 days after a site starts sending `href`, the usual number still
  misses some of these clicks;
- a form that isn't for signing in or out or for searching, which visitors do with no step toward
  anything. Pug judges it by its page's path and its action's, read word by word, so a form on
  `/blog/designing-a-logo` counts and one sent to `/logout` doesn't.

A visitor took one when it came within a day of their first page view from the domain over the
note's span. The visitors are distinct ids, as in the note's own count, but a step is matched to
them by person, through `identity_union` as funnels do (`insights.md`, "Identity Resolution"):
`identify()` gives a visitor another id, and a site sends most sign-ups and purchases under it.

Beside them, a note says how many of the project's visitors, from any source, usually take a next
step in as much time. That is an average over the same hours of the days before: a note from 8:00 to
20:00 is set against 8:00 to 20:00 on each of the 28 days before it, and one that runs for a day and
a half against the 14 stretches of that length that fit in them, each starting at the same local
time. A stretch counts when it starts at or after the site's first page view since the project was
created, as for the usual day: before that pug wasn't tracking the site, or an import brought its old
page views without the steps that followed them. With none that counts, there is no usual number. Pug
counts it again only when the note covers more time than at its last write, or has none.

Two simpler numbers would mislead. A share would: people who follow a link from a post take fewer
next steps each than people who already know the site, so a share makes most posts look like a
disappointment, however many next steps they brought. A total over the 28 days, divided by time,
would come out too low: somebody who comes back each day counts once in it, and a surge mostly runs
in a site's busy hours.

Notes that older passes wrote have no such number. The end of each pass, `older_traffic_source` in its
log, gives it to ten of them, with the text that goes with it, and changes nothing else in them. It
leaves out dismissed notes and notes that count goals, and a note from before the site had such hours
stays without.

The steps are never cut at the end of the day judged, since a visitor who came minutes before
midnight may take theirs after it. A pass counts them again while it judges one of the note's days,
which is up to the end of the day after the note's last. It writes the note when what it says of
them changes, when the note has no counts of them yet, and when the last visitor who had time to
take a step runs out of it. The last two matter where nobody takes a step: the note then says
nothing of them, and only its counts can be wrong. Cookieless ids count, as everywhere in the pass,
but a cookieless visitor gets a new id at midnight UTC, and a step after that isn't tied to their
visit.

The details (`TrafficSourceOutcome`) hold the counts, and the text adds, right after its first
sentence, since an app lists a note by its first characters: "12 of them (20%) took a next step
within a day, on top of the usual 5 in that time." A note of several days ends with "over those
days" instead. The usual number is rounded half up. When it rounds to 0 the text says "usually none
do in that time", which is so: with an average under a half, nobody did on most of those days.
Without one the sentence ends after "within a day", and so does "None of them took a next step within
a day." When no visitor of the project took one in the 28 days before either, the text adds nothing.
A click's text, which can describe one visitor, is read only to judge it: neither the details nor the
text keep it.

A pass writes a note minutes after its first visitors came, when most of their steps are still to
come. A visitor with no step who still has time to take one is pending (`pending_visitor_count`),
and while the note has any it says "6 of them (15%) have taken a next step so far, on top of the
usual 2 in that time." A visitor is pending for 22 hours, not 24: the last pass that judges a day
runs minutes before the next one ends, an hour sooner when clocks go forward, and a note it left open
would say "so far" for good. A step in the two hours after that still counts, so a later pass can
change a sentence that already reads as final.

**Goals.** These are pug's rules for a project that has set nothing up. One that picked goals
([goals.md](goals.md)) gets a count for each of them in place of the next steps, by everything above
but three things:

- a visitor must reach a goal after their first page view from the domain, never with it: a link that
  leads straight to a goal's page would otherwise score 100%;
- each goal has its own usual number and its own pending visitors, and a visitor counts for each one
  they reach;
- a goal has no count while pug can't tell whether such visitors reach it. Where people sign in on
  another site they come back under another id, which pug can tie to a profile but not to a cookieless
  visit, so "none of them" would be wrong however many did. Pug counts a goal once one of the note's
  visitors reached it, or once a visitor of the kind most of them are, cookieless or not, did in the
  28 days before.

The details (`GoalOutcome`) keep each goal's id, etag and name beside its counts. A goal that pug
can't count is there without them, and the text says nothing of it. While a pass still judges one of
the note's days, it counts again, usual numbers included, when the note covers more time, or when a
goal was added, changed or removed. Which kind most of the visitors are is settled then too: the few
whose events arrive later, for a time the note covers already, don't turn a clear majority. A note
whose days are over keeps the goals it was counted by.

Each goal gets a sentence, in the order they were added, where the next steps' would be: "Contact: 24
of them (10%) within a day, on top of the usual 6 in that time. Pricing: 9 of them (4%), on top of
the usual 3." Only the first says how long a visitor had, and only the first with a usual number says
over what time that is.

**Chart.** The details also hold the domain's visitors beside everyone else's in 12 columns
(`TrafficSourceChart`), for the email about the note ([alerts.md](alerts.md#a-traffic-source)). The last
column ends when the note's visitors were counted rather than on the hour, so that none is cut short. A
column is half an hour, or the shortest of one, two and four hours with which the surge fits in the last
ten, so that the first two show the time before it. One that began over 40 hours before gets columns of
four. A visitor counts once in each column, as the domain's when any of their page views in it came from
there. A pass counts the columns only for a note it is about to write: they are no reason to write one,
since everyone else's visitors come all day.

**Cost.** Every ClickHouse read is under a 2 GiB `max_memory_usage`, and all but the last ones are
of the 30-minute rollup. For each of the two days:

- for each zone, one read of the day's referrer rows of its projects, 5,000 of them at a time, since
  a read names each and ClickHouse takes 256 KiB of query text by default;
- for the projects with a candidate, their hostnames, and one Postgres read of their sources' live
  notes;
- for the candidates without a live note, their projects' first page views, with one more read for a
  project that has any from before its creation, and their history, at most 200 domains a read;
- for each surge with a place, at most 20 a project, two reads of the one domain's rows, the day's
  half hours and the span's visitors, and two reads of events, one for the landing page and one for
  the campaign, over the one project's page views that day;
- for each of those whose note doesn't run on into the day after, or that the day changed, one read
  of events for the next steps of the domain's visitors over the note's span, or for all of the
  project's goals at once, which takes a Postgres read of them first. When the note covers more time
  than at its last write, as a new one does, or has no usual number for one of them, also one read for
  the project's first page view, and one of events for the next steps or goals of its visitors over the
  28 days before the note and over each stretch in them. Such a read of events joins each visitor's
  first page view with the next step after it, and both sides with the project's profiles and aliases,
  which it holds in memory: a project with millions of profiles can run past the limit;
- for each note about to be written, one read of events for its chart, over the project's page views in
  its 12 columns, so in 48 hours at most.

Past the pass's 3 minutes, this source stops with one error, rather than fail on every read it has
left. The notes it wrote stay. It writes a day's new notes before it extends the live ones, which
would otherwise keep passes that are cut short from ever getting to a new one.

A read of next steps or goals that fails costs a note only its sentences and its counts of them, until
a later pass can read them. The pass reports the error. It leaves a note as it is when it has nothing
else new, or has counts of the same time, which it would lose. A read of its chart that fails costs it
the chart alone, until it is written again.

## Traffic gaps

A traffic gap note (`ORIGIN_TRAFFIC_GAP`, group key `project`) says that a project's visitors fell
far below usual for two days, which most often means its tracking stopped: "Visitors fell to 6 and 1
in two days from Mar 4, usually about 170 a day. Tracking may have stopped." Its emoji is a warning
sign (U+26A0), in the Data category. `pug cron alerts` emails the project's people about each new one
([alerts.md](alerts.md)).

**Blocks.** No zone: the blocks are 24 hours long and end on the last whole half hour, `end`, which
is now floored to the half hour. Block 0 is the latest 24 hours, block 1 the 24 hours before it, and
blocks 2 to 29 are the history. Only the note's text uses the project's zone, for its dates.

**The rule**, over every live project at once:

1. **Read:** each project's visitors in each block, of every kind of event, and its first and last
   half hours with events in the 31 blocks before `end`. A project with no rows there has no visitors
   in any block.
2. **History:** a block counts when it starts at or after both the project's first events and its
   creation, since a device with a wrong clock can date an event before the project existed. One
   before them is left out, not counted as zero. A project is judged once block 8 counts, nine days
   after both. Before that, a busy launch day can be most of its history, and its first quiet weekend
   has no week before to be compared with, so a project where nothing stopped would get a note. The
   price is that a project that stops in its first three days gets no note, and one that stops later
   in its first week gets it at nine days old. The usual day is the smaller of two medians, the upper
   middle value when the count is even: of blocks 2 to 8, the week before, and of every block from 2
   on that counts. A single surge day can't move a median, and the smaller one keeps the end of a
   surge of several days from looking like a stop.
3. **Gap:** the usual day is at least 20, and blocks 0 and 1 each hold at most a tenth of it. When
   tracking stops, almost no visitors are left. At a fifth, a project whose visitors only went back
   to normal after a launch or a campaign would get a note too, once its days fill most of the week
   before and half of the history, and so set the usual day. At a tenth, it still gets one if the
   surge brought ten times its normal visitors or more. The price is that a project whose visitors
   stay between a tenth and a fifth of usual, as when tracking breaks on most of its pages, gets no
   note.
   Each block must also hold at most a fifth of the same block a week before, block 7 or 8: a
   project whose weekends are a tenth of its weekdays would get a note every Monday otherwise. A
   block with no visitors is compared as if it had one, so a weekend with none isn't a fall from one
   with four or fewer. A real stop passes, since the week before was normal. On a site with no
   weekend visitors that stops late on a Friday, it passes early on Tuesday: only then did both
   blocks, a week before, hold five visitors or more.
4. **Older projects:** before a new note, one more read looks for events before those 31 blocks, back
   to the project's creation. A project that has any is judged again with all 28 history blocks
   counted, so that a week of visitors after months of silence doesn't end in a gap note.
5. **Many at once:** when several projects fall on the same day, the likelier cause is pug itself, as
   when ingestion was down and their events were lost. So no new note starts while at least 3
   projects, and at least half of those with a usual day of at least 20 at step 2, fell in block 0, or
   did in block 1. Block 0 shows a loss a day before the first note would be due, and block 1 still
   shows it while some projects are back and others aren't yet. A project fell in a block that holds
   at most a fifth of its usual day, and of the same block a week before. That is looser than step 3's
   tenth, because a loss that starts or ends within a block leaves some of its visitors. A project
   that step 4 rules out still counts: it had visitors all last week, and lost them when the others
   did. Live notes are still extended. The weekly email asks the same of each day of a week before
   it goes out ([alerts.md](alerts.md#a-week-in-which-pug-lost-events)).

**When notes are held back,** the source fails, and with it the job, on every pass that had one to
write. The error says "held back" and how many projects fell. Nothing in the pass is
broken: it asks someone to look for what pug lost. The failures end once the projects' visitors
return, and otherwise after about four days, when the quiet days have brought their usual days
under 20. The last one or two to get there can still get a note, since fewer than three are left to
compare. It is late but right if the projects did stop, as when a server's only three sites are
taken down together, and false if pug has lost more than five days. A project that stops during a
loss gets its note about a day after the others are back, and may get none if the loss lasted four
days or more. With the switch off, the pass only logs that it would hold them back. If a rebuild of
the rollup began during the pass, it only warns of that, as it does for a note.

This source's candidates are the projects with a usual day of at least 20 at step 2.

**The note.** A project's gap note is live when it ended no earlier than block 1's start, dismissed
or not. One Postgres read finds every project's live note, so a project with no rows left in the
blocks still has its note extended.

- A new note spans blocks 1 and 0.
- A live note is extended to `end` while blocks 0 and 1 each hold at most a fifth of the usual day
  stored on it, never a new usual day, which the gap itself drags down. A new note starts at a
  tenth, so a few more visitors a day don't end it. It is written only when its end moves.
- Once block 0 holds more, the note ends where it stands, a few hours into the recovery, and stays
  ended: it isn't extended once any 24 hours that ended after it did, on a half hour, held more than
  a fifth. Otherwise a note on a site with quiet Saturdays, whose tracking is fixed late on a
  Friday, could run on across the recovery. Each pass reads those hours again, so passes missed for
  under two days neither end a note nor hide a recovery.
- If visitors then stay away for another two days, the rule judges them afresh, with the first gap's
  days as history. After a gap of under four days, the second stop gets a note of its own. After one
  of five days or more and a recovery of two days or less, one like the first gets none: the first
  gap's days are most of the week before, so the usual day has fallen to theirs.
- A note grows to 90 times 24 hours at most. Its visitors are counted over its own span, so unlike a
  traffic source note's, its limit can fall within a day.
- A project that stays dead gets no second note while the pass runs: its note runs on, and by the
  time it stops, the project's medians are far under 20. If no pass writes for two days, with the
  job stopped or the switch off, the note is no longer live. A gap under five days old then gets a
  second note over its latest two days, if each holds at most a tenth of the usual day, and both
  notes are right about the days they cover. One of six days or more gets none, since its own days
  are most of the week before.
- With the switch off there is no stored note to extend, so each pass logs the gap as a new note, and
  only while the rule holds, for about the gap's first six days.

Extended past two blocks, the text gives the average of the visitors in each whole 24 hours of the
span, from its start, rounded half up: "Visitors far below usual from Mar 4 to 9, about 2 a day,
usually about 170. Tracking may have stopped." Someone who comes back each day counts each day, as in
the usual day. Below 1 it says "under 1 a day", and "no visitors" when the span had none.

Its details (`TrafficGapDetails`) hold the usual day, the visitors in each of the note's first two 24
hours, the visitors in each of blocks 13 to 0 that counts, when the last half hour with a visitor
starts, the visitors over the note's span, each counted once, and the average above. Extending the
note changes only those last two: the rest stays as counted when pug first wrote it, which the email
about the gap relies on. A note from before pug kept the days has neither them nor the last visitor,
and one from before pug kept the average doesn't have it.

**The version before it.** A new version of the website or app that leaves pug out is a likely cause
of a gap. So a new note names the last one that went out before visitors fell, while
`PUG_RELEASE_NOTES_ENABLED` is on: "Tracking may have stopped. A new version of app.example.com went
out on Mar 4 around 14:20." It is any of the versions that `pug cron releases` stores
([releases.md](releases.md)), those that get no note of their own included.

- **When visitors fell:** at the end of the last half hour with a visitor, if block 0 has none.
  Otherwise two hours into the note: its first day holds at most a tenth of a usual one, which is
  about what two hours bring.
- **Which version:** the last whose predecessor pug last saw before then, so that it can have gone out
  before. Pug may see it only at its next read, so up to half an hour after the fall counts. It counts
  for 24 hours.
- **What it says:** the version's own time, not how long before the fall it was. The last visitor is
  known to half an hour only, and the time helps to find the deploy.

`last_release` in the details keeps it, and extending the note doesn't change it. The version is an
extra: when pug can't read the versions, it writes the note without one, so that neither the note nor
the email about it waits.

**Late events.** An app that sends a day's events late lowers block 0 for a while. The two-day rule
keeps that from starting a note. A live note can still run on over a recovery whose events come late,
and it doesn't shrink once they do. When they all come more than a day late and visitors have stopped
again by then, the note goes on over the second stop too, which gets no note of its own. A pass
doesn't look for a recovery inside the note, because one late batch of events would then end the note
of a project that is still dead.

**Cost.** One Postgres read finds the live notes. Every ClickHouse read is of the 30-minute rollup's
`$__total__` rows, under a 2 GiB `max_memory_usage`:

- one read of the live projects' 31 blocks, 5,000 projects at a time;
- for each project that meets the rule and has no live note, one read of its history before the 31
  blocks;
- for each live note that blocks 0 and 1 would extend, one read of every 24 hours that ended after it
  did;
- for each note written, one read of its project's visitors over the span.

Past the pass's 3 minutes, this source stops with one error too, and the notes it wrote stay.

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
   of each day's last half hour with any, in one read. It counts the half hours that ended at
   least 65 minutes before the pass, and today is the day of the last one, so a day's last half
   hour is counted after the day, and the day is judged with it. The 65 minutes give the burst pass
   time to count a visitor in a note: one who came while a burst was too slow to extend its note
   joins it up to 60 minutes later, if more come by then, and that pass takes 3 at most.
2. **Bursts:** each day's count, here and in the reads below, leaves out the visitors of burst
   notes ([annotations.md](annotations.md)). A note tells how many visitors a burst brought, but not
   how many of them came on each side of a midnight, nor which of them another note counts too, as
   one does that came with two setups. So a day has two counts of people:
   - **the fewest:** its visitors less those of every burst that reaches it, each burst's whole;
   - **the most:** its visitors less only those who must have been a burst's. The days a burst
     reaches had, together, no more people than their visitors less the burst's, so none of them
     had more than that. With several bursts, the one that leaves the fewest counts.

   A day is judged by its fewest against the most of the days before it, so what the notes don't
   tell never makes a day the best. It can hide a best day: one that a burst reaches over a
   midnight, one after a day that had several bursts, or one that would join a note 28 days after a
   burst over a midnight.
3. **Candidates:** a project with no live note (below) whose today passes the best of those 28
   days, each by its fewest, by the rule in step 5. Only the candidates are read further back, in
   one read for the zone: their visitors on each of the 400 days before today.
4. **History:** a project needs at least 28 days with visitors among the 400, each by its most, or a
   new project's every day would be its best yet. Only days since the project was created count
   toward the 28, its creation day included: a wrong clock or an import dates events before the
   project existed. Its best day before today is the one of all 400 with the most visitors, the
   latest on a tie, as the chart shows the days before its creation too.
5. **Best day:** today has at least 20 visitors, and at least a tenth more than the best day
   before it, or it reaches a round number that day didn't. The floor and the tenth keep a small
   project's slow climb from a note every few days. A project that passes is read once more, for
   its best day before the 400, with any burst's visitors, which matters only when it had more
   visitors than the best of the 400. A round number it reached is then not today's to claim. If
   today drew more than it too, it is the best day before today that the note names. If not, the
   note says "Best day in over a year" and names the best of the 400. Older events that made no
   better day, such as a wrong clock's, change nothing.

This source's candidates are the projects that step 3 reads further back, and those of first AI
visits (below).

**What leaving bursts out misses.** It goes by the burst notes there are:

- A burst's note counts the visitors who were new when it came. When they come back on a later day,
  or open a page after a midnight that the burst ended before, that day counts them as people. So it
  does those of automated traffic too slow or too small for a note.
- A burst's note also counts the people who came meanwhile with the same browser setup, so they are
  left out with it.
- A dismissed burst note's visitors count, as whoever dismissed it says they were people.
- With `PUG_BURST_NOTES_ENABLED` off no new burst gets a note, and those noted before stay left out.

**The note.** A best day note spans its days, from the first's start to the end of the last's last
half hour with a visitor. It names the best of them: the last, which joined it as a best day, unless
an earlier one has passed it since.

- It is live, dismissed or not, while it reaches into yesterday or today, however little: one whose
  last day was the day before yesterday ended by yesterday's start, and today can't join it.
- Each pass counts a live note's days again, each by its fewest, back to 28 days before today, since
  an app that was offline sends its events days late. A day that now has more visitors than the
  note's best becomes its best, whichever of them it is. The note takes its last day's end again too.
- Today joins a live note when it is a best day by step 5, past the note's best day and past the
  most people that any of the 28 days before today can have had, the note's or not. The note then
  reads "Best days yet, May 14 to 15: 260 visitors on May 15, past 180 on Apr 2."; a round number one
  of its days reached and no earlier day did gets a sentence of its own: "No earlier day reached
  1,000."
- A note keeps the best day before it as stored when it started. One that says "in over a year" is
  the exception: once its best day passes the better day before the 400, it is the best yet, and
  names that day.
- It holds 90 days at most, so that a best day after them doesn't join it, and is written only when
  its best day's visitors or its end move, or when it must first say that a chart shows more (below).
  It keeps its best day's visitors when a later pass counts fewer, as one does while a burst's note
  has visitors too recent to count. So when a burst is noted only after a best day counted it, as
  after an outage of the burst pass, that count stays too high, and the next best day has to pass it.
- Its last day is told from its end, and its best is the day that holds the noon of the one it
  stores, since a project that changes its time zone has days that start at other times.
- A chart shows a burst's visitors. When it so shows more on one of the note's best days, or on a
  day before them, than the note's counts, the note says so: "Best day yet: 240 visitors on May 14,
  past 180 on Apr 2, not counting likely automated ones." Each pass looks at the 28 days before today
  again, since a burst can be noted late. The note goes on saying so once the burst's note is
  dismissed, as the best day before the note's stays as stored, without those visitors.

Its details (`BestDay`) hold the best day's visitors and start, the best day before the note's and
its start, the round number reached, the note's days, whether a day before the 400 had at least as
many visitors as the note's best, and whether a chart shows more because of a burst.

**Cost.** Every read is of the 30-minute rollup's `$__total__` rows, under a 2 GiB
`max_memory_usage`:

- for each zone, one read of its projects' 29 days, 5,000 projects at a time, and two of Postgres:
  of the live notes, and of the burst notes of the 400 days;
- for each zone with a candidate, one read of the candidates' 400 days, and, for those that pass,
  one of all their older rows;
- for each live note that says "in over a year", one read of its project's older rows.

The read of 400 days merges each half hour's visitors first, then puts each half hour in its day,
so it looks up a day once a half hour rather than once a row. The read of older rows has ClickHouse
find each half hour's day in the project's zone instead, since an event can be dated decades back:
the day of its last second, so that a day starts where it does in the other reads. A project whose
today passes its 28 days but not its 400 is read again on every pass that day.

The read of 400 days holds each half hour's visitors in memory, so a candidate with more than about
8,000 of them in most half hours of those days takes it past the cap. The read then fails, and while
that project is a candidate, none of those read with it gets a note. Live notes still grow, and the
pass exits non-zero.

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
   before the day, but for a wrong clock's (below).
4. **First:** it had none before the day at all, back to its first events, with the same exception,
   and it has at least 28 days with page views among the 400 before the day, counted from its
   creation. Only a page view tells where a visitor came from, so a project that sent just its
   server's events until lately may have had such visitors all along, unseen.

**The note** spans the day's first half hour with a visitor from an AI assistant to 30 minutes after
the last, or now if that is earlier, and grows while the day lasts. The next day's passes give it
the day's last visitors. Its details (`FirstAiVisit`) hold its visitors from AI assistants. It
names no assistant: on a day an assistant's domain brings 15 or more visitors, a traffic source
note names it.

**Cost.** For each zone and each of the two days, one read of the day's referrer and utm_source rows
of its projects, 5,000 of them at a time, and, when one of them has visitors from AI assistants, one
Postgres read of the first AI visit notes. For each zone with a candidate, a read of its 28 days of
those rows, and only for a candidate with none, one of every such row before the day and one of its
400 days. A project with such visitors every day stops at the 28 days.

Past the pass's 3 minutes, best days and first AI visits stop with one error between them, and the
notes they wrote stay. Both write new notes before they extend live ones, as traffic sources do:
best days for a zone, first AI visits for each of its two days. A best day needs that most, since a
day that has been judged to its end is never noted later.

## Page launches

A page launch note marks a new page that drew a crowd in its first week: "New page /blog/launch
drew 150 visitors on May 14, first viewed May 12." A page is a `$pathname` of page views that ingest
didn't tag as a bot's, and its visitors are counted once a day, cookieless ones included.

`/pricing` and `/pricing/` are one page here, though a chart by path shows both: a site can send
either or both, and can change from one to the other. The note shows the path as its views had it,
without the slash if any did. A page whose path changes in any other way is a new page.

**The rule**, for each zone in use, over the zone's projects, on yesterday and then on today:

1. **Busy:** a page that drew 15 or more visitors on the day. 15 is also the bar a client value
   passes before a note prints it.
2. **Screen:** a busy page with a view in the 28 days before the day, before the window's first
   day, is an old page, and drops out. The window is the day of the page's first view and the 6
   days after it, so its first day is 6 days before the day judged.
3. **At most 20:** of each project's pages left, the pass judges the 20 with the most visitors on the
   day, since every project's notes share its 3 minutes. The rest are skips, and one that has a note
   keeps it as it was. A path that holds `://` is a skip too, and takes none of the 20 places: a
   note can't print it. A page that step 5 rules out has taken one.
4. **Once:** a page gets one launch note, ever, found by its key: `page:` and a digest of its path
   without the trailing slash.
   A busy page with a note, dismissed or not, extends it while the note's first view is in the
   window, but not back to a day before the note's start. One with none is a candidate.
5. **New:** a candidate is noted when it has no view at all before the window's first day, but for a
   wrong clock's (below), and the project had page views on 14 or more days before the day of its
   first view, counted from the project's creation among the last 400. A page viewed in the first
   days pug counts pages was there before: a new project's, or those of one that sent just its
   server's events until it added web tracking.

**The note** spans the day's first half hour with a view of the page to 30 minutes after the last,
or now if that is earlier. Each later day of the window that draws 15 or more grows it to cover that
day, and becomes its peak day when it drew more than the peak, so a note can span a quieter day
between two busy ones. Its details (`PageLaunchDetails`) hold the path, cut to 100 characters, the
half hour of its first view, its visitors since then, and its peak day. A view that comes late, as
from an app that was offline, moves the first view back, and the note's start too when it is of the
note's first day. A busy day is judged until the next one ends, so views that come later than that
count only once another busy day grows the note. The text names the first view's day only when it
came before the peak day.

**Cost.** For each zone and each of the two days, one read of its projects' page rows over the day
and the 22 days before the window, 5,000 projects at a time. Then a Postgres read for each page
judged: one first viewed in the window, or one back after 22 days or more away. For candidates, a
read of their projects' every page row before the window, which is the costly one, and for those it
leaves, one of the window's and one of their projects' page view totals over 400 days. A page that
the full read rules out, such as one back after weeks away, is read again on every pass that day and
the next. A read names 20 pages at most, and more take more reads: a path can take 4 KiB, and
ClickHouse takes 256 KiB of query text by default. Past 1 GiB of pages a read goes on from disk, so
a site with very many of them slows its zone's read and doesn't fail it.

Past the pass's 3 minutes, this source stops with one error too, and the notes it wrote stay. It
writes each day's new notes first too.

## New content

A content launch note (`ORIGIN_CONTENT_LAUNCH`) does for apps what a page launch note does for
sites. It marks something new, such as a film or a product, that many of an app's visitors opened on
a day of its first week: "New content "Harbour Lights" drew 1,240 visitors on May 14, 31% of the
app's that day. Played something: 1,100 of them (89%) within a day. 3 other new ones drew 15
visitors or more." Its emoji is a sign that says NEW (U+1F195), in the Traffic category.

**Content** is what an app's events name with an id of their own: `content_id`, `product_id`,
`video_id`, `audio_id` or `item_id`, or the same spelled `contentId`, as pug's SDKs send the fields of
their typed events. Nobody sets anything up. Only an app's events count, those whose `$platform` is
android, fuchsia, ios, linux, macos or windows: a new product in a web shop has a page, which gets a
page launch note.

Any kind of event with the id opens the content, but for the kinds that only show it or tell of it:
`notification_received`, `notification_dismissed`, `product_list_viewed`, `recommendation_viewed`,
and any whose name has the word impression, shown, displayed, seen or visible. An app that sends the
id with every tile of a list, under a name like `card_view`, gets notes about what it showed. It
should leave the id out there.

An app can send one film as `content_id` and as `videoId`. A day goes by the one property that most
of its visitors sent, and content is known by its id alone, so it gets one note even when that is
another property the next day. The price is that a film 10452 and a product 10452 can't both get one.

**The rule**, for each zone in use, over the zone's projects whose events had such a property since
yesterday began, on yesterday and then on today:

1. **Busy:** content that 15 or more visitors opened on the day, and at least a quarter of the app's
   usual day: the upper median of its visitors on each of the 14 days before. An app with a large
   catalog can have dozens of new titles a day that draw 15.
2. **Whole:** an id that a note can't hold as the app sent it is a skip: one of more than 100
   characters, or with `://`, a control character or bytes that aren't UTF-8 in it. One of more than
   400 bytes isn't read at all.
3. **Once:** content gets one note, ever, found by its key: `content:` and a digest of its id. Busy
   content with a note, dismissed or not, extends it while its first opening is in the window: the
   day judged and the 6 days before it.
4. **New:** the rest is new when nobody opened it in the 90 days before the window, by the events that
   had arrived when the window began. The app must have sent ids in the property already on the same
   weekday three weeks before the day judged, or all its content would look new in the first weeks
   after it began to. 5 or more visitors must have opened content with one that day, and at least one
   in a hundred of a usual day's, by the events that arrived within a day of its end. So a few people
   who tried a version with ids for weeks before it came out don't count as the app.
5. **One a day:** the note goes to the new content that has the most visitors when a pass first finds
   any. A project gets one new note a day, and a dismissed one counts. The write checks that again
   under a lock, since a pass that lost the job's lock can run on beside the next one.

**The note** spans the half hours from the content's first opening that day to 30 minutes after the
last, or now if that is earlier. Each later day of the window that is busy grows it to cover that day,
and becomes its busiest when it drew more. Its details (`ContentLaunchDetails`) hold the property and
the id, when it was first opened, and the busiest day's visitors beside all of the app's and a usual
day's. They hold a name too: the one that most of that day's visitors sent in the property that goes
with the id's, such as `content_name` or `contentName`, if 15 or more sent that one. Without a name
the text gives the id, unless only a machine reads it: a UUID, or one with 12 or more letters and
digits in a row, both among them. Then it only says of what kind it is, as in "New content" or "A new
product", and the details show the id.

**Goals.** A project's goals ([goals.md](goals.md)) are counted for the busiest day's visitors, each
over the 24 hours from the first time they opened the content that day. Opening it can reach a goal
itself, since a notification can start a film at once. A day's last visitors have time until after the
next day's last pass, so passes go on judging the day until ten minutes after their time is up. There
is no usual number to set beside a count. A goal that none of them reached has no count and no
sentence, since pug can't tell whether it would have seen them reach it. While some still have time,
the text says "so far". A project without goals gets no sentence: pug's guess at a next step is made
for sites.

**The others.** Once the busiest day is over, one pass counts the others, with an id in the same
property, that were new too and drew 15 or more visitors that day, whether or not a note could hold
their ids. The note keeps that count.

**When a read fails**, the pass reports the error. A note is written without its goals or the count of
others when only their reads fail, and a later pass of the day adds them. One that has goals stays as
it is rather than lose them, on a busier day too: that day's numbers wait until its goals can be read.
New content whose first opening isn't found, as when that read comes to a replica that is minutes
behind, is a skip.

**Cost.** For each zone, one read of `property_keys_event_monthly`, which tells the projects with such
a property without reading an event, and one of the rollup for their apps' visitors on each of 17
days. Then, for each project and each day judged with enough visitors in its app, one read of that
day's events with their custom properties, on every pass. Content without a note takes one of the day
three weeks before, which stops once it has found enough visitors with an id. So an app that began to
send ids lately costs a day's read there and nothing more, on every pass. Any other app takes one of
the 90 days before the window, which stops once it has found every id: soon for regular content, and
in full for new content, whose note then ends it. A note takes one read of events on each pass for its
busiest day's goals, joined with the project's profiles as a traffic source's is, and one read of the
90 days for the others, once. With the switch off nothing is read but in the ten minutes after a day's
end, and the others never are.

Measured with four threads, a day's read took about half a second for a million events. The 90 days in
full are the dearest read, at 0.1 to 0.25 seconds for each million: 10 to 25 seconds for an app with a
million events a day. A day with something new takes it twice, for the note and, once the day is over,
for the others.

Past the pass's 3 minutes, this source stops with one error too, and the notes it wrote stay.

## Wrong clocks

One phone with a wrong clock can date a page view years back, and would make a page old, or a
visitor from an AI assistant no longer the first, forever. So page launches and first AI visits
ignore views dated before the project was created when they are all one visitor's. Two or more
visitors' are taken for an import's, whose pages and visits are real. A clock that dates a view
after the project's creation still hides a launch or a first visit: nothing tells that view from a
real one. One that dates a page's view within the 28 days of the screen hides its launch too, even
in a project created since.

New content goes by when an event arrived as well, since far more people open an app's content than a
site's new page, and some of their phones are days off. An event makes content old only if it had
arrived before the window began. Its first opening is the first that arrived within an hour of its own
date, or the earliest when none did, as in an app used offline.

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

1. **Read:** each project's cookieless visitors on each of the last 43 whole days, then all the
   visitors of the projects that had any, since the others have no shift. In this order, visitors
   who come in between the two reads can't make the cookieless ones outnumber them all.
2. **Shift:** two days in a row with 20 or more visitors each, and a cookieless share that is on
   both at least 30 percentage points above the share of the days before them, or on both at least
   30 below. One odd day makes none.
3. **Days before:** the 14 days before those two, with 50 or more visitors in all. Days before the
   project's first visitors, or before it was created, don't count. Nor do the days up to the first
   day of the shift before this one, so a change that lasts is one shift, and a change back is
   another, judged against the days between the two.
4. **Fresh:** a shift is noted when its second day is one of the last 7, so passes that failed for a
   few days still note it, on the right day. The read lets a pass look for shifts over 28 days,
   oldest first. One that is no longer fresh gets no note, but still ends the days before the next:
   with the source switched on 10 days after a change, the pass writes nothing, where one that
   looked back a week alone would name a later day.

This source's candidates are the fresh shifts that have no note yet.

**The note** spans the first of the two days. It is written once the second is over, one to three
days after the change: a change late in a day moves that day's share too little, and the next day is
then the first. A site with under 20 visitors a day on weekends that changes on a Friday can get a
note dated Monday. A shift's note is never written again, even when more visitors of its days come
in late, and a dismissed one counts as noted. When a note can't be written, the project's later shifts
wait for the next pass too: a pass looks only after the project's last note, so a later shift's note
would hide the one that failed.

**The version before it.** A new version can change the consent banner, so the note names the last one
that went out by the end of its day, as a traffic gap's does: "A new version of app.example.com went
out on Mar 9 around 14:20." It looks back to the start of the day before, since one that went out
late on that day first shows in the note's. It doesn't wait for a version that can't be read either.

Its details (`CookielessShiftDetails`) hold the visitors of the two days and of the days before
them, the cookieless ones among each, how many days before were counted, and that version.

**What it doesn't say.** Pug sees the share move, not why, so the text says what may have changed.
The other sources count cookieless visitors, so a change in how visitors are counted can look like
traffic to them: a site that sent nothing for visitors who hadn't consented, and starts to count
them as cookieless, gains visitors it had all along, and can get a best day or a traffic source note
for it. They aren't held back on such a day, since a shift is known only once its second day is
over.

**Cost.** For each zone, 5,000 projects at a time: two reads of `$__total__` rows over 43 days, each
under a 2 GiB `max_memory_usage`, and one Postgres read of the last cookieless shift notes. The
second read is of the projects with cookieless visitors alone. Where there are none, the source
stops after the first.

Past the pass's 3 minutes, this source stops with one error too, and the notes it wrote stay.

## New versions

A new version note (`ORIGIN_RELEASE`) marks when a new version of a project's website or app went out,
so that whoever sees a number move also sees what was shipped just before. `pug cron releases` notices
the versions ([releases.md](releases.md)), and this source decides which of them get a note. Its emoji
is a package (U+1F4E6), in the Release category.

| | Website | App |
|---|---|---|
| A note is about | the new versions of one day | one version, on each platform it reaches within 28 days of its first |
| Group key | `website:<hostname>:<date>` | `app:<version>` |
| Starts | when pug last saw the version before the day's first | when pug last looked and the version wasn't out on its first platform |
| Ends | when pug first saw the day's last | when pug first saw it out there |
| Text | "New version of app.example.com, seen at 14:20." or "7 new versions of app.example.com, 08:57 to 18:40." | "Version 2.4.0 on Android. 214 of 1,840 people had it in its first day." or "Version 2.4.0 on Android from Jul 3 and iOS from Jul 5." |

Days are the project's, from midnight to midnight: a version is seen at one instant, so they need no
whole rollup buckets.

**The rule**, for each project:

1. **Read:** the new versions of the last 31 days. Where an app's version reached a platform, or a
   third of the people there, today or yesterday, all of the project's versions are read, however old.
   Which platforms share a note depends on when the version reached the first of them, and a read that
   begins later would split them up in another way.
2. **A third of the people:** an app's version gets a note once a third of the people on one of the
   note's platforms had it in 24 hours, up to 28 days after it went out there. Test builds never get
   one, and neither does an app's first version after nothing but those
   ([releases.md](releases.md#the-versions-that-get-a-note)). The note names every platform the version
   is out on, and sits where it went out on the first. Step 4 doesn't count versions that get no note.
   A website's needs no third: everyone who opens a site gets its newest version.
3. **Fresh:** a note is judged when a version joined it, or got its third, today or yesterday.
4. **Not too often:** a note is left out when its website, or the app, had new versions on more than
   4 of the 28 days before the note's first. Where they go out that often, one more is no news. An
   app's version counts once, on the day of its first platform.

The candidates are the fresh notes, and those that step 4 leaves out are its skips.

A version without a note isn't lost: `explain_change` names it when it went out near the change
([findings.md](findings.md#new-versions-near-it)).

**A note grows** as versions join it, and an app's follows its counts, which the releases pass brings
up to date for a day. It is written again only when something in it changed, and a dismissed one stays
dismissed. When a version reaches another platform after the switch went on, its note still starts at
the first.

A website's day has one live note, and an app's version can have two, more than 28 days apart. So the
pass takes the one that ended within 27 days of when the note's first platform got the version, unless
it is nearer to the version's note before that. An operator can have put that one into the database, for
a version from before pug looked. Where it says another time, it stays as it is, and the version gets no
second one.

A person's note about a version never keeps pug's away. It can say anything, so pug's goes beside it, as
its other notes do.

A note never shrinks. Once a project changes its zone, its days hold other versions, and a day that
now holds fewer than its note keeps the note as it was. So a version can then be in two notes.

**What it doesn't say:** what is new in a version, and whether it moved anything.

**Cost.** One Postgres read of every project's new versions, one more of all the versions of those
projects whose app has one that is fresh, and one of the live note for each fresh note. It reads no
visitors, but waits for the rollup as the whole pass does.

Past the pass's 3 minutes, this source stops with one error too, and the notes it wrote stay. When only
the second read fails, the notes about those projects' apps wait for the next pass, and no others do.

## Switches

Each source has its own switch, off by default:

| Source | Switch |
|---|---|
| Traffic sources | `PUG_TRAFFIC_SOURCE_NOTES_ENABLED` |
| Traffic gaps | `PUG_TRAFFIC_GAP_NOTES_ENABLED` |
| Milestones | `PUG_MILESTONE_NOTES_ENABLED` |
| Page launches | `PUG_PAGE_LAUNCH_NOTES_ENABLED` |
| New content | `PUG_CONTENT_LAUNCH_NOTES_ENABLED` |
| Cookieless shifts | `PUG_COOKIELESS_SHIFT_NOTES_ENABLED` |
| New versions | `PUG_RELEASE_NOTES_ENABLED` |

Off, a source reads and judges as it would on, and logs each note it would write or extend, so its
notes can be checked against the logs before it goes on. Nothing is stored, so each pass that would
write a note logs it again: a traffic source's, a first AI visit's, a page launch's and a new
version's on the next day too, a best day's until about an hour into it, and a cookieless shift's for
a week.

New content is the exception. Without a note that ends it, every pass would read the same 90 days
again. So with its switch off only a day that has just ended is judged, in the first ten minutes after
its end, which takes two passes. They log the new content that drew the most visitors that day, while
a note goes to whichever passed the bar first. Content that leads on three days is logged after each
of them, where its note would have grown. For the rest of the day the source reads nothing, and its
line in the log counts nothing.

Best days leave out only the bursts that have a note, so milestones should go on once
`PUG_BURST_NOTES_ENABLED` is. New versions are only there with `PUG_RELEASE_READER_ENABLED` on for
`pug cron releases`.

## Cost

The pass itself reads one row of ClickHouse's `system.tables`, again before each note, and the live
projects from Postgres. Each source's section says what its own reads cost.
