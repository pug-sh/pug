# Demo

The public demo (demo.pug.sh) is where most people see Pug first. Its job is to
show every capability Pug renders, on data that reads like a real shop.

The shop is "Pug & Pals", a dog supply store whose shoppers are the dogs. It has a
web store, iOS and Android apps, and a paid Club. `pug worker demo` makes all of
it: the project, five boards, six months of history, and then live traffic. It
runs only while `PUG_DEMO_ENABLED` is on. `pug seed` makes the same shop once, for
local work, and adds no live traffic.

## Principles

1. **One question per tile, in the shop's words.** The title asks or answers it
   ("Which channels convert?"). The description names the Pug feature in one
   line.
2. **One hero per board.** Across the boards, every chart Pug draws well appears
   at least once.
3. **A story you can read in five seconds.** A sale, a push day, an app release
   that crashes.
4. **Legible at a glance.** At most 5 series per chart (4 plus Others). Money in
   dollars. Only the cohort table scrolls.
5. **Mixed colours across each board.** A single-series chart takes its event's
   colour, so each board mixes hues: blue visitors, teal newsletter, red rage
   clicks, violet searches, gold members, pink push. Heroes are split and draw
   from the breakdown palette.
6. **A balanced mix.** Each board uses at least six chart types, and at most one
   funnel, one pie and two ranked lists. About half the tiles show time (charts
   plus KPI sparklines). Flow charts (funnel, Sankey, cohorts) stay near one in
   seven.
7. **Web, iOS, Android and push on the same boards.** That is what sets Pug
   apart.
8. **It ages well.** Windows are relative to now, episodes recur, and one
   generator makes both the history and the live traffic, so the boards look the
   same next month.

## Charts

| Chart | Tiles | Use it for | Avoid |
|---|---|---|---|
| KPI card | 8 | a headline number with its delta | |
| Lines | 3 | 2 to 5 series over time | 6 or more series |
| Area | 4 | one series with real volume, 50 or more events a day | a breakdown: it draws overlapping lines, not a stack |
| Column bars | 3 | one series, 30 days daily or any weekly board | 90 days daily at half width: the bars get thin |
| Stacked bars | 4 | a split over time, 3 to 5 parts | |
| Grouped bars | 1 | a weekly board, full width, 2 or 3 series | daily grain: hairlines, even at three series |
| Pie | 3 | 3 to 5 parts of a whole | more than one per board |
| Ranked list | 7 | a leaderboard (top K) | more than two per board: every top K draws the same list, whatever its view |
| Map | 3 | a geography that differs from the other maps | two maps with the same story: every map draws in the theme's one hue |
| Funnel | 4 | conversion, with step timing | see "Funnels" |
| Sankey | 1 | paths through the store | see "Sankey" |
| Cohort table | 1 | retention | anything but full width |
| **Total** | **42** | plus 5 explainers | |

No tile sets the proto's `log_scale`: the app does not read it.

The app's breakdown palette has three vivid colours, then grey and near-black, or
near-white in dark mode. It draws Others in a faint grey. A hero split into four
and Others therefore ends in two greys. Colours go by rank, so one app version
can be indigo in one chart and yellow in the next.

Each board mixes seven or eight chart types, and its single-colour tiles each take
a different hue:

| Board | Chart types | Single-colour tiles |
|---|---|---|
| 1. Store at a glance | stacked bars, 4 KPIs, map, pie, area, lines, ranked list | Visitors per day (blue) |
| 2. Marketing & channels | lines, funnel, map, area, KPI, ranked list, stacked bars | Newsletter signups (teal) |
| 3. Shopper journeys | Sankey, area, funnel, column bars, 2 ranked lists, pie, KPI | Rage clicks (red), Searches per day (violet) |
| 4. Customers & loyalty | stacked bars, cohort table, grouped bars, funnel, column bars, lines, 2 ranked lists, KPI | New Club members (gold) |
| 5. Mobile app & push | stacked bars, column bars, KPI, pie, area, funnel, map, ranked list | Crashes per day (dark red), Push opens (pink) |

## Coverage

