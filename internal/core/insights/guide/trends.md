# Trends

For each hour, day, week or month: how often an event happens, how many people do it, what a
property of it adds up to, or a session metric. Also split by the values of properties.

## How to ask

- `spec.events` has an entry for each line of the chart. `event.kind` names the event, and all of
  `event.filters` have to fit. An event without a `kind` has a series per kind, or with
  `combine_kinds` one for all.
- A saved event is one name for several events that mean the same, such as "Signed up", and
  `list_saved_events` has the project's. To count one, set `event.kind` to "@" and its id. Then
  `event.filters` narrow all of its events, and an event that fits several of them counts once.
- `aggregation` says what to count: `AGGREGATION_TYPE_TOTAL`, how often, is what you get without
  one. `UNIQUE_USERS` is how many people, and `PER_USER_AVG` how often each of them. `SUM`, `AVG`,
  `MIN` and `MAX` go by the values of `aggregation_property`, such as the amount of a purchase.
- For what is typical of those values, there are `PERCENTILE` (with `percentile` 50, the median),
  `TRIMMED_AVG` (the average without the lowest and the highest 5%), `MODE` (the most common value)
  and `STDDEV`, all of numbers. `DISTINCT` is how many different values there are, texts included.
- `spec.breakdowns` splits each event by up to 5 properties. The 10 largest values are kept, or
  `breakdown_limit` of them, and the rest are together under "$others". With an average and the
  like, those with the most events count as largest. With several events, every event keeps the
  values the first one counts most, so put first the event whose top values matter, not one without
  data.
- For sessions, set `spec.session.metric` and no events: `SESSION_METRIC_SESSIONS`, `AVG_DURATION`
  in seconds, `BOUNCE_RATE` in percent or `AVG_EVENTS_PER_SESSION`. Breakdowns go by a session's
  first event. `ENTRY` and `EXIT` count sessions by the value of their first or last one, and need
  exactly one breakdown, such as `$pathname` for landing pages. `session.scope` says which events
  count: with only `page_view`, a bounce is a visit of one page. Passive ones, such as a push that
  arrived, only do if it names their `kind`.
- With `spec.session.metric`, `filter_groups` choose whole sessions: by `$channel`,
  `$referrerDomain` or `$utmCampaign` those that began there, and by `$pathname` all that saw the
  page. `INSIGHT_TYPE_SESSION_STATS` has the rest of the rule. With `events`, they pick single
  events, each by its own page.
- To count what some sessions did, such as the purchases of those from google.com, give the filter
  the `source` `PROPERTY_SOURCE_SESSION_ENTRY`. It then asks for the value on the first page or
  screen of an event's session, and with `SESSION_EXIT` for the one on its last. `$referrerDomain`,
  `$channel` or `$utmCampaign` say where a session came from, and `$pathname` which page it began
  on.
- On many sites, only the page that a session begins on says where somebody came from. So by
  `$channel`, `$referrerDomain` or `$utmCampaign`, split sessions and not purchases: an event has
  those of its own page, and people usually buy on a later one than they land on. For what a
  campaign brought in over time, take `INSIGHT_TYPE_RETENTION`.

## How to read the answer

- `trends.series` has an entry for each event and each combination of breakdown values.
  `event_index` is the event's index in `spec.events`. A value in `breakdown` is empty for events
  without the property.
- `event_names` says what each saved event is called, by its `event.kind`. Say that, never the id.
- `points` are by when an hour, day, week or month starts. One that is missing had no such event or
  session. The last one is low as long as it isn't over.
- Only points of `TOTAL`, `SUM` and a number of sessions can be added up. With `UNIQUE_USERS`,
  somebody who came on two days is in both, and `PER_USER_AVG`, `AVG`, `MIN` and `MAX` don't add up
  either. Ask `INSIGHT_TYPE_SEGMENTATION` for their number over all of `time_range`.
- With `PERCENTILE`, `TRIMMED_AVG`, `MODE`, `DISTINCT`, `STDDEV`, and an average or a rate of
  sessions, each series has `total`, the number over all of `time_range`. Take it from there: it
  can't be made from the points, since a median of medians is no median.
- `formulas` only tell a chart what to draw. Work their result out from the events' series.

## Whether a number is unusual

Set `include_usual_range`, and `trends.usual_range.points` says for each finished hour, day or week
between which two numbers, `low` and `high`, it usually lies. Look there before you call one good or
bad: 23 sign-ups can be few for a Tuesday and many for a Sunday.

- It takes a single line without breakdowns: an event, a session metric, or a formula with every
  event `hidden`. Then the range is that of the formula's results.
- It goes by the numbers before: four weeks for an hour or a day, with weekends apart, and eight for
  a week. About 1 in 10 ordinary numbers lies outside, too, so one that does proves nothing. Ask
  `explain_change` about it.
- A number without a point isn't over, is cut by `time_range`, or has too little before it: 14 days,
  or 6 weeks by week. Say that, not that it is normal. With `failed`, try again later.

## Parts of parts

To split a total by one property and each part by the next, such as revenue by `$country` and each
country's by `$city`, set `nest_breakdowns` on a trend of one event's `TOTAL` or `SUM`, or of
`session.metric` `SESSIONS`, with the breakdowns in that order. `nested_totals` then takes the place
of `series`, over all of `time_range`: the first row is everything, and every row is followed by its
parts, largest first. Each keeps `breakdown_limit` parts, and one with `is_others` adds up the rest.
With three or more breakdowns ask for few, such as 5.

## A request that works

Revenue by day, for the five countries with the most and all others together. Take the project's own
names.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_TRENDS",
    "events": [{
      "event": {"kind": "purchase"},
      "aggregation": "AGGREGATION_TYPE_SUM",
      "aggregation_property": "amount"
    }],
    "breakdowns": [{"property": "$country"}],
    "breakdown_limit": 5
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
