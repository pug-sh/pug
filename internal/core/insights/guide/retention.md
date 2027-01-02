# Retention

What people do after they join, by the day, week or month they joined in: who comes back, what they
have paid since, or how that compares with what was spent to get them.

## How to ask

- `spec.events` has the event people join with, such as a sign-up, and then the one to look for.
  Everybody joins by the first one they did in `time_range`. If they can have done it before, as
  with app opens, `retention_join` `RETENTION_JOIN_FIRST_EVER` leaves out those who did.
- `granularity` is the length of a bucket. The people who joined in one are a cohort.
- `retention_measure` says what to tell about them:
  - `RETENTION_MEASURE_CAME_BACK`, which you get without one, is the percentage that did the second
    event in a bucket, and `CAME_BACK_ON_OR_AFTER` in that bucket or later.
  - `PER_PERSON` is what they have done by the end of a bucket: what they paid (lifetime value, LTV)
    if the second event has `AGGREGATION_TYPE_SUM` and an `aggregation_property`, how often with
    `TOTAL`, or the percentage who did it with `UNIQUE_USERS`.
  - `RETENTION_MEASURE_TOTAL` doesn't divide it, and `PER_CONVERTED_PERSON` divides by those who did
    it by then.
  - `RETURN_ON_SPEND` (ROAS) is the sum as a percentage of what `retention_spend` adds up.
- `retention_rolling_days` counts 24-hour days since each person joined, and `retention_day_ranges`
  looks at some days alone, such as days 1 to 3.
- `breakdowns` go by the first event. The 10 largest values are kept, or `breakdown_limit` of them,
  and the rest are together under "$others". `filter_groups` go by the first event too, but by both
  when `CAME_BACK` answers in `points`. With the `source` `PROPERTY_SOURCE_SESSION_ENTRY`, a filter
  asks where that event's session began, such as for those who signed up in a visit from an ad.
- Values get long: past 30 days or with breakdowns, ask by week or month.

## How to read the answer

- `retention.series` has an entry for each breakdown value, or a single one without breakdowns. Each
  of its `cohorts` has its start in `cohort` and its number of people in `cohort_size`.
- `CAME_BACK` has `points`: the percentage in each bucket of `time_range`. A missing one is 0.
- Every other measure answers in `values`, and so does `CAME_BACK` with rolling days or ranges. They
  go on past `time_range`: `values[n]` is for the end of the n-th bucket after their own, up to 48
  hours, 90 days, 52 weeks or 24 months. By day, `values[6]` covers 7 days. With ranges, `values[i]`
  is for the i-th alone.
- A bucket that isn't over has no value. `overall`, everybody together, leaves out cohorts without
  one, so it can fall.

## Money

- Amounts are added up as they are, since pug converts no currencies. When an event has a currency
  property, filter on one, spelled as the events have it. `currency_codes` has those found, in upper
  case, and `spend_currency_codes` those of the spend. A return on spend means something only if
  both have the same single one.
- What an app earned by showing somebody ads is the `amount` of `ad_impression`, pug's own event for
  it. Lifetime value is then that and what they paid, added up.
- For return on ad spend, look for an event the project sends with what it spent, and for the
  property that names the campaign in it. Pug's own is `ad_spend`, with `amount`, `currency`,
  `source`, `medium`, `campaign`, `term` and `content`. `retention_spend.breakdown_properties` needs
  one of them for each of `breakdowns`, such as `campaign` for `$utmCampaign`.
- A cohort is compared with the spend of its own bucket and breakdown values. Without any, it has no
  value.
- `filter_groups` don't apply to the spend: with a filter on `$country`, one country's revenue is
  divided by what was spent on all of them. If the spend has such a property too, filter
  `retention_spend.event` by it, and otherwise say that the value reads too low.
- Web events have `$utmCampaign` only while the page's address does, so most sign-ups have none.
  Then start from `page_view` with `RETENTION_JOIN_FIRST_EVER`, and new visitors join by the
  campaign of their first visit. pug's app SDKs send no `$utmCampaign`.

## A request that works

What new visitors have paid since their first visit, by week and campaign. Take the project's own
names.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_RETENTION",
    "events": [
      {"event": {"kind": "page_view"}},
      {
        "event": {"kind": "purchase"},
        "aggregation": "AGGREGATION_TYPE_SUM",
        "aggregation_property": "amount"
      }
    ],
    "retention_measure": "RETENTION_MEASURE_PER_PERSON",
    "retention_join": "RETENTION_JOIN_FIRST_EVER",
    "breakdowns": [{"property": "$utmCampaign"}]
  },
  "time_range": {"from": "2026-10-05T00:00:00+02:00", "to": "2026-11-30T00:00:00+01:00"},
  "granularity": "GRANULARITY_WEEK"
}
```