| Capability | Boards |
|---|---|
| Lines | 1, 2, 4 |
| Area | 1, 2, 3, 5 |
| Column, stacked and grouped bars | all |
| Pie | 1, 3, 5 |
| Map | 1, 2, 5 |
| KPI with prior-period delta, thresholds, money and durations | all |
| Top K by property, by user with profile; the Others row; a numeric average | all |
| Funnel, unsplit and split, with conversion window and step timing | 2, 3, 4, 5 |
| Retention cohorts | 4 |
| User flow (Sankey) | 3 |
| Count, unique users, sum, average | 1, 4 |
| Auto, custom and profile filters; IN, IS SET, BETWEEN | 2, 4 |
| Channel taxonomy, UTM | 2 |
| Bot tagging and the include-bots toggle | 2 |
| AI and search crawlers, visits from AI | none: the Overview's crawler section (see "Crawlers") |
| App versions, crashes, cold starts | 5 |
| Push notifications | 5 |
| Markdown explainer | all |

## Boards

Five boards, in list order (boards list by creation time). Each opens with the
explainer (one third) beside a hero chart (two thirds), except board 3, whose
Sankey needs the full width. `internal/app/seed/postgres/dashboards.go` holds
them.

On every start the worker creates the boards that the project lacks, by name, and
updates the rest. It never deletes a board, so one that the code renames or drops
stays until the demo is rebuilt.

Each explainer's closing line teaches a different platform fact:

| Board | Closing line teaches |
|---|---|
| 1 | Every number is computed from raw events in ClickHouse. There is no warehouse. |
| 2 | Attribution and bot tagging happen at ingest, with no extra code. |
| 3 | Page views, clicks and rage clicks are captured automatically. |
| 4 | Anonymous visits join the profile at signup. |
| 5 | The web, iOS and Android SDKs feed the same profiles that push reaches. |

### 1. Store at a glance

"How is the shop doing this month?" Last 30 days, daily.

```
┌ explainer ─────┐┌ Revenue by category ──────────────────────┐
│                ││ stacked bars, 4 categories and Others     │
└────────────────┘└───────────────────────────────────────────┘
┌ Revenue ───┐┌ Orders ────┐┌ Avg order ─┐┌ New customers ┐
│ KPI, delta ││ KPI, delta ││ KPI, delta ││ KPI, delta    │
└────────────┘└────────────┘└────────────┘└───────────────┘
┌ Revenue by country ──────────┐┌ Orders by platform ───────┐
│ map                          ││ pie                       │
└──────────────────────────────┘└───────────────────────────┘
┌ Visitors per day ────────────┐┌ Best sellers ─────────────┐
│ area, blue                   ││ ranked list, Others row   │
└──────────────────────────────┘└───────────────────────────┘
┌ Average order by platform ────────────────────────────────┐
│ 3 lines                                                   │
└───────────────────────────────────────────────────────────┘
```

| Tile | Query | View |
|---|---|---|
| Revenue by category | Trends: sum of `amount` on `purchase`, by `category`, limit 4 and Others | Stacked bars (hero) |
| Revenue | Trends: sum of `amount` on `purchase` | KPI, compare, dollars |
| Orders | Trends: count of `purchase` | KPI, compare |
| Average order value | Trends: average of `amount` on `purchase` | KPI, compare, dollars, green from $35 |
| New customers | Trends: count of `signup` | KPI, compare |
| Revenue by country | Map: sum of `amount` on `purchase` | Map |
| Orders by platform | Trends: count of `purchase` by `$platform` | Pie |
| Visitors per day | Trends: unique users of `page_view` | Area |
| Best sellers | Top K: `productName` by sum of `amount`, top 8 with Others | Ranked list |
| Average order by platform | Trends: average of `amount` on `purchase` by `$platform` | Lines, full width |

### 2. Marketing & channels

"Where do customers come from, and which channels pay?" Last 90 days, daily.

```
┌ explainer ─────┐┌ Visitors by channel ──────────────────────┐
│                ││ 5 lines, a bump at each sale              │
└────────────────┘└───────────────────────────────────────────┘
┌ Which channels convert ───────────────────────────────────┐
│ funnel split three ways: email, paid search, paid social  │
└───────────────────────────────────────────────────────────┘
┌ Where paid visitors come from┐┌ Newsletter signups ───────┐
│ map                          ││ area, teal                │
└──────────────────────────────┘└───────────────────────────┘
┌ Paid signups ┐┌ Revenue by campaign ───────────────────────┐
│ KPI, delta   ││ ranked list                                │
└──────────────┘└────────────────────────────────────────────┘
┌ Crawler visits, by bot ───────────────────────────────────┐
│ stacked bars, include bots on                             │
└───────────────────────────────────────────────────────────┘
```

