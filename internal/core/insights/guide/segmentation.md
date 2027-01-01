# Segmentation

One number for all of `time_range`, such as how many people signed up in November.

## How to ask

- Set one event in `spec.events`. `event.kind` names it, and all of `event.filters` have to fit.
  Several events give one number over all of them, by the first one's `aggregation`, so ask for each
  on its own.
- A saved event is one name for several events that mean the same, such as "Signed up", and
  `list_saved_events` has the project's. To count one, set `event.kind` to "@" and its id. Then
  `event.filters` narrow all of its events, and an event that fits several of them counts once.
- `aggregation` says what to count: `AGGREGATION_TYPE_TOTAL` is how often it happened, and what you
  get without one. `UNIQUE_USERS` is how many people did it, each counted once, and `PER_USER_AVG`
  how often each of them did. `SUM`, `AVG`, `MIN` and `MAX` go by the values of
  `aggregation_property`, such as the amount of a purchase.
- For what is typical of a property's values, there are `PERCENTILE` (with `percentile` 50, the
  median), `TRIMMED_AVG` (the average without the lowest and the highest 5%), `MODE` (the most
  common value) and `STDDEV`, all of numbers. `DISTINCT` is how many different values there are,
  texts included.
- For a session metric, set `spec.session.metric` and no events. All but `ENTRY` and `EXIT` work
  here. For several of them at once, take `INSIGHT_TYPE_SESSION_STATS`, and for the sessions from
  one source or campaign `INSIGHT_TYPE_TRENDS` with a breakdown.
- To count only what the sessions from one source, campaign or page did, give a filter in
  `filter_groups` the `source` `PROPERTY_SOURCE_SESSION_ENTRY`.
- It takes no breakdowns. For a number per value of a property, take `INSIGHT_TYPE_TOP_K`.
- `granularity` only limits how long `time_range` can be. Send `GRANULARITY_DAY`, or
  `GRANULARITY_MONTH` for more than a year.

## How to read the answer

- `segmentation.total` is the number, and 0 when nothing fits. There is no `chart_url`.
- `event_names` says what each saved event is called, by its `event.kind`. Say that, never the id.

## A request that works

How many people signed up in November. Take the project's own name for the event.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_SEGMENTATION",
    "events": [{"event": {"kind": "signup"}, "aggregation": "AGGREGATION_TYPE_UNIQUE_USERS"}]
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
