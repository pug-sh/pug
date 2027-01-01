# Findings: "Why did this move?"

`shared.findings.v1.FindingsService/Explain` takes one event's chart and the
part of it that moved, or a note, and says what moved: the same window in up to 4
earlier weeks, and how much of the change each country, OS, page and so on
accounts for.
Scripts call it with a private API key, and assistants through the MCP tool
`explain_change`. The dashboard doesn't call it yet; it will, with a session.

It reports what the counts show and never a cause. Finding the cause from there
is the assistant's part, and the tool's text asks for it. Nothing is stored: each
call counts again, though for a minute ClickHouse's query cache can answer the
same count, so a repeat may not yet hold events that came since.

`SummarizeWeek` says [how a whole week went](#how-a-week-went) from the same counts.

- `internal/core/findings` decides what the counts mean: which weeks to compare
  with, whether the count is unusual, which value stands out, which notes are
  near, and what might explain it.
- `internal/core/insights/windows.go` does the counting.

It explains one event of a trends or segmentation chart, with the chart's own
filters and its bot and cookieless settings: how often it happened
(`AGGREGATION_TYPE_TOTAL`), or how many people did it
(`AGGREGATION_TYPE_UNIQUE_USERS`). It doesn't explain ratios, sessions, sums of
a property or funnels.

## The windows

A window of a minute to 35 days, and by the minute at most 6 hours and by the
hour 14 days, as a chart can, is compared with up to 4 earlier ones. Each is
the same local time a whole number of weeks before, the fewest that keep them
from overlapping: one week apart for a window of up to a week, and five for one
of 35 days.

- Weeks are counted in the project's time zone, so "Tuesday, 9 to 10" stays 9 to
  10 when the clocks change in between.
- A window that starts at midnight is set against ones that start with their day,
  also where the clocks skipped that midnight or showed it twice.
- A window that ends in an hour the clocks skipped that week keeps its length.
  A week the clocks changed in can still come out an hour short, since it ends
  where the newer window starts: no two overlap.
- A week the clocks went back in is an hour longer. By the minute or the hour,
  that can take it past the 6 hours or 14 days that Insights reads. Its evidence
  then takes two queries for events, added up, that meet on a half hour: meeting
  there keeps the rollup's reads the same as one query's. People can't be added,
  since someone can be in both parts. Theirs is one segmentation by the day,
  which takes the whole window and has no buckets to count anyone in twice.
- A window that isn't over is cut at now, and the earlier ones at the same local
  time. Half an hour against whole hours would always show a drop. The window
  still counts as its bar does, which on the 30-minute rollup reads to the end
  of the half hour now is in. So it can also hold events that a device's clock
  dated after now, where the earlier weeks stop at the cut. A window that ended
  under 2 minutes before reads the same way. A query of it once that end is
  further back stops at the end, so it can count a few fewer events though
  nothing new was stored.
- `filling` is true until 3 hours after the window's end, while phones that were
  offline can still send events for it.

## After a note

`annotation_id`, in place of `time_range`, asks what changed after a note. The
note decides the window, and the rest is as above:

- **A moment:** the 7 days after it, local ones, or the whole hours since it when
  fewer have passed. Before a day has passed there is no answer, since a few
  hours say little.
- **A range that is over:** the range itself, up to 35 days. One of under a
  minute counts as a moment.
- **A traffic source's surge:** the same days as after a moment, from the surge's
  end. The note tells of the surge, so what is left to ask is whether anyone
  stayed.
- **A new version:** the same days, from the moment pug saw it out. For a website
  that shipped several times that day it is the last of them, and for an app the
  first platform.

A surge must not end up in its own baseline, so its weeks are ones that were
over when it began. After a whole week those are the four right before it: a
whole week holds each weekday once, whichever it starts on. Until then they are
the same hours of earlier weeks, so that no Tuesday is set against a Sunday.

The other notes pug writes are refused. A burst, a gap and a cookieless shift say
that the counts around them can't be trusted, and a milestone or a new page is
above the weeks before it by definition.

The chart is counted by the day. Without a `spec` it is the one the note was
written on, all its series together. If there is none, or Explain can't count
it, it is the project's visitors as the Overview counts them: the people who saw
a page, or a screen where a project has more of those, cookieless ones included.

The answer names its windows, so an assistant can ask Insights about the same
ones for a figure Explain doesn't count, such as a bounce rate. When the note was
written on a chart like that, `note_spec` is that chart: `list_annotations`
doesn't say which one a note is on, so the assistant would know only of the
visitors. The dashboard asks `Compare` instead
([annotations.md](annotations.md#api)), which takes the same windows and any
chart of one figure.

## The numbers are the chart's

Each window goes through the router that serves the chart
([Rollup Fast Path](insights.md#rollup-fast-path)): the 30-minute rollup with its
partial buckets from `events`, the daily rollup, or `events` alone. So a
finding's count is the number on the bar, and integration tests compare the two
across time zones, settings and filters. The router reads an end a millisecond
before the 30-minute grid, such as the app's 23:59:59.999, as one on it; a week
that ends where a newer one starts stops there all the same, so no event counts
in both. It does so in the read of the values too, where the newer week is left
out of the baseline.

Explain makes two counts:

1. `CountWindows` counts the event, or its people, in each window, which decides
   the weeks to compare with.
2. `CountDimensions` then counts the window against those weeks by each of the 20
   properties the event rollups hold, and returns each one's values that moved
   most, its largest, and those furthest from moving as the whole did, by the
   factor the first count gives. Custom properties aren't among the 20.

`CountDimensions` reads each table once, and a conditional sum tells the
window's rows from the rest. An aggregation per window would keep each value up
to five times over: on three million distinct paths it took four times as long
and half as much memory again. People need one all the same (below).

`CountWindows` counts windows that only `events` can serve side by side in one
read, too. A read for each would look up the sessions of a filter by
[where they began](insights.md#filters-by-where-a-session-began-or-ended) once
for each window.

Each property's listed values and `other` add up to the event's count, since all
of them come from one read.

**People.** On a chart of unique users, a finding has `user_count` where it has
`event_count` on one of events. Every row of the rollups holds the state of a
`uniq` over its people beside its count. The states of a window's half hours and
of its partial buckets merge into one number, so someone in several of them
counts once. That changes three things:

- **Values don't add up.** Someone who saw two pages is in the count of both, so
  there is no `other`, and no `change_share`. One value still splits people into
  those who have it and the rest, so its own part of the change is a fact.
- **Each week counts its own people.** Someone who came in two of the weeks before
  is in both weeks' counts, so `CountDimensions` groups by window before it adds
  the weeks up.
- **A finding over several bars can have fewer people than its bars added up,**
  since someone who came on two days is in two bars and once in the finding. It is
  the span's segmentation total.

**One series of a breakdown.** A rollup row holds one property, so nothing in it
says how iOS splits by country. The total is still the bar's, from the
breakdown's own rows, and the other properties are read from `events`. The rollup
counts an event that was stored twice both times, and `events` counts it once
after a merge, so the difference lands in `other`.

**A known gap.** With the 30-minute rollup off, a chart that starts mid-day reads
`events`, while a finding about one of its whole days reads the daily rollup. The
two differ by the events stored twice.

### How much it may read

A count that no rollup serves may read 20 million events over all its windows
(`insights.MaxRawRows`). No rollup serves a chart with filters, the other
properties of a series, a chart in a zone off the half-hour grid, or most charts
on a server without the 30-minute rollup. The events that a filter by where
sessions began or ended reads to look them up count as well: those of the windows
once more, and of a day on either side of each.

Past the limit, Explain fails with `FINDING_TOO_LARGE`, and the message says what
would help: a shorter span, and removing the filters or the series if there are
any. The query sends `read_overflow_mode = 'throw'` with the limit, because under
a profile's `break` ClickHouse would return a smaller count and no error.

These are timings on a synthetic project with 500,000 events a day, 50,000 paths
and 10,000 cities, and on one whose 3 million paths are all distinct. Each window
is counted against 4 weeks.

| Window | Read from | `CountWindows` | `CountDimensions` | Memory |
|---|---|---|---|---|
| an hour | rollup | 23 to 55 ms | 34 to 105 ms | 24 MB |
| a day | rollup | 22 to 45 ms | 94 to 112 ms | 120 MB |
| a week | rollup | 21 to 44 ms | 250 to 298 ms | 179 MB |
| a week, 3 million distinct paths | rollup | 22 to 31 ms | 230 to 272 ms | 708 MB |
| a week, one country | `events` | 79 to 98 ms | 354 to 403 ms | 151 MB |
| a week, one series | rollup, then `events` | 23 to 27 ms | 866 to 945 ms | 261 MB |
| a week, every event | `events` | 71 to 90 ms | 2.3 to 2.6 s | 473 MB |

**People take about ten times as long as events,** because each value's people in
each half hour are a state to merge, not a number to add. The time follows the
rows of the rollup: how many values have visitors in each half hour, and not how
many events they send. These are medians of `CountDimensions` from the rollup,
both kinds timed in one run on 4 cores of a busy machine, so its events took up to
three times as long as in the table above.

| Project | Window | Events | People | Memory for people |
|---|---|---|---|---|
| the first one above | an hour | 57 ms | 0.8 s | 558 MB |
| | a day | 311 ms | 2.7 s | 620 MB |
| | a week | 916 ms | 9.3 s | 929 MB |
| one with a ninth of its rows | an hour | 30 ms | 0.3 s | 144 MB |
| | a day | 37 ms | 0.4 s | 191 MB |
| | a week | 70 ms | 1 s | 286 MB |

**The usual range** is one more `CountWindows`, which runs beside these. Its time
follows the number of windows it counts, 9 for a week, 28 for a day and 56 for an
hour: on three smaller projects about 0.1 s, 0.2 to 0.4 s and 0.3 to 0.6 s. Past the
limit it fails alone, and the finding goes by the
[weeks before](#whether-it-is-unusual-at-all) instead.

## Which weeks count

The answer lists every earlier window with its count, and says why one is left
out. With none left there is no baseline, so the change is the whole count, and
`change_ratio`, `usual` and `lead` are unset.

**`EXCLUSION_NO_DATA_YET`.** A week from before an event existed would count as 0
and pull the baseline down. Finding an event's first day is the hard part. The
earliest stored day won't do: nothing caps `occur_time`, so one phone with an old
clock makes a new event look years old. A part of all the events won't do either,
since one spike would hide the weeks before it.

So the first day is the earliest one, from 28 days before the oldest week, with
at least one event and at least 1% of the fourth-busiest of the last 14 days
before the window. Growth of 3 times a week, a weekly send and a spike of up to
three days all keep their weeks. A first day is nearly always a partial one, so
only weeks that start after it count.

**`EXCLUSION_NOTE`.** An incident note, or one pug wrote of a burst, a traffic
source or a gap, that covers at least a tenth of a week's window leaves it out, with
the note's `annotation_id`. A milestone, a page launch or a content launch note never does: a project
that grows has one in most weeks, and would lose its baseline to them. Nor does a
cookieless shift's: a shift lasts, so the weeks either side of its note differ as
much as the note's own. Nor does a new version's, which says nothing about the
traffic. A point covers nothing, and an ongoing note covers
everything after its start. The rule
runs after the one above, so a week from before the first day stays
`EXCLUSION_NO_DATA_YET`, with no `annotation_id`, even where a note covers it.
It runs before the next one, so a week a note left out doesn't count towards its
four.

**`EXCLUSION_UNUSUAL`.** A week with an outage or a campaign in it makes a poor
baseline. With four usable weeks, one is left out when its count is under half or
over double what the four weeks' own trend puts there and the other three have at
least 100 events at their median. At most one goes.

- Comparing it with the other weeks' spread fails because three weeks often lie
  close together by chance. In simulations with 5 to 30% noise, a rule of three
  deviations dropped a normal week in three findings out of four.
- Comparing it with their median fails on growth: at 1.5 times a week, it dropped
  a normal week in 87 to 100% of findings.
- Against the trend, with 5 to 15% noise and up to 3 times a week of growth, it
  drops a normal week in under 0.1% of findings and catches 89 to 99% of weeks
  cut to a tenth or quadrupled. At 30% noise it drops a normal week in more than
  one finding in ten.

## Whether it is unusual at all

`usual` is true when the count is from `usual_low` to `usual_high`. A client
should say it first, since there may be nothing to explain.

**An hour, a day or a week of a chart** goes by the range that the chart draws
there with `include_usual_range`
([Usual Range of a Chart](insights.md#usual-range-of-a-chart)), switched on or not.
So a number inside its band is called unusual only where pug noted that visitors fell,
here or beside a note (`Compare`).
It has to be one whole bucket that is over. `UsualOfWindow` counts the 28 days or 9
weeks before it, and for an hour the same hour of those days too, beside the finding's
other counts and the way they are counted. Of sessions, which only `Compare` asks about,
it reads those days as the chart itself does.

That range and `baseline` look at different days, so a count can be under its range
and over its baseline, or the other way round. A client should say "fewer" or "more"
by the range, and "fewer" for a count that lies within it and isn't `usual`, since pug
noted a fall there. [`hypotheses`](#what-might-explain-it) are empty where the range
and the baseline disagree.

**Any other window**, such as six hours or a week from Thursday to Wednesday, goes by
the range of the weeks that count, widened at each end by a factor of 1.2 or by twice the
square root, whichever is more. So does a bucket with too little before it, or with
more before it than a count [may read](#how-much-it-may-read).

`SummarizeWeek` always goes by that range too, though its week is one of a chart's. Its
usual number leaves out [visitors who look automated](#visitors-who-look-automated), and
the chart's has them in. So the two can say something else about one week, as they did
about one ordinary week in ten in a simulation. `Count`, which it calls, doesn't read the
chart's range at all.

- The range alone would call two ordinary days in five unusual, because the day
  asked about is as likely as each of the four before it to be the highest, or
  the lowest.
- The factor covers large counts and the square root small ones, where chance
  alone moves 10 events by about 3.
- At 5 to 15% noise and from 100 events up, it calls at most 8% of ordinary days
  unusual, and catches 84 to 100% of halvings and 94 to 100% of doublings. At 15%
  noise it catches a 30% drop about half the time.
- Below 100 events it leans towards `usual`, and at 10 it misses most halvings.
  At 30% noise it calls more than one ordinary day in ten unusual.

**Where pug noted a fall**, fewer visitors aren't usual, whatever the range. The note
([Traffic gaps](notes-pass.md#traffic-gaps)) judges two days together, so it sees a
fall that one day alone can hide in its range. It has to cover at least half of the
window, which has to be a day or longer, since an hour at night with nobody can be as
usual, and it is about the project's visitors, so any other chart keeps its range.
Pug's other notes change nothing: a new page can do well on an ordinary day.

## What stands out

Properties are ordered by how far their values are from moving as the whole did,
in events or people: a value's count, less the event's count times the value's
part of the baseline. Say the event fell from 5,000 to 4,000, and iOS from 2,400
to 1,600. Moving as the whole did, iOS would have 1,920, so it is 320 off. The
event's counts there are the first count's, which picked the values, so an event
that came in between the two counts is in the totals alone.

A share of the change can't rank them. It means nothing when the whole barely
moved, or when values moved against each other, and a hostname that every event
has would always come first with all of it.

`$browserVersion`, `$osVersion` and `$screenSize` come after the other properties
and never lead. An update moves nearly everyone from one version to the next, so
one of them is often furthest off, and it says little about what happened.

`lead` is the value furthest off, from all three lists: one that stayed flat
while the rest doubled moved least and may be small, so only the third holds it.
Its `controls` are the property's other large values, each at least 5% of the
baseline. When they stayed near their baseline, they didn't share the change:
evidence that it is the lead's alone, not proof, since the property's smaller
values can share it. `lead` is unset when nothing is half an event off.

## Notes near it

`nearby` lists the project's notes that start up to 24 hours before the window
or overlap it, at most 20, the nearest to its start first. When more are near,
people's notes are kept before pug's, which can be 20 a day from traffic sources
alone. Each has its emoji, first line as its title (at most 100 characters),
category, times, and how long before the window it starts, unset when it starts
inside. A note pug wrote shows only
that, never what the pass saw, since API keys and assistants read findings too. Its
text is what the pass saw, so its title is fixed by origin: "Likely automated
traffic" for a burst, "Traffic from one source" for a traffic source, "Visitors
far below usual" for a gap, "A milestone" for a milestone, "A new page drew many
visitors" for a page launch, "New content drew many visitors" for new content in an
app, "Cookieless share shifted" for a cookieless shift, and "A new version went out"
for a new version of a website or an app.
Explain reads the notes from the oldest baseline window on, for the rule above, in
one paged read beside the counts.

A note can't say when a change began inside the window, so nothing says "began 40
minutes after": only how far each note is from the window's start.

## New versions near it

`releases` lists the new versions of the project's websites and apps
([releases.md](releases.md)) that pug first saw from 24 hours before the window to
its end, at most 20, the nearest to its start first. Each has its website's
hostname, or its app's platform and version, and the two times it went out
between. `annotation_id` is the note pug wrote about it, which `nearby` can list
too. Some have none: an app's test builds, any other of its versions until a third of
the people on one platform have it, and the versions of a website or an app that gets
new ones often ([notes-pass.md](notes-pass.md#new-versions)). Those can cause a change
as well, so an assistant is told of them here.

A version whose note someone deleted isn't listed, since they don't want to see it.
An app's note names each platform that got the version, so deleting it leaves out
those platforms alone. A website's note has the version in its span. Its key says a
day in the zone the project had when pug wrote it, which can have changed, so
Explain asks for the keys of the version's UTC date and of the days before and
after. After such a change a version can be in two notes, and then one that is still
on the charts counts.

Explain reads the versions once the counts are in, and then their notes: two small
Postgres reads. When one of them fails, so does the call, since an answer without
the versions would read as if there were none. A server with
`PUG_RELEASE_NOTES_ENABLED` off, the default, names none. `SummarizeWeek` doesn't
read them.

## What might explain it

`hypotheses` holds up to three sentences, one for each of the nearest release,
campaign, incident or experiment notes, built from fixed templates over the
finding's own numbers. They read every note near the window, not only the 20
`nearby` shows, so each names its note and when it started. Traffic, data and audience notes describe a change rather
than cause one, and other notes say too little. There are none when `usual` is
true or unset, or when the count is on one side of its usual range and on the other
side of its baseline, which is neither a drop nor a rise.

- When the lead's value moved the way the whole did, with from half to all of
  the change and at least 0.2 more of it than of the baseline: "iOS 2.4.0
  (started 40 minutes before this window) may explain the drop: iOS accounts for
  190 of the 240 fewer checkout_completed events, and Android stayed near its
  baseline." A note inside the window says "started in this window". The last part names the largest
  control that moved at most 10% of its baseline, and is left out when none did.
  The 0.2 keeps out a value that simply has most of the events.
- Otherwise, for a note that starts before the window: "Winter sale may explain
  the drop: it started 3 hours before this window." A note inside the window,
  with nothing in the numbers to tie it to, gets none.

New versions go out instead of starting, and only about then: their note starts
at pug's last read before the first of them. "A new version may explain the drop:
it went out about 40 minutes before this window." or "New versions (the first
went out about 11 hours before this window) may explain the drop: ...".

A new version without a note gets no sentence either.

Counts are whole events, or users on a chart of them, an empty value reads "not
set", and a note without an emoji starts with its title. Each sentence says "may
explain": it is a guess that fits the numbers, which the proto comment tells
assistants to check.

## How a week went

`SummarizeWeek`, which assistants call as `summarize_week`, sums up a week from
Monday to Sunday in the project's time zone: the last whole one, or the one that
holds `date`. It refuses one that isn't over.

`internal/core/weeksummary` asks the services behind the charts, the notes and
the Tracking health page, so whoever looks further finds the same numbers:

- **Visitors** are Explain's finding about the project's visitors over the week,
  with each day's count beside it, and how many of them look automated. Those of the
  weeks before are taken out of the usual number, which Explain's has in it (below).
- **Goals** are the same finding about the people who reached each one. It leaves
  out the read of which values moved, which takes longest and which a goal doesn't
  show. A goal whose event has too many rows to read has no count, and can't make
  the week stand out.
- **Stopped events** are tracking health's: those that counted as stopped when the
  week ended and not yet when it began, at most 20. An event that few people send
  has to be silent for longer to count, so it can have been last sent before the
  week. One that had stopped before, came back and stopped again counts too, since
  that stop is the week's. One that people sent again within two days after the
  week doesn't, since it only took a break. Each names the new version that went
  out last before it ([releases.md](releases.md#the-version-before-a-fall)).
- **Notes** are the ones on the project's charts. A source's counts all of its
  surge, which can go over the week's edge, so `worked_sources` has how many
  visitors each sent in this week, counted as the note counts them. New content's
  counts the app's visitors on one day. Where the week's number is a website's, they
  aren't a part of it.

### What makes a week stand out

`quiet` is false when one of these is true:

- Visitors, or the people who reached a goal, are outside their usual range.
- Fewer visitors than usual are left without those who look automated (below).
- An event stopped while people kept visiting.
- A source stood out: its surge lies whole in the week, or the week's part of it is
  big enough for the surge email, at least a fifth of the project's usual day
  ([alerts.md](alerts.md#which-surges)). A smaller part is told last.
- Pug wrote a note that week about a new page, new content in an app, a milestone or
  a fall.

Of the week's best days only the best is told, and only when the chart agrees: when
it had no more visitors than the week, and at most twice as many as the chart shows
on that day. A best day counts everyone who sent an event, such as a server's, and
the chart those who saw a page. So none is told where nobody saw one in the week.

An incident that a person wrote down is in `went_wrong`, but it is no news to the
team, so it doesn't count. Notes about a burst or a cookieless shift are left out:
they say that a count can't be trusted, not how the week went. So are notes about
a new version, which is only what someone did.

A usual number needs two earlier weeks that count, and `usual` also needs 50
visitors who don't look automated, in the week or in one of those. With fewer, a few
people more or less would make a week stand out.

### Visitors who look automated

A burst note says that a crowd of new visitors looked automated
([annotations.md](annotations.md)). The charts count them, so `visitor_count` does
too, and `automated_visitor_count` says how many they are. It leaves out a burst that
goes over the week's edge, since the note doesn't say how many came on each side. An
app's screen views have no bursts.

- **The usual number of visitors never has them in**, or an ordinary week after some
  would look bad. An earlier week in which pug can't tell how many there were doesn't
  count, such as one whose edge a burst goes over. For a goal about page views that is
  one with any burst, since nobody knows how many of them reached it. A burst makes no
  difference to any other goal, since its note only says that they saw pages.
- **The usual day is left out** when a burst of one of those weeks went over a
  midnight. The chart counts a visitor on each day they came, and the burst's note
  counts them once, so pug can't tell how many to take off. The weekly email's chart
  then has no line for a usual day.
- **`usual` is set only when this week's make no difference**: when the count is on
  the same side of its usual range without them. A burst over the week's edge counts
  in full here, where it can only leave `usual` unset.
- **A fall that they hide still makes the week stand out.** Where they are why `usual`
  is unset, `fewer_without_automated` says that those who are left were fewer than
  usual. A burst over the week's edge isn't taken off here, so fewer is certain.
- **A source is left out** when at least half as many visitors as it sent in the
  week came with a referrer in the bursts of the same time, the surge email's rule.
- **A new page is left out** by the same rule, against everyone in the bursts while
  its note ran. The note stays on the chart. What else moved doesn't name the page
  either, in that week or the four after, when its usual number would be theirs.
- **What else moved** names a value only when it is on the same side of its usual
  range without as many visitors as came in the week's bursts, and beside a usual
  number without as many as came in an average earlier week's. For a source, only
  those who came with a referrer matter. A note doesn't say what they saw or where
  they came from, so a real move beside a large burst goes untold. The usual number
  shown is Explain's.

### Which week a note belongs to

| Note | Its week |
|---|---|
| A source, a fall or an incident | every one that holds a part of it |
| A new page, new content or a best day | the one with its busiest day |
| The first visitors from AI assistants | the one they came in |

So a fall that lasts is in `went_wrong` each week. It makes only one of them stand
out: the one that holds the 48th hour after its start, when pug can first write
its note.

### What else moved

`changes` names at most one source, one page and one country, each the furthest
from its usual number of those outside their usual range. That range is drawn
around the mean of the earlier weeks, since a finding doesn't count a value week
by week. Each is looked for among the 50 values of its property that moved
furthest: Explain lists only 5, and a few large countries can fill those in an
ordinary week. A value isn't named when:

- fewer than 15 visitors share it, in the week and usually, so that a summary
  never tells of one person. `steady_values` leaves those out too;
- a note in `worked` already names it, for a page with or without a last slash;
- it isn't a name. An empty one says only that the property wasn't sent. Anyone can
  send any other, so each is cleaned as the notes clean theirs
  (`notes.CleanValue`), which leaves nothing of one with `://` in it, and a source
  has to be a domain.

## What counts can't tell

- An event that began in the last three days, after even one stray event in the
  eight weeks before, looks like a spike on a quiet event. It is compared with
  weeks of 0.
- Four or more days at over 100 times the usual read as a launch, so a spike that
  long loses the weeks before it.
- `newest_event_time` says how current the data is. Events dated after now are
  ignored, so that one fast clock doesn't make a silent project look live.