| Tile | Query | View |
|---|---|---|
| Visitors by channel | Trends: unique users of `page_view` by `$channel`, limit 4 and Others | Lines (hero) |
| Which channels convert | Funnel: `page_view`, `add_to_cart`, `purchase` within 1 day, by `$channel`, filtered with IN to Email, Paid Search and Paid Social | Funnel, split three ways |
| Where paid visitors come from | Map: unique users of `page_view` where `$channel` IN the paid channels | Map |
| Newsletter signups | Trends: count of `form_submit` where `formName` is pupdates | Area |
| Signups from paid channels | Trends: count of `signup` where `$channel` IN the paid channels | KPI, compare |
| Revenue by campaign | Top K: `$utmCampaign` by sum of `amount`, where `$utmCampaign` is set | Ranked list |
| Crawler visits, by bot | Trends: count of `page_view` by `$bot_reason`, include bots on, `$bot` is true, limit 4 and Others | Stacked bars, full width |

Top referrers, pages, devices and countries are already on the Overview page, so
this board leaves them out.

### 3. Shopper journeys

"How do people move through the store, and where do they drop off?" Last 30
days, daily. The Sankey leads at full width, and the explainer sits in row 2.

```
┌ How shoppers move ────────────────────────────────────────┐
│ Sankey over page types, 5 columns                         │
└───────────────────────────────────────────────────────────┘
┌ explainer ─────┐┌ Rage clicks ──────────────────────────────┐
│                ││ area, red                                 │
└────────────────┘└───────────────────────────────────────────┘
┌ Search to order ─────────────────────────┐┌ Avg basket ────┐
│ funnel: blue, violet, emerald, green     ││ KPI, delta     │
└──────────────────────────────────────────┘└────────────────┘
┌ Searches per day ────────────┐┌ What dogs search for ─────┐
│ column bars, violet          ││ ranked list               │
└──────────────────────────────┘└───────────────────────────┘
┌ How far shoppers scroll ─────┐┌ How they pay ─────────────┐
│ ranked list, average %       ││ pie                       │
└──────────────────────────────┘└───────────────────────────┘
```

| Tile | Query | View |
|---|---|---|
| How shoppers move | User flow: `page_type` on `page_view`, 4 hops, 10 nodes per step | Sankey (hero), full width |
| Rage clicks | Trends: count of `rage_click` | Area |
| Search to order | Funnel: `page_view`, `search`, `add_to_cart`, `purchase` within 1 day, step timing | Funnel |
| Searches per day | Trends: count of `search` | Column bars |
| What dogs search for | Top K: `query` on `search` | Ranked list |
| How far shoppers scroll | Top K: `page_type` by average of `percent` on web `scroll` | Ranked list |
| How they pay | Trends: count of `purchase` by `paymentMethod` | Pie |
| Average basket | Trends: average of `itemCount` on `checkout_started` | KPI, compare |

### 4. Customers & loyalty

"Who comes back, and who pays?" Last 180 days, weekly.

```
┌ explainer ─────┐┌ Weekly shoppers by platform ──────────────┐
│                ││ stacked bars                              │
└────────────────┘└───────────────────────────────────────────┘
┌ Do new customers come back? ──────────────────────────────┐
│ cohort table                                              │
└───────────────────────────────────────────────────────────┘
┌ Orders: members vs everyone else ─────────────────────────┐
│ grouped bars, two a week                                  │
└───────────────────────────────────────────────────────────┘
┌ From Club page to paid plan ─────────────┐┌ New Club ──────┐
│ funnel: blue, yellow, gold, green        ││ column bars    │
└──────────────────────────────────────────┘└────────────────┘
┌ Club revenue by plan ─────────────────────────────────────┐
│ 3 lines                                                   │
└───────────────────────────────────────────────────────────┘
┌ Top customers ───────────────┐┌ Satisfaction ─────────────┐
│ ranked list, dog profiles    │└───────────────────────────┘
│                              │┌ What senior dogs buy ─────┐
└──────────────────────────────┘└───────────────────────────┘
```

| Tile | Query | View |
|---|---|---|
| Weekly shoppers by platform | Trends: unique users of `product_viewed` by `$platform` | Stacked bars (hero) |
| Do new customers come back? | Retention: `signup`, then `product_viewed`, weekly | Cohort table, full width |
| Orders: members vs everyone else | Trends: count of `purchase` by `membership` | Grouped bars, full width |
| From Club page to paid plan | Funnel: `page_view` where `page_type` is Club, `trial_started`, `subscription_started`, `invoice_paid` within 14 days, step timing | Funnel |
| New Club members | Trends: count of `subscription_started` | Column bars |
| Club revenue by plan | Trends: sum of `amount` on `invoice_paid` by `planName` | Lines, full width |
| Top customers | Top K: user by count of `purchase` | Ranked list with profile |
| Customer satisfaction | Trends: average of `score` on `nps_submitted` | KPI, green from 8. Six months of history leave no earlier window to compare |
| What senior dogs buy | Top K: `category` by sum of `amount`, profile `age_years` between 8 and 16 | Ranked list |

