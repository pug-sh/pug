# Chart annotations

Status: built.

A note pinned to a moment on a project's charts, saying why the line moved. People write notes,
and pug writes one by itself when it finds an automated burst: many fresh browsers with one
identical setup arriving at once. The notes pug writes about a project's own traffic, such as a
referrer that brought far more visitors than usual, come from another pass: see
[notes-pass.md](notes-pass.md).

## Why

A chart shows that something changed, not why. A spike from a launch, an email or an outage is
explained by something only a person knows, and weeks later, when someone looks at the chart,
nobody remembers it. A note on the chart keeps the reason where the question comes up.

Some spikes are not people at all. A burst of automated browsers can look like this: hundreds of
fresh browsers sharing one exact setup, each opening a page or two within a minute or two, with
no referrer. It counts as visitors, and on a small site it can carry a whole period's change.
Bot tagging at ingest misses such a burst when each event looks ordinary on its own: a common
browser, a network real users share, a normal screen. The burst only shows across events. Pug
can find it in the stored data and say so on the chart. That answers "why did this jump?" in
exactly the case where the owner has nothing to remember.

## Goals

- A member can add, edit and delete a note at a point in time. Everyone with access to the
  project sees it on every time-series chart of the project: the Overview chart, dashboard tiles
  and the Insights page.
- Pug adds a note for each automated burst it finds in web traffic, within a pass (about 5
  minutes) of the burst.
- One burst gets one note, however many passes see it. A dismissed note stays dismissed.

## Non-goals

- Taking a burst out of the numbers. A note explains the jump; it doesn't correct it. Tagging
  burst events as bots at ingest is the follow-up (approach B below).
- Explaining ordinary spikes by comparing a day's sources, pages and devices with a normal day.
  That can write into the same notes later.
