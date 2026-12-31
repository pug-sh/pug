# Usual range

Whether a count is normal for the time of day, such as today's visitors so far.

## How to ask

- Set one event in `spec.events` with `AGGREGATION_TYPE_UNIQUE_USERS` or `TOTAL`, or
  `spec.session.metric` to `SESSION_METRIC_SESSIONS` and no events. It takes no breakdowns: filter
  on one value instead.
- Send `GRANULARITY_HOUR` and a `time_range` of at most 25 hours, such as from midnight until now.

## How to read the answer

- `usual_range.total` is the count over `time_range`, and `usual_total` the median of the same count
  over the same hours of up to 10 past days: Monday to Friday for a weekday, else Saturdays and
  Sundays, at most 28 days back.
- `points` says between which two counts, `low` and `high`, each hour usually lies, as a trend by the
  hour with `include_usual_range` does. The last hour is compared with the same part of it.
- `usual_total` is absent with fewer than 3 past days of its kind or under about 500 visitors a day.
  Then say that nothing can be said, not that the count is normal. `points` need 14 days of history
  as well, so a new site can have a `usual_total` without them.
- It names no cause. If the count is far off, ask `explain_change` about it.
- For finished days, or a project with fewer visitors, take `INSIGHT_TYPE_TRENDS` with
  `include_usual_range`.
- There is no `chart_url`.

## A request that works

Whether the visitors of December 1 until 15:20 are as many as usual.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_USUAL_RANGE",
    "events": [{"event": {"kind": "page_view"}, "aggregation": "AGGREGATION_TYPE_UNIQUE_USERS"}]
  },
  "time_range": {"from": "2026-12-01T00:00:00+01:00", "to": "2026-12-01T15:20:00+01:00"},
  "granularity": "GRANULARITY_HOUR"
}
```
