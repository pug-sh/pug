# Map

A number for each country.

## How to ask

- `spec.map` takes the place of events and breakdowns. It may be empty, and then counts every event.
- `scope` says which events count, by `kind` and `filters`, such as only `page_view`.
- `metric` says what to count: `AGGREGATION_TYPE_TOTAL`, how often, is what you get without one.
  `UNIQUE_USERS` is how many people, and `PER_USER_AVG` how often each of them. `SUM`, `AVG`, `MIN`
  and `MAX` go by the values of `metric_property`.
- `granularity` only limits how long `time_range` can be. Send `GRANULARITY_DAY`, or
  `GRANULARITY_MONTH` for more than a year.

## How to read the answer

- `top_k.rows` has a row for each country, largest first: `dimension_value` is its ISO alpha-2 code,
  such as "DE".
- Events from an unknown country are in none of them, so the rows can add up to less than the
  project's total.
- For the cities of a country, take `INSIGHT_TYPE_TOP_K` by `$city`, with a filter on `$country`.

## A request that works

How many people came from each country.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_MAP",
    "map": {"scope": {"kind": "page_view"}, "metric": "AGGREGATION_TYPE_UNIQUE_USERS"}
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