### 5. Mobile app & push

"How are the apps doing, and does push pay?" Last 30 days, daily.

```
┌ explainer ─────┐┌ App version adoption ─────────────────────┐
│                ││ stacked bars, versions rolling over       │
└────────────────┘└───────────────────────────────────────────┘
┌ Crashes per day ─────────────┐┌ Cold start ───────────────┐
│ column bars, release spikes  ││ KPI, seconds              │
│                              │┌ iOS vs Android ───────────┐
└──────────────────────────────┘└───────────────────────────┘
┌ Push to purchase ────────────┐┌ Push opens ───────────────┐
│ funnel                       ││ area, pink                │
└──────────────────────────────┘└───────────────────────────┘
┌ Where the app is used ───────┐┌ Top errors ───────────────┐
│ map                          ││ ranked list               │
└──────────────────────────────┘└───────────────────────────┘
```

| Tile | Query | View |
|---|---|---|
| App version adoption | Trends: unique users of `app_open` by `$appVersion`, limit 4 and Others | Stacked bars (hero) |
| Crashes per day | Trends: count of `app_crashed` | Column bars |
| App cold start | Trends: average of `cold_start_ms` on `app_open` | KPI, compare, duration |
| iOS vs Android | Trends: unique users of `app_open` by `$os` | Pie |
| Push to purchase | Funnel: `notification_received`, `notification_clicked`, `app_open`, `purchase` within 1 hour, step timing | Funnel |
| Push opens | Trends: count of `notification_clicked` | Area |
| Where the app is used | Map: unique users of `app_open` | Map |
| Top errors | Top K: `errorCode` on `error_occurred`, every platform | Ranked list |

### Sankey

A Sankey over `$pathname` is unreadable: each of the 46 products has its own URL,
so most of them collapse into "Others", and labels are cut off. So the rules are:

1. **Nodes come from a small vocabulary**, never URLs or ids. Every web event
   carries a custom `page_type`.
2. **Every label gets its own colour.** The app hashes a node's label into its
   palette, and labels that start like an event family take that family's hue
   ("Order confirmed" would turn commerce green through `order_`). The labels
   below land on ten different colours.
3. **Sessions start in different places.** The landing page depends on the channel,
   so the first column has five or six nodes, not one giant Home.
4. **Sessions walk a real path.** A web session follows one of 23 journeys, such
   as browsing, searching or checking out, and every change of page sends a page
   view.
5. **Four hops, full width, 32 rows tall.** Each column needs about 170px, so a
   five-column Sankey at two-thirds width scrolls sideways. `max_nodes` is 10, the
   size of the vocabulary, so no "Others" node appears.

| Labels (`page_type`) | Landing mix |
|---|---|
| Home, Collections, Product, Search, Cart, Checkout, Confirmation, Guide, Club, Account | Home 38%, Product 26% (ads, social), Collections 20% (email), Guide 10% (organic search), Search 5% (direct) |

One Sankey is enough, so the app board does without.

### Funnels

A funnel with no breakdown colours each step by its event's family: navigation is
blue, search violet, commerce green, push pink, app indigo, billing gold, auth
slate. A split funnel draws one colour per series from the breakdown palette. So:

1. **An unsplit funnel crosses at least three families.** An all-commerce one,
   such as the checkout, would draw four greens.
2. **A split funnel has three series.** The palette's first three colours are
   vivid, and the fourth is grey. The app lays split funnels out two to a row, so
   the third starts a second row.
3. **No funnel ends near zero.**
4. **Room for the series list.** A three-way split needs 51 rows, or its list is
   cut off.

| Funnel | Steps | Colours |
|---|---|---|
| Which channels convert (2) | split by `$channel`, three channels | indigo, yellow, fuchsia |
| Search to order (3) | `page_view`, `search`, `add_to_cart`, `purchase` | blue, violet, emerald, green |
| From Club page to paid plan (4) | Club `page_view`, `trial_started`, `subscription_started`, `invoice_paid` | blue, yellow, gold, green |
| Push to purchase (5) | `notification_received`, `notification_clicked`, `app_open`, `purchase` | pink, pink, indigo, green |

Three of the four colour each step. The split one gives each channel its own
colour, because comparing channels is its point.

## Data

