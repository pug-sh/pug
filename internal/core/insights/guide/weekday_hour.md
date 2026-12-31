# Weekday and hour

In which hours of the week something happens: the average for each of the 168 hours.

## How to ask

- Set one event in `spec.events`, with `AGGREGATION_TYPE_TOTAL` for how often it happens or
  `UNIQUE_USERS` for how many people do it. It takes no breakdowns: filter on one value instead.
- `time_range` can be at most 365 days. Take whole weeks, at least four, so that one odd day doesn't
  decide.
- `granularity` changes nothing, so send `GRANULARITY_DAY`.

## How to read the answer

- `weekday_hour.hours` has all of them by the project's clock: `weekday` is from 1, Monday, to 7,
  Sunday, and `hour` from 0 to 23.
- `value` is the average count of that hour, those without events included. `hour_count` is how many
  of them `time_range` has. One that it has only in part, or that isn't over yet, is left out.

## A request that works

When people come, over the eight weeks before November 30.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_WEEKDAY_HOUR",
    "events": [{"event": {"kind": "page_view"}, "aggregation": "AGGREGATION_TYPE_UNIQUE_USERS"}]
  },
  "time_range": {"from": "2026-10-05T00:00:00+02:00", "to": "2026-11-30T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
