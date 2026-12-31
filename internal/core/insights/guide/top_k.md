# Top K

The most common values of a property, the events that happen most, or the most active people.

## How to ask

- `spec.top_k` takes the place of events and breakdowns.
- `dimension` says what to rank: `DIMENSION_PROPERTY` the values of `property`, such as `$pathname`,
  `DIMENSION_EVENT_KIND` the events, or `DIMENSION_USER` the people.
- `scope` says which events count, by `kind` and `filters`. Without it, all of them do.
- `metric` says by what: `AGGREGATION_TYPE_TOTAL`, how often, is what you get without one.
  `UNIQUE_USERS` is how many people, and `PER_USER_AVG` how often each of them. `SUM`, `AVG`, `MIN`
  and `MAX` go by the values of `metric_property`. People can't be ranked by `UNIQUE_USERS` or
  `PER_USER_AVG`.
- `limit` is how many rows to list, 10 if you don't set it and at most 100.
- `granularity` only limits how long `time_range` can be. Send `GRANULARITY_DAY`, or
  `GRANULARITY_MONTH` for more than a year.

## How to read the answer

- `top_k.rows` come largest first, each with its `value`. `dimension_value` is empty for events
  without the property.
- If there are more values than `limit`, one more row comes last, with `is_others`, and holds all
  others together, unless `omit_others` left it out. A last row without `is_others` is a value like
  the rest.
- Somebody can be in several rows of `UNIQUE_USERS`, so they don't add up to the number of people.
- For people, `dimension_value` is an id to look up with `get_profile`, and `profile` is there if
  pug knows who it is.
- For how a value changed over time, take `INSIGHT_TYPE_TRENDS` with a breakdown.

## A request that works

The ten pages that most people saw.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_TOP_K",
    "top_k": {
      "dimension": "DIMENSION_PROPERTY",
      "property": "$pathname",
      "scope": {"kind": "page_view"},
      "metric": "AGGREGATION_TYPE_UNIQUE_USERS",
      "limit": 10
    }
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