One generator, `internal/app/seed/clickhouse`, makes the history and the live
traffic. Its events go straight to ClickHouse, without NATS.

### People and sessions

- **People.** There are 10,000. A fixed seed gives each one a city, one to three
  devices, a join date, how often they visit, and for 30% a Club membership. So
  the history, the live traffic and a restarted worker agree on who everyone is.
  Joins are spread over three years from the start of 2025. 40% stay for good, and
  the rest leave after 45 days on average.
- **Profiles.** Only people with events have one. Somebody whose join date is still
  ahead gets theirs when they first come.
- **Sessions.** A session is a person, one of their devices, a start time and a
  journey. The first one within 36 hours of joining is a sign-up on the web or an
  install in an app, once per person. A checkout carries one cart from the product
  page to the order, with the same ids and amounts. A later session can pick up a
  cart that was left, and a refund names a real order.
- **Start times** follow the person's own day, the week, and the episodes below.
- **Channels.** A quarter of web sessions come from a campaign, or 45% during a
  sale. About 3% come from an AI product (see "Visits from AI"). The rest are
  direct, or come from search and social sites. Every web event keeps the landing
  referrer, as a single-page store's `document.referrer` does, so `$channel` holds
  for the whole session.
- **Club trials.** The first session 3 to 14 days after a trial settles it. 45% of
  them convert, on the trial's plan, and a subscriber never tries again. The
  trial's id decides, so a restart changes no outcome. When the worker starts, it
  reads back from the stored events who has signed up, who has subscribed and who
  has tried the Club. Fewer trials convert in the history, whose sessions are made
  in no particular order.

### How much

| Setting | Default | Meaning |
|---|---|---|
| `PUG_DEMO_SEED_COUNT`, or `pug seed --count` | 500,000 | events in the six months of history |
| `PUG_DEMO_PEAK_SESSIONS_PER_MIN` | 6 | live sessions a minute in the busiest hour, about 30,000 events a day |

The default count suits a quick local seed. It fills the history at about a tenth
of the live rate, so charts step up where live traffic begins, and people from the
history seem to come back more from then on. About 5 million keeps the two level.

### The story

| Beat | When | Where it shows |
|---|---|---|
| The shop grows about 5% a month, as the people who stay add up. Live traffic is level. | through the history | every trend, and KPI deltas |
| A weekly rhythm: Saturday has nearly twice Tuesday's traffic | every week | daily charts |
| A five-day sale, with 1.45 times the traffic and about 3.5 times the orders | every six weeks | Revenue by category, Visitors by channel, Revenue by campaign |
| A push day, when 40% of the members' app sessions begin with a push | every six weeks, two weeks after a sale begins | Push opens, Push to purchase |
| A dog blog's post, which sends about 200 visitors in a day | a week after each push day | The note pug writes about them by itself, where `PUG_TRAFFIC_SOURCE_NOTES_ENABLED` is on. Older posts in the backfilled history have none, since pug judges only today and yesterday |
| An app release. For three days, the app crashes about five times as often and starts a third slower. | every eight weeks | App version adoption, Crashes per day, App cold start |
| Apps sell more than the web: about 7% of their sessions end in an order, against 4% | always | Orders by platform |
| Guides are read deepest, and carts barely scroll | always | How far shoppers scroll |
| Satisfaction is high, about 8.5 out of 10 | always | Customer satisfaction |

### Notes

The demo's owner, Biscuit, notes the story on the charts, as a team running the
shop would: one note for each sale, push day and app update that crashes.
`seed.Notes` reads them off the calendar that the traffic follows (`episodes.go`),
so the two always agree. An update that comes out as a sale or a push day begins
shares its note. When the worker starts it writes the notes that the project
doesn't have yet, and later a new one within the hour once something begins.
`pug seed` writes them too.

Sales and push days are in the Campaign category and crashes in Incident, so
`explain_change` can offer them as a possible cause. It leaves the days of a
crash with a note of its own out of its comparison ([findings.md](findings.md)).

### Where it is simpler than a real shop

| What | Where you notice |
|---|---|
| Every channel converts alike | Which channels convert |
| Two in three pushes get opened | Push opens, Push to purchase |
| One mix of countries for everybody, so paid visitors and app users live where everyone else does | the three maps, which look alike |
| Members order no more often than everyone else | Orders: members vs everyone else |
| A dog's age doesn't change what it buys | What senior dogs buy |
| Satisfaction doesn't move over time | Customer satisfaction |
| Nobody visits without cookies | the include-cookieless toggle changes nothing |

### Property keys

