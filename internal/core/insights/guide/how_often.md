# How often

How the people who did one event spread over how many times each of them did it, or over what each
of them paid.

## How to ask

- Set one event in `spec.events`, with `AGGREGATION_TYPE_TOTAL` for how many times, or with `SUM`
  for what its `aggregation_property` adds up to for each person. It takes no breakdowns: filter on
  one value instead.
- `granularity` changes nothing, so send `GRANULARITY_DAY`, or `GRANULARITY_MONTH` for more than a
  year.

## How to read the answer

- `how_often.person_count` is how many people did it, `mean` their average, and `median` what half
  of them stay at or under. `once_percentage` is the percentage who did it exactly once, absent with
  `SUM`.
- `ranges` says how many people are between `from` and `to`. For times both ends count, so 4 to 5 is
  four or five times. For sums the upper one doesn't: 20 to 40 has 20 and not 40. A range without
  `to` has no upper end.
- Only what people did in `time_range` counts. Somebody who bought once in it can have bought
  before.

## A request that works

How many times customers bought in November. Take the project's own name for the event.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_HOW_OFTEN",
    "events": [{"event": {"kind": "purchase"}, "aggregation": "AGGREGATION_TYPE_TOTAL"}]
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