- Notes from a private key. A note shows who wrote it, and a key is nobody (see
  [Over MCP](#over-mcp)).
- Notes on public dashboard links.
- Bursts in app traffic (screen views). Detection covers web page views only, as bot tagging
  does.
- Range notes in the app. The table stores an end time, which burst notes need, but the app
  creates and draws every note as a point.
- Notifications.

## Anti-goals

- A wrong burst note costs little but a dismissal. Until then, best day notes leave its visitors
  out, and one already written goes on naming the best day before it without them
  ([notes-pass.md](notes-pass.md)). Detection never changes or hides events.
- Detection adds no work to ingestion.
- No note text or burst detail reaches a public dashboard link.
- Burst notes hold no personal data: counts and the shared setup, never visitor ids. A client can
  send any string as a setup field, so a note stores a field only when it has the shape of device
  metadata (see the note's text below).

## Approaches considered

### Where notes live

1. **Project notes pinned to a time, drawn on every time-series chart of the project.** Chosen.
   One note answers the question wherever the spike shows. The cost is that a note also shows
   on charts it doesn't concern.
2. **Notes on one chart** (a dashboard tile or an insight). Rejected. The Overview chart is built
   in the browser and stored nowhere, so it has nothing to attach a note to, and a spike visible
   on five charts would need five notes.
3. **A panel that explains a clicked spike** by comparing it with a normal day. Deferred, not
   rejected. It finds causes visible in the events (a referrer, a page, a device) and could save
   what it finds as a note, so it needs notes first.
4. **Notes stored as events.** Rejected. They would count toward usage, retention would delete
   them, and removing one is a ClickHouse delete.

### Where bursts are detected

- **A. A scheduled pass over recent events that writes notes.** Chosen. It costs ingestion
  nothing, a false alarm costs a dismissal, and it can read the stored history it needs to judge
  a setup.
- **B. Detection at ingest that tags burst events as bots**, so default reads drop them.
  Deferred. It corrects the numbers, but it puts per-event counting on the hot path, the events
  that arrive before the rule trips still count, and a threshold set wrong silently removes real
  visitors. Its advantage is the visitor's network, which ingest sees and ClickHouse never
  stores. The notes from A show whether the rule is safe enough for B.

### How a burst is judged

- **An absolute rule** (at least N new visitors on one setup in the window) needs no history. It
  fails on a large site, where the most common exact setup (one browser version, one OS version,
  one screen size, one time zone) brings that many new visitors in any half hour.
- **Relative to the setup's own history alone** (far above the setup's usual) fails on a big
  launch. A crowd of real people raises every common setup at once, so the most common ones pass
  any threshold set against their own quiet weeks.
- **Relative to the setup's history, and concentrated.** Chosen. The setup's rise must also carry
  most of the project's jump. A crowd spreads over hundreds of setups, while a burst of identical
  browsers lifts one. The history is read only for setups that already cross the absolute
  minimum, and on most projects those are rare.

## Design

### Data

A Postgres migration (036) creates `annotations`:

| Column | Type | Holds |
|---|---|---|
| `id` | `char(20)` primary key | an xid, like the other tables |
| `project_id` | `char(20)` not null, references `projects(id)` on delete cascade | |
| `start_time` | `timestamptz` not null | the point a person picked, or a burst's first event |
| `end_time` | `timestamptz` | a burst's last event, or the end of any other range; null on a point and on an ongoing note |
| `text` | `text` not null | 1 to 500 characters |
| `origin` | `varchar(30)` not null | the proto enum name: `ORIGIN_PERSON`, `ORIGIN_BURST`, `ORIGIN_TRAFFIC_SOURCE`, `ORIGIN_TRAFFIC_GAP`, `ORIGIN_MILESTONE`, `ORIGIN_PAGE_LAUNCH`, `ORIGIN_COOKIELESS_SHIFT`, `ORIGIN_RELEASE` or `ORIGIN_CONTENT_LAUNCH` |
| `author_id` | `char(20)`, references `customers(id)` on delete set null | who wrote a person's note |
| `burst` | `jsonb` | a burst note's details: protojson of `BurstDetails` |
| `setup_key` | `text` | a burst note's setup digest, which later passes match on |
| `new_since_time` | `timestamptz` | the start of the window that found a burst: a visitor first seen before it isn't one of the burst's new visitors |
| `delete_time` | `timestamptz` | when someone dismissed a note pug wrote (a soft delete, AIP-164) |
| `create_time`, `update_time` | `timestamptz` not null | `update_time` through the `moddatetime` trigger |
| `emoji` | `text` not null default `''` | one emoji the dashboard draws as Twemoji; `''` for the category's default |
| `category` | `varchar(40)` not null default `'CATEGORY_UNSPECIFIED'` | the proto enum name of `common.annotations.v1.Category`; every burst note is `CATEGORY_TRAFFIC` |
| `uri` | `text` not null default `''` | a link the note is about; `''` for none |
| `ongoing` | `boolean` not null default false | a person's range that hasn't ended: it has no `end_time` yet |
| `span` | `tstzrange`, generated and stored | what `List` overlaps its window with |
| `chart_query` | `jsonb` | the query of the chart a person wrote the note on: protojson of `shared.insights.v1.InsightQuerySpec`; null for none |
| `version` | `bigint` not null default 0 | how many times the note was written, which its etag is |
| `details` | `jsonb` | the details of a note of any origin `pug cron notes` writes: protojson of `TrafficSourceDetails`, `TrafficGapDetails`, `MilestoneDetails`, `PageLaunchDetails`, `CookielessShiftDetails`, `ReleaseDetails` or `ContentLaunchDetails` |
| `group_key` | `text` | what one source's notes have in common: `referrer:<domain>` for a traffic source, `project` for a gap or a cookieless shift, `best-day` or `first-ai` for a milestone, `page:` and a digest of the path without its trailing slash for a page launch, `content:` and a digest of the id for new content, `website:<hostname>:<date>` for a website's new versions of one day and `app:<version>` for an app's new version |
| `client_host` | `text` not null default `''` | the host of the app that added a person's note over MCP; `''` on every other note |
| `uri_set_by_client` | `boolean` not null default false | an app connected over MCP chose `uri` |

Migration 037 adds `emoji`, `category` and `uri`, and files burst notes written
before it in Traffic, with U+1F916 (a robot face), as the burst pass now writes them.

Migration 038 adds `ongoing` and `span`, and lets a person's note be a
range. A note's `span` is:
- `[start, start]` on a point, since `[start, start)` is empty and overlaps nothing;
- `[start, end)` on a person's range and on a note `pug cron notes` writes, end exclusive;
- `[start, end]` on a burst note, both ends being visitors' arrivals;
- `[start,)` on an ongoing note, with no upper bound, so every window after its start finds it.

Migration 039 adds `chart_query`. It is read as `burst` is, dropping
the fields and enum values the server doesn't know, so a server rolled back past a newer one
still lists the notes written on the newer one's charts.

Migration 039 also adds `version`, which the trigger `annotations_bump_version` raises by one on
every update, whatever the query sets: a person's `Update`, the burst pass's extension, a
dismissal, and a write from a server that predates the column, during a rolling upgrade. A
note's etag is its version. A
counter, not `update_time`: `moddatetime` stamps the transaction's start time, so two writes in
one transaction would leave one `update_time`, and an etag read from it wouldn't change on
every write.

Migration 041 adds two origins pug writes, `ORIGIN_TRAFFIC_SOURCE` and `ORIGIN_TRAFFIC_GAP`, with
`details` and `group_key`. `details` is read as `burst` is, dropping the fields a newer pass
writes. From 041's release on, a server rolled back past one that knows more origins leaves that
one's notes out of `List`, with a warning, and finds none of them by id, so the rest of the
project's notes still show. A server from before 041 leaves nothing out: its `List` fails on a
page that holds a note of an origin it doesn't know, and so does `Explain` when its window holds
one. So a pass that writes the new origins is switched on only once no server will be rolled back
past 041's release. Rolling back past it goes in this order:

1. Switch off the passes that write the new origins and wait for a running one to end, then take
   every server and job running 041's code, or a later one, out of service. 041's down drops
   `details` and `group_key`, which their annotation queries read, so their `List` and `Explain`
   would fail for every project, whatever origins its notes have. An older server can serve
   meanwhile only while no note of the new origins is left, since its `List` fails on a page
   that holds one.
2. Run 041's down, which deletes the new origins' notes:
   `pug postgres migrate --direction down --num N`, with N counting 041 and every migration after
   it. Without `--num` it rolls back every migration.
3. Check that `annotations` has no `details` or `group_key` column before sending traffic to the
   older servers.

Migration 042 adds two more on the same terms, `ORIGIN_MILESTONE` and `ORIGIN_PAGE_LAUNCH`, each
with `details` and `group_key`. A server rolled back past 042, but not past 041's release, leaves
their notes out as above. 042's down deletes them, the dismissed ones too, so once 042 is up again
a pass can write a note someone had dismissed. Each of 042's checks lists every origin it covers, so
a migration that adds another origin lists these as well.

Migration 043 adds one more on the same terms, `ORIGIN_COOKIELESS_SHIFT`: a server rolled back past
043, but not past 041's release, leaves its notes out, and 043's down deletes them.

Migration 045 adds `client_host` and `uri_set_by_client`, and `full_access` on `mcp_grants`. Its down
keeps every note, and forgets which app added it and whether an app chose its link.

Migration 050 adds one more origin on 043's terms, `ORIGIN_RELEASE`, and migration 051 another,
`ORIGIN_CONTENT_LAUNCH`.

Check constraints:
- `origin` is one of the names above.
- A burst note has `burst`, `setup_key`, `new_since_time` and an `end_time`, and no other note
  has `burst`, `setup_key` or `new_since_time`.
- `annotations_details_kind` and `annotations_group_key_kind`: a note `pug cron notes` writes has
  `details` and a `group_key`, and no other note has either. It has an `end_time` too, which the
  pass moves on while the episode lasts.
- `annotations_span_length`: a burst note's `end_time` is 0 to 24 hours after its `start_time`,
  which the pass's recount depends on, and any other note's is at least 1 minute after it.
- A person's range someone types, both ends at once or either end moved, runs at most 400 days,
  so a typo can't paint a whole chart. Ending an ongoing note is exempt, however long it ran, and
  so is a write that leaves both ends as they were, such as an edit of the text. A check can't
  see the stored row, so the trigger `annotations_cap_typed_range` holds this rule, and its
  violation names `annotations_span_length`, which the service maps as it does the check's. It
  applies to every origin but bursts, so it caps the notes `pug cron notes` writes too. The
  400 days are written as 9600 hours: `timestamptz` plus `'400 days'` counts calendar days in
  the session's time zone, and across a DST change would miss the API's bound by an hour.
- `annotations_ongoing_has_no_end`: an ongoing note has no `end_time`.
- A `new_since_time` is no later than its `start_time`.
- `annotations_delete_time_kind`: a person's note has no `delete_time`, since deleting one deletes
  its row; only a note pug wrote is soft-deleted. Only a person's note has an `author_id`.
- An `emoji` is at most 64 bytes, a `category` is one of `Category`'s names, and a `uri` is
  empty or an https link of at most 2048 characters.
- `annotations_client_host_person`: only a person's note has a `client_host`.

Indexes:
- `annotations_project_span_idx`: GiST on `(project_id, span)`, to find the notes overlapping a
  window. It needs `btree_gist`, for `project_id`.
- `(project_id, start_time, id)`, to page through them in order.
- `(project_id, setup_key, end_time)` where `origin = 'ORIGIN_BURST'`, for the pass's lookups.
- `annotations_group_idx`: `(project_id, origin, group_key, end_time)` where `group_key` is set,
  for the lookups of `pug cron notes`.

Queries go in `schema/postgres/queries/read/` and `write/`, by the sqlc conventions.

### API

A new package `dashboard.annotations.v1`: sign-in only, project from `x-project-id`. Its service
`AnnotationsService` is shaped like `dashboard.audiences.v1`:

- **`List`** returns the notes that overlap `[start_time, end_time)`, ordered by `start_time`,
  without dismissed ones. It pages with `page_size` (default 100, max 500), `page_token` and
  `next_page_token` (AIP-158). It leaves out a note of an origin the server doesn't know, and
  its token still moves past it, so a page may hold fewer notes than `page_size` and still not
  be the last.
- **`Create`** takes `text` and `start_time`, and may take an `end_time` for a range, `ongoing`
  for a range that hasn't ended, an `emoji`, a `category`, a `uri`, and the `chart_query` of the
  chart it is written on. Its origin is always person, and its author is the caller.
- **`Update`** changes a person's note as AIP-134 describes:
  - With no `update_mask`, it replaces the fields the request sets and keeps the rest, so a
    client built before a field existed never clears it. `text` and `start_time` are then
    required.
  - With a mask, it replaces exactly the fields the mask names: `text`, `start_time`, `emoji`,
    `category`, `uri`, `end_time`, `ongoing` and `chart_query`, or `*` for all of them. A named
    field the request leaves unset is cleared, so `text` and `start_time` are required when
    named, and a mask naming `end_time` alone, with it unset, makes a range a point. An empty
    mask changes nothing and returns the note.
  - The dashboard ends an ongoing note by sending `end_time` and `ongoing = false` together.
  - A request can be valid alone and still clash with what's stored: `ongoing` on a note that
    keeps its end, or a range someone types past 400 days, which only the stored note can tell
    from one that ends an ongoing note or keeps both ends. The database's checks and its trigger
    refuse it, and the service maps their violation to `ErrInvalidRange`, which answers
    `InvalidArgument` with `ANNOTATION_RANGE_INVALID`. Nothing changes.
  - A note pug wrote, of any origin but a person's, can't be edited: `FailedPrecondition` with
    `ANNOTATION_NOT_EDITABLE`. The reasons are in `common/errors/v1/errors.proto`.
  - The partial update is one statement, `UpdatePersonAnnotation`, with a `set_` flag per field.
  - With an `etag` (AIP-154), it writes only if the note is still at that etag. Otherwise it
    answers `Aborted` with `ANNOTATION_CHANGED`, and nothing changes. An empty mask holds to
    the etag too. Without one the last write wins.
- **`Delete`** deletes a person's note. A note pug wrote is soft-deleted, as in AIP-164:
  `Delete` sets `delete_time` and keeps the row (`DismissPugAnnotation`, any origin the server
  knows but a person's), so later passes extend that row instead of writing the note again. A
  note of an origin the server doesn't know answers `NotFound` and stays as it is. `List` leaves
  soft-deleted notes out, and there is no `Undelete` yet. The RPC's
  leading comment says all of this. With an `etag` it holds to it as `Update` does.
- **`Compare`** takes a note and a chart, and returns the chart's figure after the note and over
  four earlier windows as long. No two overlap, so those of a 10-day range are two weeks apart.
  The windows, and the ones that don't count, are `Explain`'s ([findings.md](findings.md), "After
  a note"), so a person in the dashboard and their assistant read the same numbers.
  - The chart is a trends or segmentation chart of one event or one session metric (not entry or
    exit pages), without a formula: a count, a sum, an average, or a session figure such as a
    bounce rate. Each window's figure is what a segmentation of the chart answers over it, all its
    breakdown's series together. An average or a rate of nothing has no `value`: the segmentation
    says 0, which would read as the result. An average is also of nothing where no event has a
    number in its property, such as in the weeks before the property was first sent.
  - Only a count is called `usual` or not, and only a week of counts is ever left out as an odd
    one. Both rules allow for the noise of a count, which is no measure of a rate's or a sum's.
  - `usual` follows `Explain`'s rules too ([findings.md](findings.md#whether-it-is-unusual-at-all)).
    Over exactly one hour, day or week of the chart that is the range the chart draws there, and
    `usual_low` and `usual_high` say from where to where it reaches. So it is for most notes over
    one day, and for the 7 days after a note on a Monday without a time. Where they are unset, it is
    the range of the weeks that count, widened, and a client shows those weeks' own figures. A figure
    that is not usual though it lies among either is in a fall that pug noted.
  - With nothing to compare, `comparison` is unset and nothing fails: that is most notes pug
    writes, a range that goes on or lasted over 35 days, and the first day after a moment or a
    surge. A range that is over doesn't wait that day.
  - `annotations` are the other notes near the window, since any of them may be why the figure
    changed.
- The etag is a condition in each write's `WHERE` clause, so the check and the write are one
  statement. When a write changes no row, the service reads the note: missing or deleted is
  `NotFound`, a note pug wrote on `Update` is `FailedPrecondition`, and anything else is
  `ANNOTATION_CHANGED`.

`Annotation` carries:
- `id`, `start_time`, and `end_time`: inclusive on a burst note, where it is the last new
  visitor's arrival, exclusive on every other range, and unset on a point and on an ongoing note;
- `ongoing`, set on a person's range that hasn't ended, which the dashboard draws to now;
- `text`;
- `origin` (enum `Origin`: `ORIGIN_UNSPECIFIED`, `ORIGIN_PERSON`, `ORIGIN_BURST`,
  `ORIGIN_TRAFFIC_SOURCE`, `ORIGIN_TRAFFIC_GAP`, `ORIGIN_MILESTONE`, `ORIGIN_PAGE_LAUNCH`,
  `ORIGIN_COOKIELESS_SHIFT`, `ORIGIN_RELEASE`, `ORIGIN_CONTENT_LAUNCH`);
- the author's display name (output only). An author who never set one, as a magic-link sign-up
  leaves it, goes by the part of their email before the @, as the dashboard's member list names
  them. It is empty on a note pug wrote and once the author is deleted;
- the oneof `details`: `burst` on a burst note, `traffic_source` on a traffic source note,
  `traffic_gap` on a gap note, `milestone` on a milestone note, `page_launch` on a page launch note,
  `cookieless_shift` on a cookieless shift note, `release` on a note about a new version and
  `content_launch` on a content launch note;
- `create_time` and `update_time`;
- `etag` (output only), which changes on every write to the note's row. The author's display
  name, read from their account, can change without it;
- `emoji` (unset for the category's default), `category` (enum `Category`: release, campaign,
  incident, experiment, traffic, data, audience and other, or unspecified) and `uri` (unset for
  none);
- `chart_query`, the query of the chart the note was written on, or unset. The dashboard draws
  the note in full on charts like it and muted on others; it never limits where the note shows.

**Emoji are Twemoji's.** An emoji must be one the dashboard can draw.
`internal/core/annotations/twemoji.txt` is a byte copy of the app's manifest
(`src/lib/twemoji-manifest.txt`): the file name stem of each emoji that Twemoji, in the release
the app has, draws. An emoji's stem is its code points in lowercase hex, joined by `-`, with
U+FE0F dropped unless the emoji holds a zero-width joiner, so a red heart with or without U+FE0F
is one emoji. Any other value, such as a letter, two emoji, or an emoji newer than the release,
gets `InvalidArgument` with `ANNOTATION_EMOJI_UNSUPPORTED`, and nothing is stored. A new Twemoji
release updates pug's copy first, so pug never refuses an emoji the dashboard offers.

`BurstDetails` carries:
- the counts: new visitors, page views, and visitors who arrived with a referrer;
- the baselines it was judged against: the setup's busiest half hour and the project's median;
- the setup they share: `hostname`, `browser`, `browser_version`, `os`, `os_version`,
  `screen_size` and `time_zone`.

`TrafficSourceDetails` carries the referrer's domain, its distinct visitors over the note's span
and on its busiest day, how many days it brought far more visitors than usual, and its usual
day: the average over the 28 days before the first of them. Once 15 or more of its visitors
opened one page, or arrived with one campaign's links, on a day of the note, it also carries
that page's path and that campaign's UTM values, each with its busiest day's visitors. The bar
is a frequency rule, not anonymity: it keeps out a value only a few visitors share, such as a
link sent to one person, but a page about a person can draw 15 visitors, and its path can name
them. A note keeps these values until its project is deleted, since no erasure reaches a note
and dismissing one keeps its row. So a pass stores only a value that the site or a campaign set
and that many visitors share, as a path and UTM values are, never one that describes a single
visitor, such as a trait or a distinct id. Its `outcome` counts how many of the visitors took a next
step, such as a signup or a purchase, within a day, how many still have time to, and how many of the
project's visitors usually do in as much time (`notes-pass.md`, "Outcome"). For a project with goals
it counts those for each goal instead. Its `chart` holds the source's visitors and everyone else's in the
12 columns that end when pug counted them (`notes-pass.md`, "Chart").

`TrafficGapDetails` carries the usual day the fall was judged against, and the distinct visitors
over the note's span and on its average day. As counted when pug first wrote the note, it also
carries the distinct visitors in each of its first two 24 hours and in each of the 14 that end with
them, when the last half hour with a visitor starts, and the new version of the project's websites
and apps that went out last before the fall (`common.releases.v1.Release`: a website's hostname, or an
app's platform and version, and when pug first saw it).

`MilestoneDetails` carries one kind of milestone. `BestDay` carries the distinct visitors on the
best of the note's days and that day's start, the best day before the note's first and that day's
start, the round number of visitors one of the note's days reached and no earlier day did (0 for
none), how many days the note covers, whether a day more than 400 days before the note had at
least as many visitors as its best, so that the best day before is only the best of those 400, and
whether a chart shows more visitors than these counts, which leave out those of burst notes.
`FirstAiVisit` carries the distinct visitors from AI assistants over the note's span.

`PageLaunchDetails` carries a new page's path, cut to 100 characters, the start of the half hour
of its first view, its distinct visitors from then to the note's end, as counted when pug last
wrote it, and its busiest day's visitors and that day's start, of the days a pass saw it draw 15 or
more.

`CookielessShiftDetails` carries the visitors of the note's day and the day after it, those of the
days before that they were judged against, the cookieless ones among each, how many days before
there were, 14 at most, and the new version that went out last by the end of the note's day. Each
day's visitors are counted on their own, then summed.

`ReleaseDetails` carries what went out. `WebsiteRelease` carries the site's hostname and how many
versions of it went out in the note's time. `AppRelease` carries the version's name and each platform
it is out on, the first one first: when pug saw it out there, and how many of the platform's
visitors had it in the 24 hours after that.

`ContentLaunchDetails` carries new content's id and the event property that holds it, its name when
15 or more of its busiest day's visitors sent one, and when it was first opened. Of that day it
carries the start, the content's visitors, all of the app's, those of a usual day, and what the
content's visitors did on each of the project's goals. Once the day is over it also carries how many
others were new too and drew 15 or more.

Validation stays in protovalidate:
- the text's length;
- `start_time` required;
- a `List` window whose `end_time` is after its `start_time`;
- an `end_time` 1 minute to 400 days after `start_time`, and no `end_time` on an ongoing note,
  as message rules on both requests. On `Update` both rules judge only the fields the update
  writes: all it sets with no mask, or those the mask names. A field the mask leaves out isn't
  written, whatever the request holds there, and the stored value then decides, in the
  database's checks. `Update`'s rule holds only the 1 minute: whether a range may run past 400
  days depends on the stored note, so the trigger decides it;
- `origin`, `burst` and the author output only;
- an `emoji` of at most 64 bytes, a defined `category`, and a `uri` that is an https link of at
  most 2048 characters;
- a `chart_query` under `InsightQuerySpec`'s own rules. One holding a NUL, which event data can
  carry into a filter value and `jsonb` can't store, is refused by Postgres, and the service maps
  that refusal (SQLSTATE 22P05) to `InvalidArgument` with `ANNOTATION_CHART_QUERY_INVALID`;
- an `etag` of 1 to 20 digits on `Update` and `Delete`;
- an `update_mask` naming only the fields above, or `*`, with message rules requiring `text` and
  `start_time` unless the mask leaves them out.

The database's own checks repeat the range rules (Data, above), since an `Update` that replaces
one field is judged with the ones it keeps.

### Authorization

A new `authz.ResourceAnnotation` (`"annotation"`). Viewers read, members manage, and admins
inherit. Any member can edit or delete any person's note, as with dashboards. The registry entries
are `authzspec.ProjGated`: read for `List`, and create, update and delete for the writes. `Compare`
counts events, so it takes reading insights, as `Explain` does. The demo accounts act as viewers in
every org, so they read notes and write none.

### Over MCP

Apps connected over MCP work with notes through `shared.annotations.v1`. Its `List`, `Create`,
`Update` and `Delete` are the tools `list_annotations`, `create_annotation`, `update_annotation` and
`delete_annotation`. Notes have one package for the dashboard and one for apps, as dashboards do, so
what only the dashboard needs can change without changing what apps read.

- **Who writes.** An app acts as the person who approved it, with their role in the project's org:
  the note is theirs, marked with the app's host. A private key is nobody, so it can only read
  (`authzspec.PersonProjGated`, refused with `PERSON_REQUIRED`).
- **When.** That is up to the person: every deploy, or only what they ask for. The tools' texts say
  so, and tell an assistant that hasn't been told to offer a note instead of adding one. A cause it
  worked out goes in as its own conclusion, with what points to it.
- **Which app.** `client_host` is the host of the app's client id, such as `assistant.example.com`:
  the address pug fetched the app's metadata from, and the one the approval page named. The name an
  app gives itself is only a claim, so no note shows it. An edit keeps the note's author and host.
- **Its link.** A page that shows a site's icon beside a link asks for that icon as soon as it draws
  the note, and an address an app made up can carry data out in the request alone.
  `uri_set_by_client` marks a link an app chose, so the dashboard can leave its icon out. A person
  who sets another link clears it. The dashboard has to leave the icon out from the release that
  first sends `full_access` (below): until someone approves on that page, no app can write a note.
  Rolling migration 045 back removes these links along with the mark.
- **Changing a note** needs its latest etag, so an app can't undo a change it hasn't seen. `Update`
  takes no mask: it replaces the fields the request sets. `end_time` and `ongoing` both say whether
  something is over, so sending either replaces both.
- **What apps read.** A person's note reads as it was written. The text of a note pug wrote quotes
  what visitors sent, such as a referrer or a campaign, and an assistant would take it for pug's own
  words. So an app gets a fixed title in its place (`PugTitle`) and the details pug kept, in fields of
  its own.
- **What they don't.** `chart_query`: its schema takes about 9 KB each time a tool's input or output has it.
  `explain_change` answers with a chart anyway, so it names the note's there when it can't count it
  ([findings.md](findings.md), "After a note"). And how many visitors the project had over the 28
  days before a traffic source's, and how many of those took a next step: from both an assistant
  would work out a share, and by that a surge that brought many next steps looks bad. Nor a traffic
  source's `chart`, which is made for an email: an assistant can ask for one of any length itself.
- **The approval.** The first approval page said an app could read, and create and edit dashboards,
  and couldn't change anything else. An app approved there keeps to that: a change to a note is
  refused with `MCP_APPROVAL_OUTDATED`, which tells the assistant to have its person connect the app
  again. A page that sends `full_access` asks for what the person can do themselves, features added
  later included, so nobody is asked twice.

A new kind of note needs a title and its details here too: `make lint` fails while a switch misses
its origin, and `TestEveryDetailReachesAssistants` fails for a detail with no field, unless `leftOut`
beside it says why. A field in `shared/` can never be deleted, so leave out one that may go.

### The burst pass

The pass is `pug cron bursts`, also built as `cmd/cron/bursts` for its own CronJob image, like
`cron-purge`. It runs every 5 minutes and works like the other passes:
- its own `cron.Job` and advisory-lock key;
- a pass timeout of 3 minutes;
- exit non-zero when the pass fails, and 0 on lock contention.

Nothing else schedules it.

The job's lock is held on a connection of its own, so a pass that loses that connection can run on
beside the next pass. A new note is written in a transaction that first takes an advisory lock on
the project and `setup_key`, in the two-int form, whose keys never meet the jobs' bigint ones, and
looks for a live note again (step 4). When another pass wrote one since, the pass extends it
instead, so two passes never write two notes for one burst.

The other notes pug writes, of the origins `pug cron notes` writes, share one writer,
`WritePugNote`, the same way. In one transaction it takes an advisory lock on the project, origin
and `group_key` (`LockPugNote`, the two-int form under a class of its own, 1886742322, beside the
burst lock's 1886742321), and looks again for the key's note that ended at or after the episode's
`EndedAfter`, dismissed or not. A source whose key can have two live notes sets `EndedBy` too, which
leaves out a note that ended later: new versions do for an app. That must still be the note the pass
read before it worked the write out (`PugNoteWrite.Live`, from `LivePugNote`, `LivePugNoteEndedBy`,
`LivePugNotes` or `LivePugNotesByKey`), at the `version` read, or none when it read none. Otherwise
another write made, changed or dismissed a note of the key since,
as a pass that lost its job lock's connection can beside the next pass, and the write changes
nothing and returns `ErrChanged`: its text and details may describe only part of the note as it is
now, or another episode. The pass skips it, and its next pass reads the note again. When the note
is the one read, the writer extends it: the pass's span, text and details replace the note's, and
`delete_time` stays, so a dismissed note stays dismissed. The text and details describe the whole
note, so the writer refuses a span that doesn't cover the note's. A write that would change nothing
writes no row, so the note's etag holds. When the pass read none and none is there, it writes a new
note. New content gets one note a day, so its writes set `OnlyIn` to the day. After the key the
writer then locks the project's new notes of the origin too, whatever their day: a day can overlap
another when the project's time zone changes between two passes. It answers `ErrChanged` when a note
of the origin already starts on that day, dismissed or not. `LivePugNote`, `LivePugNotes` and
`LivePugNotesByKey` read the same note without the lock: for one project and key, for one key of every
project, or for every key of some projects. `LivePugNoteEndedBy` is the first of them for a write with
an `EndedBy`.

The lock keeps out neither a dismissal nor the purge job, so either can commit between that look
and the extension. The extension's `UPDATE` therefore names the version too. When it changes no
row, the writer looks the note up again: the same version means the write had nothing to change,
another one is `ErrChanged`, and no note at all is `ErrUnknownProject`, because a note pug wrote
goes only with its project.

`PUG_BURST_NOTES_ENABLED` decides whether it writes, and is off by default. Off, the pass logs
each burst it would note, so the first deploy shows what it would flag before anyone sees a note.
This is the pattern of `PUG_RETENTION_ENABLED`.

Each pass takes six steps:

1. **Window.** Read web page views (`kind = 'page_view'`, `platform = 'web'`, `NOT bot`) with
   `occur_time` in the last 30 minutes, across all projects. With a 5-minute cadence, six passes
   see each event. A burst that straddles a pass boundary is still seen whole. A late event counts
   only if a pass reads it while its `occur_time` is still in that pass's window. The last pass
   whose window holds it runs 25 to 30 minutes after it, so an event up to 25 minutes late always
   counts, one 25 to 30 minutes late counts when it lands before that pass, and anything later is
   missed.
2. **Candidates.** Group by project and setup: `hostname`, `browser`, `browser_version`, `os`,
   `os_version`, `screen_size`, and the browser's time zone (`auto_properties['$timezone']`).
   Keep the groups with at least 50 distinct visitors (`MinVisitors`).
3. **New visitors.** Of the candidate's distinct ids, count those first seen inside the window,
   from `minMerge(first_seen_state)` in `distinct_id_activity_states`. That's a lookup by its sort
   key prefix `(project_id, distinct_id)`. A burst of fresh browsers is all new visitors, while a
   popular setup's regular visitors aren't. A candidate with fewer than `MinVisitors` new visitors
   stops here, since the size rule can't hold for it.

   `distinct_id_activity_states` leaves cookieless ids out, so an id with no row there counts as
   new: a consent-rejecting visitor counts as new on every visit. The size rule absorbs that. The
   setup's busiest bucket counts those same visitors, so steady cookieless traffic never exceeds
   it.
4. **Baselines.** Look in Postgres for a live note: a burst note in the project with the same
   `setup_key`, whose `end_time` is no earlier than 30 minutes before the window starts and whose
   `new_since_time` is within the last 24 hours. It counts whether it's deleted or not. A live note
   stores the baselines it was judged against, so reuse them. Otherwise read both baselines from
   the 336 UTC half hours before the window's half hour:
   - **The setup's busiest 30-minute bucket of visitors.**
   - **The project's median 30-minute visitors,** counting a half hour with no visitors as zero,
     and taking the upper of the two middle values.

   One raw scan gives both. It groups the project's web page views by UTC half hour and by which
   candidate setup each row comes from, and by half hour alone (`GROUPING SETS`). A row finds its
   setup with one lookup: step 2 reads each candidate's `cityHash64` of its seven fields, and
   `transform()` maps a row's hash to its candidate, or to 0 for any other setup. A setup's rows
   give its busiest bucket, and the half-hour-only rows give the project's visitors. Summing the
   setup rows instead would count a visitor twice when they used two setups in a half hour, such as
   two of the project's hosts. The 30-minute rollup can't give the setup's baseline: it holds one
   dimension per row (`dim_name`, `dim_value`), so no row holds a setup's combination. The setup
   columns aren't in the events sort key either, so the scan reads every page view the project had
   that week, and reading the median from the rollup as well would save nothing.

   All of one project's candidates in a pass share the scan, however many there are. The lookup
   costs a row the same for one setup as for two thousand, and each candidate adds about 27 bytes
   to the query's text. ClickHouse's default `max_query_size` of 256 KiB would take some 9,600
   candidates. A project with that many brings at least 480,000 visitors to a window, and step 3
   reads that window once for each candidate before any scan runs, so the pass timeout cuts the
   pass short first. Two of a project's candidates with the same hash would share the first one's
   rows and leave the other a peak of none, so the pass judges only the first and logs a warning:
   at 2,000 candidates the odds are about one in 10^13 a scan. A setup outside the scan whose hash
   matches a candidate's adds its rows to that candidate's peak, which can hide a burst but never
   invent one.

   The setup baseline leaves out the half hours covered by the setup's earlier burst notes that
   nobody deleted. Otherwise yesterday's burst would raise the bar, and a burst that recurs every
   day would be noted only once.

   A burst no pass notes within about an hour is lost. Its first whole half hour enters its own
   setup's peak 60 to 90 minutes after it starts, and from then a steady burst no longer clears the
   size rule. Every pass judges every candidate, so this takes a gap in the passes themselves: the
   CronJob down or failing for an hour, a project's scan past its memory cap (see Cost), or
   `PUG_BURST_NOTES_ENABLED` switched on while a burst is under way. With the switch off nothing is
   written, so each pass judges a burst afresh and logs it for about its first hour only.
5. **Rule.** The burst continues, or begins, only when both of these hold:
   - **Size:** its new visitors exceed the setup's busiest bucket by at least `MinVisitors`.
   - **Concentration:** that excess is at least half of the project's jump, which is the project's
     visitors in the window minus its median. When the jump is zero or less, size alone decides.
6. **Write.** When the rule holds, extend the live note, or insert a note with its baselines if
   there is none. To extend, recount the visitors the setup brought since the note's
   `new_since_time` who weren't seen before it, as the pass that wrote the note counted them, and
   grow the span to take in their first events: `end_time` moves on to the last new visitor's, and
   `start_time` moves back to the first one's when an event that arrived late puts it before the
   note's start. The span never shrinks, so a recount never drops what the note covered. The
   note's `start_time` can't stand in for the recount's cutoff: a visitor's first event of any
   kind, a custom event or a page view from another setup, can come before their first page view
   from this one. Regular visitors of that
   setup don't stretch the span. A deleted note is extended silently and stays deleted. A recount
   that finds nobody, as when the burst's visitors were erased after the pass read them, leaves
   the note as it was.

   When the rule fails, nothing is written and the note keeps its span. It stays live while its
   `end_time` is no earlier than 30 minutes before a pass's window starts (step 4), so a dip that
   fails the rule, or a second wave from the same setup in that time, is the same burst: the next
   window that clears the rule extends the note, and a dismissal carries over. The burst has ended
   once a window starts more than 30 minutes after the note's end. Steady traffic on the same setup
   never clears the rule, so it never extends a note. A note spans at
   most 24 hours, and a longer burst starts a new one, which bounds every recount. Step 4 reads
   `new_since_time` for this, not `start_time`: an event that arrives late can move a note's
   start back as far as its `new_since_time`, which never moves.

The note's text is built from its details, for example: "Likely automated: 180 new visitors in 3
minutes from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages
each, on example.com". The details also carry the baselines, so the app can add "usually at most
2 from this setup in a half hour". A client can send its own `$browser`, `$os` or any other setup
field, and no erasure reaches a note, so a note stores a field only when, with any NUL dropped
(Postgres stores none in text or jsonb), it has the shape of device metadata:
- a browser or OS name: a letter or digit, then letters, digits, spaces, dots and dashes, 40 at
  most, such as "Chrome Mobile WebView" or "Mac OS X";
- a version: letters, digits, dots, underscores and dashes, 32 at most, such as "17.4.1";
- a screen size: digits, an x and digits, such as "1920x1080";
- a time zone: a name the server's tz database knows, such as "America/Argentina/Buenos_Aires";
- a hostname: a DNS name, with an optional trailing dot and port.

A field that doesn't fit is left out of the note's details and its text. The check stops arbitrary
text, not every name: a browser sent as "John Smith" has a name's shape, and is stored. The setup's
key and the reads use the fields as reported, so the check decides only what a note stores and
shows, never how visitors group.

Cost:
- **Step 1** reads half an hour of web page views across all projects, about one 48th of a day's.
- **Steps 3 to 6** run only for candidates, which are rare:
  - Step 3 runs a query for each candidate, one after another. Each reads the project's page
    views in the window, since the setup columns aren't in the events sort key, and looks up the
    setup's ids in `distinct_id_activity_states` by its sort key prefix.
  - Step 6's recount reads at most the note's 24 hours of the project's page views. For the
    busiest setup of a project with a million page views a day, it took 0.3 seconds.
  - Step 4's scan is the expensive read: a week of the project's page views. It runs in a pass for
    each project with a candidate that reached `MinVisitors` new visitors and has no live note. A
    small project rarely has one. A large project's common setups can reach it in every window,
    and then the scan runs every pass, whether `PUG_BURST_NOTES_ENABLED` is on or off. Measured
    on synthetic data with the test harness, on 16 cores, over weeks of page views spread over
    about 3,900 setups (the time of three scans after a warm-up, and the most memory one took):

    | Page views a day | Visitors a week | 20 setups | 2,000 setups |
    |---|---|---|---|
    | 1 million | 800,000 | 0.5 to 0.6 s, 1.4 GiB | 0.5 to 0.7 s, 1.3 GiB |
    | 2 million | 1.6 million | 0.9 to 1.1 s, 1.5 GiB | 1.0 to 1.1 s, 1.8 GiB |
    | 4 million | 3.2 million | 1.8 to 2.7 s, 5.5 GiB | 2.1 to 3.0 s, 5.0 GiB |

    Time grows in proportion to the data, and scanning 2,000 setups rather than 20 adds about a
    fifth. Memory doesn't: it stayed under 2 GiB to 2 million page views a day, then reached 5 to
    5.5 GiB at 4 million, and a project several times larger is unmeasured. So each scan runs
    under a `max_memory_usage` of `PUG_BURST_SCAN_MAX_MEMORY_USAGE`, 4 GiB unless set, the budget
    the rollup backfill gives its INSERT: over twice what the scan took at 2 million page views a
    day, and under what it took at 4 million. A scan past the cap fails its project alone.
    ClickHouse stops it with `MEMORY_LIMIT_EXCEEDED`, the pass reports the failure, judges the
    other projects and exits non-zero, and the project's new bursts go un-noted in every pass
    until an operator raises the variable. Its live notes still extend, since an extension reuses
    the baselines stored on the note. The pass logs each scan's duration, and the pass timeout
    bounds it. If many large projects make the pass slow, the fix is to keep each project's
    baselines for a day.

Time: windows compare instants (`occur_time` against `now()`), so the server's time zone doesn't
matter to them. Any bucketing names `'UTC'` explicitly, as in
`toStartOfInterval(occur_time, INTERVAL 30 MINUTE, 'UTC')`, because a zone-less column follows
the server's zone.

### App (pug-sh/app)

- **Client:** regenerate the client and add an annotations client atom.
- **Fetching:** fetch the notes for the visible window once per page (the Overview, a dashboard,
  the Insights page), not once per tile, and fetch again after a write.
- **Drawing:** draw notes in the time-series chart wrappers (`src/pages/routegen/insights/charts/`)
  as an app-side child that reads the time scale from `useChartStable()`. Don't edit the vendored
  `src/components/charts/`. Snap each note to the bucket that contains it, in the project's
  reporting time zone. Notes are an optional prop, so the usage page and public dashboard links
  draw none.
- **Hover:** hovering a marker shows the text, who wrote it ("pug" for a note pug wrote) and when.
- **Click:** clicking a bucket lists its notes, with "Add note" for members and admins. Viewers
  see no write controls. A note pug wrote offers "Dismiss", which calls `Delete`, instead of edit.

### Project deletion, erasure, retention

Notes cascade from `projects` when the purge job deletes the project row. Add `annotations` to
the Postgres table in `project-deletion.md`. Event retention doesn't apply to notes.

A burst, gap or milestone note holds no visitor data: a gap note's last visitor is a half hour, with
nothing about who came. A traffic source note, a page launch note and a content launch note
can: a page's path may name a person, even though 15 or more visitors opened that page, and so may
content's id or name and a source's domain, as a personal site's does. The path, the id, the name, the
domain and a campaign's UTM values stay until the project is deleted, since no erasure reaches a note.

A person's note can hold visitor data too, in its chart query: a chart filtered on
a person's distinct id or external id names them. Data-subject erasure's freeze clears
`chart_query`, in the transaction that deletes the person's other Postgres rows, on the project's
notes whose chart query holds one of the request's identifiers as a whole string value at any
depth (`ClearAnnotationChartQueriesNaming`). The note itself stays, and its etag moves. The
transaction that completes the request clears them again, for a note saved since the freeze from
a chart open since before. It holds note writes back first, after the ones under way commit, so a
note saved meanwhile is either cleared or saved after the request completes. A note saved after
that is new data, as an event after the request's cut is (`erasure.md`, "Late writes"). A delete
by id finds a person that only a chart query still names, such as once retention deleted their
events, so a repeat call clears it (`profiles.md`).
Erasure doesn't reach:
- a traffic source note's domain, landing page path and UTM values, in its details or its text, and
  the domain in its group key;
- a page launch note's path, in its details or its text, and the digest of it in its group key;
- a content launch note's id and name, in its details or its text, and the digest of the id in its
  group key;
- a filter matching part of an identifier, such as a `contains` or prefix filter;
- a person's name or id typed into a note's text, which is the writer's, as a dashboard's name is;
- a value that identifies the person but isn't one of the request's identifiers, such as an email
  typed as a filter value on an event property.

### Telemetry

The pass logs:
- one line per pass: candidates, noted, extended, skipped;
- one line per burst, with its project id, its setup's `setup_key` and its counts. The setup's
  fields are strings a client sent, and no erasure reaches a log, so they stay out of it.

It records errors where they're detected (`telemetry.RecordError`), by the conventions in
`telemetry.md`.

### Docs and config

- `.env.example`: `PUG_BURST_NOTES_ENABLED` and `PUG_BURST_SCAN_MAX_MEMORY_USAGE`.
- `docs/architecture/project-deletion.md`: the table row.
- The image: a `cron-bursts` row in the build matrix of `.github/workflows/release.yaml`, and a
  build line in the `Makefile`, beside `cron-purge`.
- The deployment config, outside this repository: a CronJob every 5 minutes, with the switch, and
  the scan's cap when a project needs more than 4 GiB.
- `btree_gist`: migration 038 creates it. It is a trusted extension, so a migration role with
  CREATE on the database can create it, which is less than migration 001's `moddatetime` needs. A
  self-hoster who creates extensions beforehand, as an operator's init SQL or a managed Postgres's
  allow-list does, adds `btree_gist` beside `moddatetime`. The self-hosting docs at pug-sh/docs
  say the same.
- This document, kept current as it's built.

### Testing

Integration tests on the shared containers:

- **Service and RPCs:**
  - create, list a window (with overlap at both edges), update, delete;
  - a note pug wrote can't be edited, and deleting it leaves a tombstone;
  - role gating through the interceptor: viewers read, members write.
- **The pass, over seeded events:**
  - a burst of fresh visitors on one setup is noted once across overlapping passes;
  - two passes racing to note one burst write one note, and the second extends it;
  - passes racing to write one setup's note write one between them;
  - a spike spread over many setups isn't noted, even when its most common setup crosses
    `MinVisitors`;
  - a popular setup with a busy week isn't noted;
  - a burst during steady traffic on a large project is noted;
  - a burst that recurs the next day on the same setup is noted again;
  - returning visitors don't count as new;
  - a deleted (dismissed) note stays deleted while its burst continues;
  - after a burst ends, steady traffic on the same setup doesn't extend its note;
  - a setup with steady cookieless traffic isn't noted, though its ids are new every day;
  - a burst longer than 24 hours starts a second note;
  - a view that arrives late, stamped before a note's start, grows the note's span, which never
    shrinks;
  - a note whose `new_since_time` is over 24 hours old isn't extended, though it started since,
    so a late view never stretches a note past 24 hours;
  - a NUL a client sent in a setup field is left out of the note;
  - a setup field without the shape of device metadata is left out of the note, which is still
    written;
  - with the switch off, nothing is written.

## Coordination

The Postgres migration number and the new `cron.Job` lock key may collide with the async erasure
work, which may add both. Whoever merges second renumbers.

## Left to the builder

- Exact proto field names within these lines (checked against AIP-140), and the setup digest,
  built as the lowercase hex SHA-256 of the seven setup fields, each written as its length in
  decimal, a colon and its bytes, so a NUL a client sends can't make two setups share a digest.
- How the setup-baseline scan performs on a large project, measured on synthetic data with the
  test harness: see Cost.
- The marker and popover design in the app, within its design system.