The demo spells each property key the way an SDK sends it, so pug's built-in
panels and a visitor's own queries find the same keys on the demo as on a real
project:

- A well-known event's typed fields go under their proto JSON names, as every
  SDK keys them: `screenName` and `screenClass` on `screen_view`, `orderId` and
  `paymentMethod` on `purchase`.
- Auto properties take the SDKs' lowerCamel names, such as `$appVersion` and
  `$screenWidth`. The only snake_case auto keys are the ones the server adds
  itself, such as `$bot_reason` and `$crawler_company`.
- A key that no typed field defines is the instrumented app's own choice, so
  the demo keeps its spelling: `page_type`, `membership` and `cold_start_ms`.

`TestGeneratedKeysUseSDKSpellings` checks the first two rules on a sample of
everything the seed and the demo worker write.

## Crawlers

The Overview's "AI and search crawlers" section reads `crawler_request` events,
which a site's server sends through `@pug-sh/crawlers`, since most crawlers fetch
HTML and never run JavaScript. The section's "Visits from AI" tile counts the
people that AI products send.

The demo writes both. No board shows crawler requests: the Overview is where they
show.

### What the demo writes

The worker writes `crawler_request` events itself, straight to ClickHouse like
the rest of its traffic. It builds each one the way the events handler's
`asCrawlerEvent` does, as `botTag` and `applyAttribution` follow ingest elsewhere:

| Field | Value |
|---|---|
| `kind` | `crawler_request` |
| `distinct_id` | `crawler-` and the agent's name, from `crawler.Match` on a real user agent |
| `session_id` | `crawler.SessionID`, the UUIDv5 of project, agent and UTC day that the handler uses too |
| `$url`, `$pathname`, `$hostname` | A store URL with no query string, through `attribution.Derive` |
| `$bot`, `$bot_reason` | `true`, and the agent's name |
| `$crawler_company`, `$crawler_category` | From `crawler.Match`. Search engines and SEO tools from the crawler-user-agents list have no company. |
| `$crawler_verified` | What the IP check would say. The demo has no addresses, so it sets the verdict: `verified` when the operator publishes ranges, `unchecked` when it doesn't, `failed` for the impostors below. |
| `$status_code` | 200, or 304 for about one in six search-engine requests, as they re-check pages they hold. About 1.5% fail, for four reasons (see "Failures"). |

Like the handler, it adds no geo, user agent fields, channel, UTM or custom
properties. Crawler ids never get a profile: the live loop plays them as it
plays bot sessions, without `ensureProfile`. Crawler requests count toward the
demo org's usage like any event, and the demo org isn't billed.

### The crawlers

25 crawlers, about 3,200 requests on a day without a burst, a tenth of the
demo's events. The crawler table lists the top 20, so it ends in an "Other
crawlers" row.

| Company | Crawler | Purpose | A day | IP check |
|---|---|---|---|---|
| OpenAI | ChatGPT-User | answers | 250 | verified |
| Perplexity | Perplexity-User | answers | 80 | verified |
| Anthropic | Claude-User | answers | 50 | verified |
| Meta | meta-externalfetcher | answers | 25 | unchecked |
| DuckDuckGo | DuckAssistBot | answers | 20 | verified |
| Mistral | MistralAI-User | answers | 15 | verified |
| Google | Googlebot | search | 700 | verified, 3% failed |
| Microsoft | bingbot | search | 300 | verified |
| Apple | Applebot | search | 120 | verified |
| OpenAI | OAI-SearchBot | search | 120 | verified |
| Perplexity | PerplexityBot | search | 80 | verified |
| Anthropic | Claude-SearchBot | search | 50 | verified |
| Petal Search | PetalBot | search | 30 | unchecked |
| OpenAI | GPTBot | training | 150 | verified, 2% failed |
| Anthropic | ClaudeBot | training | 120 | verified |
| Meta | meta-externalagent | training | 120 | unchecked |
| Amazon | Amazonbot | training | 60 | verified |
| ByteDance | Bytespider | training | 60 | unchecked |
| Common Crawl | CCBot | training | 30 | verified |
| Ahrefs | AhrefsBot | seo | 300 | unchecked |
| Semrush | SemrushBot | seo | 250 | unchecked |
| Majestic | MJ12bot | seo | 100 | unchecked |
| Moz | dotbot | seo | 80 | unchecked |
| DataForSEO | DataForSeoBot | seo | 50 | unchecked |
| Google | GoogleOther | other | 60 | verified |

