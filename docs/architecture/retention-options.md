# Retention options

Retention says who came back, and what people have done since they joined, such as what they paid (lifetime
value, LTV). [insights.md](insights.md#retention-insight) says how both work. This document has the options
that go with them, each with a request and its answer:

| # | Option | The question it answers | Asked with |
|---|---|---|---|
| 1 | [Return on ad spend (ROAS)](#1-return-on-ad-spend) | How much of the money spent to get these people have they brought in? | `RETURN_ON_SPEND` and `retention_spend` |
| 2 | [LTV of paying users](#2-ltv-of-paying-users) | What has somebody who pays paid so far? | `PER_CONVERTED_PERSON` |
| 3 | [On or after](#3-on-or-after) | How many came back on day 7 or later? | `CAME_BACK_ON_OR_AFTER` |
| 4 | [First time ever](#4-first-time-ever) | The same questions, about people who are really new | `retention_join` |
| 5 | [24-hour days and day ranges](#5-24-hour-days-and-day-ranges) | How many came back within 24 hours of joining, or on days 4 to 7? | `retention_rolling_days`, `retention_day_ranges` |

## The request

These fields of `InsightQuerySpec` ask for them. The number after `//` is the option's.

```proto
enum RetentionMeasure {
  RETENTION_MEASURE_UNSPECIFIED = 0;
  RETENTION_MEASURE_CAME_BACK = 1;
  RETENTION_MEASURE_PER_PERSON = 2;
  RETENTION_MEASURE_TOTAL = 3;
  RETENTION_MEASURE_RETURN_ON_SPEND = 4;        // 1
  RETENTION_MEASURE_PER_CONVERTED_PERSON = 5;   // 2
  RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER = 6;  // 3
}

message RetentionSpend {                        // 1
  common.v1.EventFilter event = 1;              // a kind or a filter, and no filter by a profile property
  string amount_property = 2;                   // needed
  repeated string breakdown_properties = 3;     // one for each of spec.breakdowns
}

enum RetentionJoin {                            // 4
  RETENTION_JOIN_UNSPECIFIED = 0;               // means FIRST_IN_RANGE
  RETENTION_JOIN_FIRST_IN_RANGE = 1;
  RETENTION_JOIN_FIRST_EVER = 2;
}

message RetentionDayRange {                     // 5
  int32 first_day = 1;                          // 0 is the day they joined
  int32 last_day = 2;                           // included, at most 730
}

message InsightQuerySpec {
  RetentionMeasure retention_measure = 16;
  RetentionSpend retention_spend = 17;          // 1
  RetentionJoin retention_join = 18;            // 4
  bool retention_rolling_days = 19;             // 5
  repeated RetentionDayRange retention_day_ranges = 20;  // 5, at most 20
}
```

"Converted" is the funnel's word. It covers a first purchase and also a first upload, for example.

What goes with what. Anything else is refused, and so are these fields on any other insight:

| `retention_measure` | `events[1]` | Its aggregation | `retention_spend` | 24-hour days | Day ranges |
|---|---|---|---|---|---|
| `CAME_BACK` | optional | not read, but `SUM` is refused | no | yes | yes |
| `PER_PERSON`, `TOTAL` | needed | `TOTAL`, `UNIQUE_USERS` or `SUM` | no | yes | yes |
| `RETURN_ON_SPEND` | needed | `SUM` | needed | yes | yes |
| `PER_CONVERTED_PERSON` | needed | `TOTAL` or `SUM` | no | yes | yes |
| `CAME_BACK_ON_OR_AFTER` | optional | not read, but `SUM` is refused | no | yes | no |

- No measure means `CAME_BACK`.
- `retention_join` goes with all of them.
- `PER_CONVERTED_PERSON` refuses `UNIQUE_USERS`, which would always say 100%.
- `CAME_BACK_ON_OR_AFTER` refuses day ranges, since a range already has an end.
- Every measure but `CAME_BACK` works by hour, day, week and month, not by minute.
- 24-hour days need `GRANULARITY_DAY`. With day ranges, 24-hour or not, rows can be days, weeks or months.
- A board has one granularity for all its tiles. Where a tile's option doesn't go with it, such as 24-hour
  days on a board by week, `QueryDashboard` gives that tile an `error_message` and the others their answers.
- **An app that doesn't know an option loses it.** It drops a field it doesn't know when it reads a tile, and
  the next save of that board stores the tile without it.

## The answer

It has these fields for them, beside those that [insights.md](insights.md#retention-insight) lists:

```proto
message RetentionResult {
  repeated string spend_currency_codes = 5;       // 1, as currency_codes, of the spend
  int64 skipped_spend_event_count = 6;            // 1, spend events without a number
}

message RetentionCohort {
  double spend = 5;                               // 1, 0 without any
  repeated int64 converted_person_counts = 6;     // 2, who had done it by the end of the n-th bucket
}

message RetentionOverall {
  double spend = 4;                               // 1, of every cohort in the row
  repeated double mature_spends = 5;              // 1, what values[n] is divided by
  repeated int64 converted_person_counts = 6;     // 2, the same, over the cohorts old enough
}
```

### Two sets of rules

What a cohort has says which rules its numbers follow.

| | `points` | `values` |
|---|---|---|
| Used by | `CAME_BACK` | every other measure, and `CAME_BACK` with 24-hour days or day ranges |
| What counts | what people did within `time_range` | what they did until now, past the range too |
| `filter_groups` | apply to both events | pick people by their first event |
| A missing number | is 0 | isn't over yet, or with `RETURN_ON_SPEND` had no spend |
| `overall` | no | yes |

With 24-hour days or day ranges, `CAME_BACK` follows the rules of `values`. By those of `points`, days 8 to
14 would be missing for everybody who joined in the last two weeks of the time range.

In the examples, field names are as in the proto, which is how an assistant sends and gets them. The app's
types have the same names in camel case. Fractions are rounded, most empty fields are left out, and `int64`
numbers are written without the quotes they have in JSON.

## 1. Return on ad spend

What the people who joined on a day have brought in by the end of each day since, as a percentage of what
was spent that day. The spend is an event the project sends, such as `ad_spend` with an amount per campaign
and day.

Two people signed up on January 1. One of them paid $10 that day and $4 the next. A third signed up on
January 2. Ads cost $20 on January 1 and $10 on January 2.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_RETENTION",
    "events": [
      {"event": {"kind": "sign_up"}},
      {"event": {"kind": "purchase"}, "aggregation": "AGGREGATION_TYPE_SUM", "aggregation_property": "amount"}
    ],
    "retention_measure": "RETENTION_MEASURE_RETURN_ON_SPEND",
    "retention_spend": {"event": {"kind": "ad_spend"}, "amount_property": "amount"}
  },
  "time_range": {"from": "2026-01-01T00:00:00Z", "to": "2026-01-04T00:00:00Z"},
  "granularity": "GRANULARITY_DAY"
}
```

The answer at noon on January 3:

```json
{
  "retention": {
    "overall": {"person_count": 3, "spend": 30, "values": [33.33, 70], "mature_spends": [30, 20], "mature_person_counts": [3, 2]},
    "series": [
      {
        "overall": {"person_count": 3, "spend": 30, "values": [33.33, 70], "mature_spends": [30, 20], "mature_person_counts": [3, 2]},
        "cohorts": [
          {"cohort": "2026-01-01T00:00:00Z", "cohort_size": 2, "spend": 20, "values": [50, 70]},
          {"cohort": "2026-01-02T00:00:00Z", "cohort_size": 1, "spend": 10, "values": [0]}
        ]
      }
    ],
    "currency_codes": ["USD"],
    "spend_currency_codes": ["USD"],
    "skipped_event_count": 0,
    "skipped_spend_event_count": 0
  }
}
```

| | People | Spend | +0 | +1 |
|---|---|---|---|---|
| Overall | 3 | $30 | 33.33% | 70% |
| January 1 | 2 | $20 | 50% | 70% |
| January 2 | 1 | $10 | 0% | |

### By campaign

Here the sign-ups have `$utmCampaign`, which on most websites they don't
([below](#where-somebodys-campaign-is)), and the spend has `campaign`. A fourth person signed up on January
1 without a campaign and paid $30 that day. The spec also gets:

```json
{
  "breakdowns": [{"property": "$utmCampaign"}],
  "retention_spend": {"event": {"kind": "ad_spend"}, "amount_property": "amount", "breakdown_properties": ["campaign"]}
}
```

```json
{
  "retention": {
    "overall": {"person_count": 4, "spend": 30, "values": [33.33, 70], "mature_spends": [30, 20], "mature_person_counts": [3, 2]},
    "series": [
      {
        "breakdown": {"$utmCampaign": "spring"},
        "overall": {"person_count": 2, "spend": 20, "values": [50, 70], "mature_spends": [20, 20], "mature_person_counts": [2, 2]},
        "cohorts": [{"cohort": "2026-01-01T00:00:00Z", "cohort_size": 2, "spend": 20, "values": [50, 70]}]
      },
      {
        "breakdown": {"$utmCampaign": "summer"},
        "overall": {"person_count": 1, "spend": 10, "values": [0], "mature_spends": [10], "mature_person_counts": [1]},
        "cohorts": [{"cohort": "2026-01-02T00:00:00Z", "cohort_size": 1, "spend": 10, "values": [0]}]
      },
      {
        "breakdown": {"$utmCampaign": ""},
        "overall": {"person_count": 1, "spend": 0, "values": [], "mature_spends": [], "mature_person_counts": []},
        "cohorts": [{"cohort": "2026-01-01T00:00:00Z", "cohort_size": 1, "spend": 0, "values": []}]
      }
    ],
    "currency_codes": ["USD"],
    "spend_currency_codes": ["USD"],
    "skipped_event_count": 0,
    "skipped_spend_event_count": 0
  }
}
```

The $30 of the person without a campaign is in no value. Without the breakdown pug can't tell that no ad
brought them, and January 1 would read 200% and 220%. So without a breakdown, filter the sign-ups to those
that ads brought.

### Where somebody's campaign is

**On most websites the sign-up has no campaign.** An event has `$utmCampaign` only while the page's address
has it, which is mostly the page somebody lands on. A table that starts with `signup` then says 0% for a
campaign that brought people who pay. So start with `page_view`. Pug knows that the visitor and the customer
are one person once the site has identified them.

| Who joins | `events[0]` | `retention_join` |
|---|---|---|
| New visitors, by the campaign of their first visit (recommended) | `page_view` | `FIRST_EVER` |
| Everybody who came through a campaign, also customers who click an ad | `page_view` where `$utmCampaign` is set | left out |

- **Pug has to recognize the visitor later on.** That takes their consent to tracking, and
  `crossSubdomainTracking` in the web SDK if they land on one subdomain and sign up on another. What the
  others pay is missing while the spend on them isn't, so ROAS reads too low.
- **Pug's app and server SDKs send no campaign.** There the project puts it on the sign-up, as a property of
  its own such as `campaign`.

### Rules

- **Spend counts once**, however many people signed up, and is the same under every column of a row.
- **Without spend there is no value.** `spend` is then 0 and `values` is empty. Spend below 0 gives no value
  either, so a correction belongs on the day it corrects.
- **A row can have spend and nobody in it.** It has `cohort_size` 0 and a 0 for each bucket that is over.
  Without it, the overall row would look better than it is.
- **The overall row** is all revenue over all spend of the cohorts that have spend and are old enough.
  "Cohort" here means a bucket together with its breakdown values. Pug checks it before it merges small
  groups into `$others`, so revenue without spend isn't hidden there either.
- **`person_count`** is everybody who joined, and `mature_person_counts` only people in cohorts with spend.
  So a client can't say of the rest that they joined too recently: there may be no spend on them.
- **Groups** are ranked by spend, then by people. A campaign that costs a lot and brings nobody is the one
  to see.
- **It is a percentage**, as every share in a retention answer is. A client can draw 140 as 1.4x.
- **Every breakdown needs the spend's name for it**, in `breakdown_properties`, also when it is the same one.
  Pug refuses a request without it: all spend would land in the group without a campaign, and nothing would
  say so. The names mostly differ, since a project on an SDK can't start its own properties with `$`. The
  values have to be the same text.
- **`filter_groups` don't apply to spend.** They pick people by their first event, and a spend event rarely
  has the same properties. With `$country` is India, the table has India's sign-ups over the whole world's
  spend, so ROAS reads too low, and a client has to say so. Spend has filters of its own.
- **Different currencies:** pug knows no exchange rates and divides the numbers as they are, which says
  nothing for rupees over dollars. `currency_codes` and `spend_currency_codes` list both sides, so a client
  warns unless both have the same single code. To pick one, it filters `events[1]` and
  `retention_spend.event`. Pug can't refuse, since a project may add up an amount it converted itself, such
  as `amount_usd`, on an event whose `currency` says `INR`. Converting them would take exchange rates, and a
  way to get them that also works on a self-hosted server without internet.
- **The time range should start and end with whole buckets.** Spend outside it doesn't count, so half a day
  of sign-ups can meet a whole day of spend.
- **`include_cookieless`** doesn't change the spend, which belongs to nobody. `include_bots` does apply to
  it.

### Late spend

Yesterday's spend often arrives a day late. That is why revenue without spend doesn't count in the overall
row, which would otherwise be too high every morning. Take the same January, but the third person paid $6 on
January 2, and January 2's spend isn't in yet:

| The overall row at +0 | Before it is in | After |
|---|---|---|
| Revenue without spend doesn't count | 50% | 53.33% |
| If it did | 80% | 53.33% |

### Sending spend

Pug has an event of its own for it, `ad_spend`, though `retention_spend` takes any. All of its properties
but `amount` can be left out:

| Property | What it is |
|---|---|
| `amount`, `currency` | what was spent, such as 20 and `USD` |
| `source`, `medium`, `campaign`, `term`, `content` | the same text as in the `utm_source` and so on of the ads' links. The page people land on has them as `$utmSource` and so on |
| `impressions`, `clicks` | how often the ads were shown and clicked |

- **One event for every ad network.** They all report money, impressions and clicks per campaign and day, so
  `source` says whether it was `google` or `facebook`.
- **Only the server SDKs offer it.** What a company spends has no place in an app or on a page, where
  anybody can read it.

What to know when sending it:

- One event per campaign and day is enough, unless the table is by hour. Several add up.
- Its time has to be on the day the money was spent, in the project's time zone. Midnight UTC is still the
  day before in New York.
- It needs a `distinct_id`, as every event does, such as `ads`. Pug lists that id among the people.
- **Sending a day twice counts it twice**, and ad networks correct their numbers for days. An event sent
  again with the same `event_id` and time replaces the first. That takes the HTTP API, since pug's SDKs make
  a new `event_id` for each call. A project on an SDK sends the difference instead, as another event of that
  day, and it can be below 0.
- A correction sent within two minutes, in a batch with exactly the same events, is taken for a repeat and
  dropped.

### What showing ads earns

An app that lives on ads has few purchases to add up. Pug's `ad_impression` is for that: one event for each
ad shown, from the person who saw it. With it as `events[1]`, LTV and ROAS count it as they count purchases.

| Property | What it is |
|---|---|
| `amount`, `currency` | what the ad earned, mostly less than 0.01. The ad SDKs report it for each ad. AdMob on Android does so in millionths, which the app has to divide by 1,000,000 |
| `source` | the ad network the ad came from |
| `format`, `unit`, `placement` | such as `rewarded`, the ad unit, and where in the app it was shown |

- **One chart counts one event**, so an app with purchases and ads makes two. With `PER_PERSON` and with
  ROAS their values can be added up, since both divide by the same people or the same spend. For both in one
  chart, leave the kind of `events[1]` out and filter on a property that only those two events have.
- **Each ad shown is an event**, and counts towards the project's usage like any other.
- It is never suggested as a goal, since it says nothing of what somebody wanted.

### How it works

Spend isn't one of `events`. Those are what people do, and clients walk that list, for example to offer
filters. Spend belongs to nobody.

A second query adds up the spend by bucket, currency and breakdown values. It needs no people, so it doesn't
join them. It reads `events` with `FINAL` for the corrections, over the same time as the sign-ups, and runs
beside the first query. So ROAS takes two of the turns a project has, as session stats with a comparison
does. `groupRetentionTotals` then puts both into the same cohorts.

## 2. LTV of paying users

What people have paid by the end of each day, divided by those who have paid something by then. As in the
first example, but the second person pays $2 on January 2. The spec has no `retention_spend`, and:

```json
{"retention_measure": "RETENTION_MEASURE_PER_CONVERTED_PERSON"}
```

```json
{
  "retention": {
    "overall": {"person_count": 3, "values": [10, 8], "converted_person_counts": [1, 2], "mature_person_counts": [3, 2]},
    "series": [
      {
        "overall": {"person_count": 3, "values": [10, 8], "converted_person_counts": [1, 2], "mature_person_counts": [3, 2]},
        "cohorts": [
          {"cohort": "2026-01-01T00:00:00Z", "cohort_size": 2, "values": [10, 8], "converted_person_counts": [1, 2]},
          {"cohort": "2026-01-02T00:00:00Z", "cohort_size": 1, "values": [0], "converted_person_counts": [0]}
        ]
      }
    ],
    "currency_codes": ["USD"],
    "skipped_event_count": 0
  }
}
```

With `PER_PERSON`, January 1 reads $5 and $8, since the second person counts from the start.

- **It is over those who have paid by then**, not those who paid at any time. Otherwise a number for the
  first day would keep falling as more people pay in later weeks. A day that is over stays as it is.
- **It can fall** from one value to the next: whoever pays a little on a later day lowers the average.
- **Where nobody has done it**, the value and the count are both 0. A client draws no value then.
- **An event without a readable amount** adds nothing and makes nobody a payer. An amount of 0 does, so a
  project that sends free trials as purchases filters on `amount` above 0.
- **With `TOTAL`** it is how often somebody does it who does it at all, such as orders per customer.

The query also returns each person's first event that counts, and `retentionSum.values` divides by those
people.

## 3. On or after

The share of a cohort that came back in the n-th bucket or in any later one. It suits products people don't
use every day. Four people sign up on January 1, which is day 0. Ann opens the app on days 1 and 3, Bob on
day 2, Cy later on day 0, and Di never.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_RETENTION",
    "events": [{"event": {"kind": "sign_up"}}, {"event": {"kind": "app_open"}}],
    "retention_measure": "RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER"
  },
  "time_range": {"from": "2026-01-01T00:00:00Z", "to": "2026-01-02T00:00:00Z"},
  "granularity": "GRANULARITY_DAY"
}
```

The answer at noon on January 5:

```json
{
  "retention": {
    "overall": {"person_count": 4, "values": [75, 50, 50, 25], "mature_person_counts": [4, 4, 4, 4]},
    "series": [
      {
        "overall": {"person_count": 4, "values": [75, 50, 50, 25], "mature_person_counts": [4, 4, 4, 4]},
        "cohorts": [{"cohort": "2026-01-01T00:00:00Z", "cohort_size": 4, "values": [75, 50, 50, 25]}]
      }
    ]
  }
}
```

`CAME_BACK`, asked up to January 5, says 25% for each of the four days.

- **It follows the running totals:** it counts until now, and `filter_groups` pick people by their first
  event. "Or later" has no end, so the end of `time_range` can't be one. It isn't built on `points`, which
  leave out empty buckets.
- **Everything until now counts**, also today and what is past the last column. If Bob opened the app this
  morning, +3 would already say 50%. The other running totals leave today out.
- **It never rises along a row**, except in the overall row, where young cohorts drop out.
- **Older cohorts have had more time to come back**, so compare cohorts of about the same age. For the same
  time for everybody, ask for a day range, such as days 7 to 30.
- **Without `events[1]`** it is `events[0]` again. Everybody has then done it at +0.

The query keeps each person's last event instead of the first, and the code adds up from the end.

## 4. First time ever

Without this option, somebody joins with their first event in `time_range`, even if they did it before. That
suits a sign-up. With an event people repeat, such as opening an app, the regulars join too. With
`FIRST_EVER`, only people join who had never done `events[0]` before.

Ann opened the app in December and on January 1. Bob opened it for the first time on January 1 and again on
January 2.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_RETENTION",
    "events": [{"event": {"kind": "app_open"}}],
    "retention_join": "RETENTION_JOIN_FIRST_EVER"
  },
  "time_range": {"from": "2026-01-01T00:00:00Z", "to": "2026-01-03T00:00:00Z"},
  "granularity": "GRANULARITY_DAY"
}
```

The answer has the same fields as without it, for whichever measure is asked:

```json
{
  "retention": {
    "series": [
      {
        "cohorts": [
          {
            "cohort": "2026-01-01T00:00:00Z",
            "cohort_size": 1,
            "points": [
              {"time": "2026-01-01T00:00:00Z", "value": 100},
              {"time": "2026-01-02T00:00:00Z", "value": 100}
            ]
          }
        ]
      }
    ]
  }
}
```

Without it, the cohort has two people, and January 2 says 50%.

- **A day's cohort is the same in every range that has the whole day.** To keep it so, `filter_groups` look
  at somebody's first time ever and at no later one: whoever first signed up in the US doesn't join India's
  cohort with a second sign-up from there. `events[0]`'s own filters are part of the event, so "first
  purchase over $100" is the first one over $100.
- **It goes by this event**, not by when pug first saw the person. Somebody who visits in December and signs
  up in January belongs to January's sign-ups.
- **"Ever" is what pug keeps.** With billing on, a free org keeps a year
  ([data-retention.md](data-retention.md)), so somebody who comes back after longer than that counts as new.
- **In a project's first weeks everybody looks new**, since pug hasn't seen what came before.
- **Cookieless visitors are new every day**, because their ids change. They are left out unless
  `include_cookieless` is set.

### What first time ever costs

It reads who did `events[0]` in the whole history before the range. ClickHouse has to look at every event
there, since the sort key has the minute before the kind. So it takes longer the more history a project has.
In a year of 20 million made-up events, on 4 cores, a table of the last 30 days takes 1.2 s with the rule
and 0.16 s without it.

- It takes longer when the events have to come from disk, and while other queries run.
- When `events[0]` has filters, the history is read with `FINAL`, so that an older copy of an event can't
  pass them for the newest. That takes 1.6 to 1.9 times as long (10 million made-up events, 4 cores).
- If a project outgrows this, there are two ways out: a limit on how far back "ever" looks, such as a year,
  or a table with the first time each id did each kind of event. The table needs a migration, and it can't
  help an event with filters.
- `distinct_id_activity_states` is no way out. It has when pug first saw each id, but not what that id did.
  It could leave out whoever pug first saw within the range, but the history of everybody else has to be
  read all the same.

**One trap:** the query for who came back names its cohorts twice, and ClickHouse runs them each time. With
the rule in it, it would read the history twice. So with `FIRST_EVER`, `CAME_BACK` goes through the one read
of the running totals and keeps its own rules.

## 5. 24-hour days and day ranges

Both need to know how many days after joining an event came, for each person. That is worked out in SQL.
Everything else goes by calendar buckets.

### 24-hour days

`retention_rolling_days` counts days from the moment each person joined, so day 0 is their first 24 hours.
Ann signs up on January 1 at 22:00 and opens the app at 08:00 the next morning. Bob signs up at 09:00 and
opens it at 10:00 the next day.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_RETENTION",
    "events": [{"event": {"kind": "sign_up"}}, {"event": {"kind": "app_open"}}],
    "retention_measure": "RETENTION_MEASURE_CAME_BACK",
    "retention_rolling_days": true
  },
  "time_range": {"from": "2026-01-01T00:00:00Z", "to": "2026-01-02T00:00:00Z"},
  "granularity": "GRANULARITY_DAY"
}
```

The answer at noon on January 4:

```json
{
  "retention": {
    "overall": {"person_count": 2, "values": [50, 50], "mature_person_counts": [2, 2]},
    "series": [
      {
        "overall": {"person_count": 2, "values": [50, 50], "mature_person_counts": [2, 2]},
        "cohorts": [{"cohort": "2026-01-01T00:00:00Z", "cohort_size": 2, "values": [50, 50]}]
      }
    ]
  }
}
```

By calendar day it is 0% on day 0 and 100% on day 1.

- **`CAME_BACK` says who came back on each of these days.** Every other measure adds up as it does by
  calendar day, so LTV is still by the end of day n.
- **Rows are still calendar days**, those on which people joined.
- **A day is over once it is over for the last person who can have joined in that row.** Day n of a row is
  over n + 1 times 24 hours after the row's own day ends, or after `time_range` ends if that comes first. So
  a row gets its first value a day later than by calendar day.
- **It goes up to day 90**, as by calendar day.

### Day ranges

`retention_day_ranges` gives one value for each range. The four people of option 3 again, with:

```json
{
  "retention_measure": "RETENTION_MEASURE_CAME_BACK",
  "retention_day_ranges": [{"first_day": 1, "last_day": 3}, {"first_day": 4, "last_day": 7}]
}
```

The answer at noon on January 9:

```json
{
  "retention": {
    "overall": {"person_count": 4, "values": [50, 0], "mature_person_counts": [4, 4]},
    "series": [
      {
        "overall": {"person_count": 4, "values": [50, 0], "mature_person_counts": [4, 4]},
        "cohorts": [{"cohort": "2026-01-01T00:00:00Z", "cohort_size": 4, "values": [50, 0]}]
      }
    ]
  }
}
```

Ann came back twice in the first range and counts once. That is why days can't be added up by a client.

- **`values[i]` is for `retention_day_ranges[i]`, and only for what happened on those days.** LTV by day 7
  is the range from day 0 to day 6. `spend` still is what the row's people cost, and `PER_CONVERTED_PERSON`
  divides by those who did it on those days.
- **Ranges may overlap.** They are listed by their last day, so the ones that aren't over are always at the
  end, where a shorter `values` leaves them out.
- **Days count from each person's own day**, also when the rows are weeks or months. A range is over once
  its last day is over for people who joined on the last day of the row. With `retention_rolling_days` set
  too, ranges count 24-hour days.
- **They cost little.** Twenty ranges that are all inside each other take 1.4 to 1.9 times as long as a
  value for each day (10 million made-up events, 4 cores).

## What assistants read

Retention's guide, `internal/core/insights/guide/retention.md`, says how to ask for these options and how to
read the answer ([Guides for Assistants](insights.md#guides-for-assistants)). It also has what goes wrong
easily: how to keep to one currency, how to find the event with the spend and the property that names its
campaign, where to start when the sign-ups have no campaign, and which event has what showing ads earns.
