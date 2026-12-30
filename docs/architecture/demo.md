# Demo

The public demo (demo.pug.sh) is where most people see Pug first. Its job is to
show every capability Pug renders, on data that reads like a real shop.

The shop is "Pug & Pals", a dog supply store whose shoppers are the dogs. It has a
web store, iOS and Android apps, and a paid Club. `pug worker demo` makes all of
it: the project, five boards, three goals, six months of history, three ideas, and
then live traffic. It runs only while `PUG_DEMO_ENABLED` is on. `pug seed` makes the
same shop once, for local work, and adds no live traffic.

A database that got its demo from an earlier version keeps it until somebody has
it rebuilt. This page is about the new one, but for its section
["The old demo"](#the-old-demo).

## Principles

1. **One question per tile, in the shop's words.** The title asks or answers it
   ("Which channels convert?"). The description names the Pug feature in one
   line.
2. **One hero per board.** Across the boards, every chart Pug draws well appears
   at least once.
3. **A story you can read in five seconds.** A sale, an evening without the shop,
   an app update that crashes.
4. **Legible at a glance.** At most 5 series drawn per chart (4 plus Others). Money
   in dollars. Only the cohort table scrolls.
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
8. **It ages well.** Windows are relative to now, the calendar goes round, and one
   script makes both the history and the live traffic, so the boards look the same
   next month.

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
| Sunburst | 1 | a total by two or more properties, each part split by the next | numbers that don't add up, such as users |
| Ranked list | 6 | a leaderboard (top K) | more than two per board: every top K draws the same list, whatever its view |
| Map | 3 | a geography that differs from the other maps | two maps with the same story: every map draws in the theme's one hue |
| Funnel | 4 | conversion, with step timing | see "Funnels" |
| Sankey | 1 | paths through the store | see "Sankey" |
| Cohort table | 1 | retention | anything but full width |
| Value table | 1 | lifetime value: what people have spent within so many days of joining | under 42 columns wide, where a small laptop cuts off the last rows; ranges close together or past 30 days, where a total can fall from one column to the next |
| **Total** | **43** | plus 5 explainers | |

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
| 2. Marketing & channels | lines, funnel, value table, map, KPI, sunburst, area, stacked bars | Newsletter signups (teal) |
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
| Sunburst | 2 |
| Map | 1, 2, 5 |
| KPI with prior-period delta, thresholds, money and durations | all |
| Top K by property, by user with profile; the Others row; a numeric average | 1, 3, 4, 5 |
| Funnel, unsplit and split, with conversion window and step timing | 2, 3, 4, 5 |
| Retention cohorts | 4 |
| Lifetime value | 2 |
| User flow (Sankey) | 3 |
| Count, unique users, sum, average | 1, 4 |
| Sessions | 2 |
| Auto, custom and profile filters; IN, BETWEEN | 2, 4 |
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
stays until somebody deletes it.

Each explainer's closing line teaches a different platform fact:

| Board | Closing line teaches |
|---|---|
| 1 | Every number is computed from raw events in ClickHouse. There is no warehouse. |
| 2 | Attribution and bot tagging happen at ingest, with no extra code. |
| 3 | Page views, clicks and rage clicks are captured automatically. |
| 4 | Anonymous visits join the profile at signup. |
| 5 | Pug doesn't send the pushes. The shop does, with its own service, and its app reports them. |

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
┌ explainer ─────┐┌ Visits by channel ────────────────────────┐
│                ││ 5 lines, a bump at each sale              │
└────────────────┘└───────────────────────────────────────────┘
┌ Which channels convert ───────────────────────────────────┐
│ funnel split by channel: four of them, and a list of all  │
└───────────────────────────────────────────────────────────┘
┌ What a new visitor is worth ─┐┌ Where paid visitors are ──┐
│ value table, by channel      ││ map                       │
└──────────────────────────────┘└───────────────────────────┘
┌ Paid visits ─┐┌ Visits by channel and campaign ────────────┐
│ KPI, delta   ││ sunburst                                   │
└──────────────┘└────────────────────────────────────────────┘
┌ Newsletter ──┐┌ Crawler visits, by bot ────────────────────┐
│ area, teal   ││ stacked bars, include bots on              │
└──────────────┘└────────────────────────────────────────────┘
```

| Tile | Query | View |
|---|---|---|
| Visits by channel | Trends: sessions with a `page_view` by `$channel`, limit 4 and Others | Lines (hero) |
| Which channels convert | Funnel: `page_view`, `add_to_cart`, `purchase` within 1 day, by `$channel`, limit 6 and Others | Funnel, split seven ways |
| What a new visitor is worth | Retention: people by their first `page_view` ever, and the sum of `amount` on `purchase` per person on day 0, within 7 days and within 30, by `$channel` | Value table |
| Where paid visitors come from | Map: unique users of `page_view` where `$channel` IN the paid channels | Map |
| Visits from paid channels | Trends: sessions with a `page_view` where `$channel` IN the paid channels | KPI, compare |
| Visits by channel and campaign | Trends: sessions with a `page_view` by `$channel`, and within each by `$utmCampaign` | Sunburst |
| Newsletter signups | Trends: count of `form_submit` where `formName` is pupdates | Area |
| Crawler visits, by bot | Trends: count of `page_view` by `$bot_reason`, include bots on, `$bot` is true, limit 4 and Others | Stacked bars |

"What a new visitor is worth" shows every channel. With a limit, Email would often be in Others: few new
visitors come by it, but they usually spend the most. A column counts only people whose days are over, so
each one is about other people. To know somebody's first page view, the tile's query reads all of the demo's
history, and takes longer as the demo gets older
([retention-options.md](retention-options.md#what-first-time-ever-costs)).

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
4. **Sessions walk a real path.** A web session follows one of about two dozen
   journeys, such as browsing, searching or checking out, and every change of page
   sends a page view.
5. **Four hops, full width, 32 rows tall.** Each column needs about 170px, so a
   five-column Sankey at two-thirds width scrolls sideways. `max_nodes` is 10, the
   size of the vocabulary, so no "Others" node appears.

| Labels (`page_type`) | Where sessions start |
|---|---|
| Home, Collections, Product, Search, Cart, Checkout, Confirmation, Guide, Club, Account | Home, Product (ads, social), Collections (email), Guide (organic search), Search (direct) |

One Sankey is enough, so the app board does without.

### Funnels

A funnel with no breakdown colours each step by its event's family: navigation is
blue, search violet, commerce green, push pink, app indigo, billing gold, auth
slate. A split funnel draws one colour per series from the breakdown palette. So:

1. **An unsplit funnel crosses at least three families.** An all-commerce one,
   such as the checkout, would draw four greens.
2. **A funnel split by channel starts with any page view.** It counts a person
   under their first event of any step. With a filter on the page view, that can be
   an earlier purchase, which has no campaign on most websites. The app draws the
   first four parts, two to a row, Others first and then by name, and lists them all
   below.
3. **No funnel ends near zero.**
4. **Room for the series list.** Six channels and Others need 60 rows, or the list
   is cut off.

| Funnel | Steps | Colours |
|---|---|---|
| Which channels convert (2) | split by `$channel`, six channels and Others | indigo, yellow, fuchsia, grey |
| Search to order (3) | `page_view`, `search`, `add_to_cart`, `purchase` | blue, violet, emerald, green |
| From Club page to paid plan (4) | Club `page_view`, `trial_started`, `subscription_started`, `invoice_paid` | blue, yellow, gold, green |
| Push to purchase (5) | `notification_received`, `notification_clicked`, `app_open`, `purchase` | pink, pink, indigo, green |

Three of the four colour each step. The split one gives each channel its own
colour, because comparing channels is its point.

## Data

One script, `internal/app/seed/clickhouse/script.go`, makes the history and the
live traffic. Who comes, what they do and what goes well or wrong all follow from
the project's id, the start of its history and the time. So whoever plays the
script writes the same events with the same ids. From one run to the next it only
needs two times: when the history starts, and up to when it is written. The events go
straight to ClickHouse, without NATS.

### People and visits

`people.go` works out everybody's visits, from the day they first come on.

- **Who comes.** At the start 225 people a day come for the first time. That grows
  by 7% a month for a year and by 1% after it, so a demo that runs for years
  doesn't outgrow its server. Everybody has a city, and one device or two. Four in
  five stop coming within some weeks, and the others stay for up to 400 days.
- **Why they come.** Each channel brings its share of the visitors, and each has
  its own share who sign up or order something: 14 in 100 of the newsletter's
  first visitors sign up, but 3 or 4 of paid social's. Ads run in four countries,
  and the app is popular in India, Brazil and Indonesia.
- **What they do.** A visit follows one journey, such as browsing or a checkout.
  A checkout carries one cart from the product page to the order, with the same
  ids and amounts. A later visit can pick up a cart that was left, and a refund
  names a real order. Every web event keeps the landing referrer, as a single-page
  store's `document.referrer` does, so `$channel` holds for the whole session.
- **Who comes back.** Whoever signed up does so more often. So does whoever saves a
  product on their first visit, however keen they are otherwise. That habit is
  there to be found.
- **Profiles.** Whoever signs up gets one, written again when they join the Club.
  Everybody else stays an anonymous visitor.
- **The Club.** Somebody tries it once in their life. 45% of the trials are paid
  for a week later.

The six months of a new demo's history are about 2.7 million events. Its last 30
days hold about 19,000 people, 2,900 sign-ups, 2,500 orders and 420,000 events, a
quarter of them crawler requests.

### The calendar

`calendar.go` says what happens in the shop. It goes round every 30 days, as long
as the boards' window, so a board always shows one sale. The days, their order and
their sizes differ from one round to the next.

| What | How often | Where it shows | Who notes it |
|---|---|---|---|
| A five-day sale, with 1.2 to 1.7 times the traffic and more than twice the orders | every round | Revenue by category, Visits by channel, Visits from paid channels, Visits by channel and campaign | The owner the sale, pug a best day |
| A website sends hundreds of people within three days: a dog blog, YouTube, a newsletter or Reddit | once or twice a round | Visits by channel | Pug, with how many of them reached each goal |
| A new product, for a week on the front page and on the app's first screen. A push tells the app's people about it | every round | Push opens, Push to purchase | Pug, as a new page and as new content in the app |
| An app update, which people install over some days | every round | App version adoption | Pug |
| An update that crashes, until the next one two days later | every third round | Crashes per day, Top errors | The owner |
| Card payments fail on the website for most of a day | every third round | Orders by platform, Top errors | The owner |
| The shop is down for about six hours | every third round | Visitors per day | The owner |
| No ads for two days | every second round | Visits by channel, Visits from paid channels | The owner |

The shop is never down for longer, since whoever opened the demo just then would
find it dead. Beside the calendar there is a week, whose Saturday has a seventh
more traffic than its Tuesday, and people's own day: hardly anybody comes at 4 in
the morning where they live.

### Notes

The demo's owner, Biscuit, notes what a team knows by itself: each sale on its
first day, and each bad day once it is over (`Script.Notes`). A note is written once,
when its time has come, so one that somebody removes stays removed.

Pug writes the others, by the rules it has for every project
([notes-pass.md](notes-pass.md)). Its jobs only judge today and yesterday, so while
the worker writes the history it stops after each day, and pug looks at that day as it
would have that night (`notes.Service.Look`, `releases.Service.LookAtApps`). The
script itself never writes one of pug's notes. In the history every kind of note is
on, whatever the settings of `pug cron notes` say. After it that job writes them, if
it runs and its settings are on.

Sales are in the Campaign category and bad days in Incident, so `explain_change` can
offer them as a possible cause. It leaves the days of an incident out of its
comparison ([findings.md](findings.md)).

### Goals

The project gets three: "Sign up", "Try the Pug Club" and "Place an order". They are
added once, before the first event, so somebody can change or remove them.

### Ideas

The owner has three ideas about the shop, and `pug cron ideas` tests them
([ideas.md](ideas.md)):

| The idea | What the test says |
|---|---|
| Whoever saves a product on the first day comes back in the second week | It holds up. The script has it so |
| Whoever reads a help article on the first day comes back in the second week | It makes no difference |
| Whoever starts a product's video places an order on the same day | It goes the other way |

They are written down once the project is finished, so that no test ever looks at a
part of the history. A demo that was finished without them gets them when the worker
starts, and one that somebody removes stays removed. If they can't be written, the demo
plays without them and the next start tries again. After `pug seed` they are untested
until somebody runs that job.

### How it is written

- **By one process at a time.** Whoever writes the demo holds a Postgres advisory
  lock: `pug worker demo`, `pug dev` and `pug seed`. A second worker says so in its
  log and tries again every 30 seconds, and `pug seed` ends. The lock lasts as long
  as a connection of its own, which is checked before every insert, or every 5 seconds
  for an old demo. So there can be no pooler in transaction mode between the worker and
  Postgres. The goals, the owner's notes and ideas, the two times and the finish go
  through that connection too, so nobody writes them without the lock.
- **Each event once.** An insert holds six hours of the script at most. Once it is
  stored, the worker saves how far the demo is written (`demo.written.<project id>` in
  `cron_state`). ClickHouse can have a part of the next insert, if that one failed, so
  whoever goes on reads which events are there from that time on and leaves them out.
- **Nothing late.** A worker can lose its lock while an insert is on its way. Each
  insert has 30 seconds, and whoever takes the lock of a demo that somebody has begun
  waits 40 before it reads anything.
- **Without gaps.** After an outage the worker first writes what happened meanwhile.
  It starts over by itself 30 seconds after any error.
- **Without the releases job.** Pug skips a look at an app that is older than its last
  one, and the build looks at past days. So `pug cron releases` leaves a demo out until
  it is finished.

Four things need a hand:

1. **An outage of two days or more.** Pug may have noted that hardly anybody came.
   The events are there afterwards, but the note stays until somebody deletes it.
2. **A release that changes the script, or brings new rules for a time zone,** after an
   insert that failed halfway. What that one stored, six hours of events at most, can be
   there twice then.
3. **An insert that stored its events and not their rows in the rollups.** The next
   one finds the events and leaves them out, so charts stay up to six hours short.
4. **A ClickHouse that lost events, beside a Postgres that didn't.** The worker goes on
   from the time it saved. Delete the project, and it builds the demo again.

### Where it is simpler than a real shop

| What | Where you notice |
|---|---|
| Most pushes get opened | Push opens, Push to purchase |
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

Its `crawler_request` events go straight to ClickHouse like the rest of its
traffic. Each is built the way the events handler's `asCrawlerEvent` does it, as
`botTag` and `applyAttribution` follow ingest elsewhere:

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
properties. Crawler ids never get a profile. Crawler requests count toward the
demo org's usage like any event, and the demo org isn't billed.

### The crawlers

25 crawlers, about 3,200 requests on a day without a burst. The crawler table
lists the top 20, so it ends in an "Other crawlers" row.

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
| answers | Follows the shoppers' day and week, since a person asked for each one. Grows about 8% a month (see "Growth"). |
| search, seo, other | Flat around the clock, with some noise from hour to hour. |
| training | A low steady rate, plus bursts. Each training crawler returns on its own cycle, anchored to `userJoinEpoch`, and makes about 1,200 extra requests over six hours: meta-externalagent every 9 days, Bytespider every 11, GPTBot every 16, ClaudeBot every 23, CCBot every 30. That is a burst about every three days. |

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

About 3% of people's first visits to the website come from an AI product, and 1% of
their later ones. They begin 40 days into the history, so the first of them is news
there, which pug notes. They go through the real `attribution.Derive`, which books
them to the AI Assistants channel:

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
ClaudeBot and PerplexityBot are not among them. One comes along with 3 in 100
visits.

Their page views carry `$bot` and `$bot_reason`, and `$crawler_category` and
`$crawler_company` when `crawler.Match` knows the user agent, as ingest's bot
tagging sets them. Board 2's "Crawler visits, by bot" splits them by
`$bot_reason`, four and Others.

### Growth

Answers and the AI visit share grow about 8% a month for the first 180 days of the
history, then hold. So a new demo shows the rise, and live traffic levels off.

Each UTC day's crawler requests come from a random source seeded by the project and
the day, with event ids derived the same way.

### What it shows

| Beat | Where it shows |
|---|---|
| AI answers grow about 8% a month | The Answers tile and chart |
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
4. Each AI source books to AI Assistants through `attribution.Derive`.
5. No `botProfiles` user agent belongs to OpenAI, Anthropic or Perplexity.
6. The last 24 hours hold answers, search, training and seo requests, a `failed`
   verdict, and AI Assistants sessions.

## Rebuilding the demo

The demo is one project in the demo's org: a finished one, else the one that is
being built, else an old one. Visitors get the org's oldest live project
(`DemoSignIn`), and the app shows them no other.

### In place of an old demo

A release changes nothing by itself: the worker goes on with the old demo until
`PUG_DEMO_REBUILD_ENABLED` is on. Then it builds the new one beside it.

1. It creates the project "Pug & Pals (being built)" and adds the goals. From then on
   the old demo gets no new traffic. Visitors still get it, and don't see the new one.
2. It writes the history day by day, with pug's look at each. After each day it rests
   for as long as the day took, so that other projects' queries get their turn. Its
   log has a line for every ten days. A restart goes on where it stopped.
3. At the very end the project gets its name, and the start of its history as its
   creation time. Pug's jobs judge nothing before a project's creation, so they never
   see a history that is written in part. If the old demo was created after that start,
   the new project is now the oldest one, so visitors get it, also those who were in the
   old demo before. A tab that is open in the old one stays there until it reloads.

Don't rename the project while it is being built. The worker knows it by its name.

Then look at it, and by hand:

- **To keep it,** delete the old one at a quiet hour:
  `pug projects delete <project id> --actor <who>`. The worker logged this line with the
  id when it created the new project. An hour later `pug cron purge` starts to erase the
  old one's events. An old demo from before the new one's history is still the oldest
  project, so visitors only get the new one after this. To look at it before, sign in
  as `admin@pug.example`, the org's admin. That account exists only once the worker, or
  `pug seed --no-reset`, has started with `PUG_DEMO_ADMIN_PASSWORD` set
  ([Development setup](../development.md#4-seed-demo-data-and-the-admin)).
- **To go back,** turn the setting off first, and then delete the new project. The worker
  goes on with the old one within a minute. The other way round it would begin to build
  another.

While a new demo exists, don't run an earlier version of the worker, which takes the
org's oldest project for its own old demo. If a release has to go back, stop the worker
until the next one.

### In place of a new demo

There is no way to build a second new demo beside the first. Delete the project. The
worker notices within seconds and starts to build another half a minute later, which
visitors see while it is being written. With an old demo still there it is as above.

### What comes with it

1. The project id changes. A visitor's link to a page of the old demo opens the same
   page in the new one, or the list if it names a board or a person, whose ids are
   only in the old one.
2. Tabs that are open in a deleted demo fail until they reload.
3. The demo org's usage counts both projects for the current period, because
   deletion keeps usage. The demo org is not billed.
4. Purging the old project rewrites every ClickHouse part that holds its rows, so
   expect some minutes of merge load.
5. Boards and notes that somebody added to the old project by hand go with it.

### Locally

`pug seed` drops both databases' tables and builds the demo again. It writes two months
of history, enough for any 30 days and the 30 before them. `--months` makes that 1 to 6.
With `--no-reset` it deletes nothing. It brings the demo up to now, or builds the new
one beside an old one.

## The old demo

A demo from an earlier version is one whose events have random ids, so nobody can tell
which of them are stored. The worker goes on with it as before, with the generator that
made it (`live.go`, `episodes.go`, `ai_visits.go`, `demo_users.go`). It plays random
sessions of 10,000 people, with a sale and a push day every six weeks and an app release
every eight. It has no goals, and all its notes are the owner's.

These settings are for the old demo only: `PUG_DEMO_PEAK_SESSIONS_PER_MIN`,
`PUG_DEMO_SEED_COUNT` and `PUG_DEMO_SEED_BATCH`. demo.pug.sh has the new demo, so they
and the generator can go.

## Tests

1. **Boards.** Every tile's query is valid for its board's window and can be
   stored. The tiles fit the app's 72-column grid and don't overlap. Each tile
   reads only events, properties and values that the demo writes. No test
   runs the queries, so a tile can pass them all and still look wrong.
2. **The script.** It gives the same events whether it is played at once, in pieces or
   from the middle. Each kind of day shows in the numbers, and no text of a note comes
   back within 150 days. Carts, orders and trials keep their ids and amounts. No 30
   days bring much less revenue than the 30 before.
3. **Writing it.** After an insert that was stored in part, a stop in the middle of the
   history or a lost lock, whoever goes on stores every event once, also when an insert
   of the one before arrives late. Events that somebody else sends to the project change
   nothing. The old demo's worker ends without its lock, and the next one goes on.
4. **The build.** Visitors get the old demo until the new one is finished. What
   somebody removes while it is being built stays removed. Pug's notes are what its
   rules say, and its jobs add none afterwards.