PetalBot and the SEO tools come from the crawler-user-agents list, so their
events carry no company; the app names their operators itself. The names are
the ones `crawler.Match` returns, lower-case `dotbot` included. The failed shares
are scrapers borrowing a famous crawler's name, and they make the crawler table
show its impostor notes.

How each purpose moves:

| Purpose | Shape |
|---|---|
| answers | Follows `TrafficFactor`, the curve live human traffic uses, since a person asked for each one. Grows about 8% a month (see "Growth"). |
| search, seo, other | Flat around the clock, with some noise from hour to hour. |
| training | A low steady rate, plus bursts. Each training crawler returns on its own cycle, anchored to `userJoinEpoch` like the sales, and makes about 1,200 extra requests over six hours: meta-externalagent every 9 days, Bytespider every 11, GPTBot every 16, ClaudeBot every 23, CCBot every 30. That is a burst about every three days. |

What they fetch:

| Purpose | Pages |
|---|---|
| answers | Mostly the guides and products people ask about: the food-switching and harness-sizing guides, the No-Pull Harness, the Orthopedic Memory-Foam Bed and the Senior Turkey & Sweet Potato Recipe. Then the rest of the catalog. |
| search | Home, collections and products, plus `/robots.txt` and `/sitemap.xml` a few times a day |
| training, seo, other | Every page alike, plus `/robots.txt` |

None fetch the cart, checkout, account or search pages, which the store's
robots.txt disallows. `/robots.txt` and `/sitemap.xml` are in because the
collector skips only scripts, styles, images and fonts.

### Visits from AI

About 3% of web sessions arrive from an AI product. They go through the real
`attribution.Derive`, which books them to the AI Assistants channel:

| Source | Share | Arrives with |
|---|---|---|
| ChatGPT | 65% | `utm_source=chatgpt.com`, as ChatGPT tags its links, and a chatgpt.com referrer |
| Perplexity | 15% | A perplexity.ai referrer |
| Gemini | 10% | A gemini.google.com referrer |
| Claude | 6% | A claude.ai referrer |
| Copilot | 4% | A copilot.microsoft.com referrer |

`landingStep` gives them their own case: three in four land on the pages answers
fetch most, the two guides and three products above, and the rest on another
product or the home page. So "Answered from" and the AI visits' landing pages
tell one story: the pages AI reads are the pages it sends shoppers to.

AI visits are human sessions, so the human backfill writes them with the rest. A
project whose history has none gets them on the worker's next start, the way it
gets crawler requests: newest day first, one day per insert, carrying on before
the earliest AI visit stored. Each day gets about 3% of the web sessions already
stored for it, and the visits go only to users who already have a profile, so
this creates none. A project whose human backfill made AI visits has them from the
window's first day, so there it does nothing.

### Failures

About 1.5% of crawler requests fail, so the crawler table's Errors column and
the Problems tab have something to show:

| Failure | Status | Who | Share |
|---|---|---|---|
| `/llms.txt`, which the store doesn't have | 404 | OpenAI's, Anthropic's and Perplexity's crawlers | 2% of their requests |
| A retired product, `/products/squeaky-duck-classic`, still linked from old pages | 404 | Search engines, SEO tools, training and other crawlers | under 1% of their pages |
| Rate limited | 429 | SEO tools | 1% |
| The store overloaded during a training burst | 503 | The bursting crawler | 3% of its burst |

No 400s.

### JavaScript bot sessions

Some bots do run JavaScript, so the demo also has bot sessions that send page
views (`botProfiles`): Googlebot, bingbot, AhrefsBot, SemrushBot and two scrapers,
one on a cloud network and one with headless Chrome's default screen. GPTBot,
ClaudeBot and PerplexityBot are not among them. Bots are 2.5% of the history's
sessions. Live, they come at a steady rate around the clock, 4% of the busiest
hour's.

Their page views carry `$bot` and `$bot_reason`, and `$crawler_category` and
`$crawler_company` when `crawler.Match` knows the user agent, as ingest's bot
tagging sets them. Board 2's "Crawler visits, by bot" splits them by
`$bot_reason`, four and Others.

### Growth

Answers and the AI visit share grow about 8% a month until the demo project's
create time, then hold. Every rebuild therefore shows the rise, and live traffic
levels off.

### History

Crawler requests have no users and no profiles, so they don't need the human
backfill. On every start, once the human backfill step is done, the worker:

1. Finds the earliest `crawler_request` in the project, or takes now when there
   is none.
2. Walks back from that day to the start of the six-month window, one UTC day per
   insert. Each day's requests come from a random source seeded by the project
   and the day, with event ids derived the same way, so a day made twice is the
   same rows.
3. Starts live traffic, which adds crawler requests from then on.

Each day is one insert, so a run that dies part-way leaves whole days, and the
next start carries on from the earliest of them. A restart never repeats a day
or skips one.

The human backfill's check counts every event but crawler requests, so their
backfill can't make a human one look done or half-done. `pug seed` runs the same
step last, after the profiles, so a failure there can't leave events without
profiles.

A project whose history was written without crawler requests therefore gets six
months of them on the worker's next start, with no rebuild. The AI visit backfill
runs after both, since it needs the human backfill's profiles.

### What it shows

| Beat | Where it shows |
|---|---|
| AI answers grow about 8% a month, faster than the shop | The Answers tile and chart |
| Answers follow the shoppers' day | The Answers chart, hour by hour |
| Search engines and SEO tools crawl around the clock | The Search and SEO tiles |
| Training crawlers come in bursts, each on its own cycle | The Training tile and chart |
| The pages AI reads are the pages it sends shoppers to | Pages, Answered from; Visits from AI, Landing pages |
| Some requests borrow Googlebot's and GPTBot's names | The impostor notes under the crawler table |
| AI crawlers ask for an `/llms.txt` the store doesn't have; old links still reach a retired product | Errors column, Problems tab |
| A training burst overloads the store | 503s in Problems on burst days |

### Tests

1. Every demo user agent matches its row through `crawler.Match`, and the list
   covers all five purposes.
2. A demo crawler request has the properties the handler's
   `TestCrawlerRequestIsStored` expects of the same request, field for field, as
   `applyAttribution`'s test mirrors the handler's, and ingest's session id.
3. A crawler request fails only for the reasons in "Failures", and two weeks
   hold all four, about 1.5% of requests.
4. A backfill stopped part-way and run again ends with exactly the rows of one
   that wasn't stopped, in memory and on ClickHouse. The AI visit backfill
   writes each day once, gives a day of 2,000 web sessions about 60 visits, and
   uses no user without a profile.
5. Each AI source books to AI Assistants through `attribution.Derive`.
6. No `botProfiles` user agent belongs to OpenAI, Anthropic or Perplexity.
7. On a seeded project, the last 24 hours hold answers, search, training and seo
   requests, a `failed` verdict, and AI Assistants sessions.

## Rebuilding the demo

The worker writes the history once, when the demo project has no events. Events
carry random ids, so writing it again would add to what is there, and the purge
refuses a live project. So the way to replace the data is to delete the project.

The demo project is the demo org's oldest live one, for both the seeder and
`DemoSignIn`. When the org has none, the worker creates one and backfills it.

By hand, at a quiet hour:

1. Check that the demo org has no other live project, or the oldest one left
   becomes the demo.
2. Delete the demo project, whose id `DemoSignIn` returns:
   `pug projects delete <demo project id> --actor <you>`.
3. Right away, restart the worker, or roll out its new version. The old one writes
   to the deleted project until it stops.
4. The demo is down until the new project exists. Its boards then fill in while the
   backfill runs.
5. If the backfill is interrupted, delete the new project the same way and restart
   the worker.

An hour after the delete, `pug cron purge` starts to erase the old project.

A release that renames or drops a board needs a rebuild. Roll it out to the worker
in step 3 and not before: on the old project it would add the new board beside the
old one.

Side effects:

1. The project id changes, so links to pages inside the demo stop resolving.
2. Open demo tabs fail until they reload.
3. The demo org's usage counts both projects for the current period, because
   deletion keeps usage. The demo org is not billed.
4. Purging the old project rewrites every ClickHouse part that holds its rows, so
   expect some minutes of merge load.
5. Boards and notes that somebody added to the old project by hand go with it.

Locally, `pug seed` drops both databases' tables and starts again. With
`--no-reset` it keeps them, and clears the demo project's profiles and its rows in
`events`. The rollups and the activity states still count the old rows.

## Tests

1. **Boards.** Every tile's query is valid for its board's window and can be
   stored. The tiles fit the app's 72-column grid and don't overlap. Each tile
   reads only events, properties and values that the generator writes. No test
   runs the queries, so a tile can pass them all and still look wrong.
2. **Generator.** People and episodes are the same in every run. A session stays
   within its person's time in the shop and never reaches into the future. Carts,
   orders and trials keep their ids and amounts. People sign up once, and trials
   convert once, a restart included. Notes follow the episodes.
3. **Rebuild.** A deleted demo project gets a new one in the demo org, which can
   seed its profiles before the purge runs, and later seeds keep it.
