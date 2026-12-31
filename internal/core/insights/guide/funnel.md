# Funnel

How many people go from one event to the next, and where they stop.

## How to ask

- `spec.events` are the steps in their order, at most 20. `event.kind` names a step's event, and all
  of `event.filters` have to fit, so two pages are two steps with `page_view` and a filter on
  `$pathname` each.
- A step can be a saved event, one name for several events that mean the same, such as "Signed up".
  `list_saved_events` has the project's. Set `event.kind` to "@" and its id. Any of its events then
  takes somebody to the step, and `event.filters` narrow all of them.
- People take the steps in this order, whatever else they do in between. An event stands for one
  step at most.
- `conversion_window` is how long somebody has from the first step to the last, in seconds, such as
  "604800s" for 7 days. The later steps can then be after `time_range`, so everybody gets the same
  time. Without it, every step has to be in `time_range`, and whoever starts shortly before its end
  has less time than the others.
- `spec.breakdowns` compares people by the value of their first step, such as `$os`. The 10 largest
  values are kept, or `breakdown_limit` of them, and the rest are together under "$others".
- `spec.breakdown_step` takes these values from a later step, counted from 1. Set it if the first
  step doesn't have the property, such as how somebody pays: that isn't known when they look at a
  product. `get_insights_filter_schema` for a step's event says which properties it has. It can't be
  the last step, since nothing comes after that one to compare. For that one, ask for a trend of its
  event with the same breakdown.
- `filter_groups` hold for every step. What only the first one has, such as `$referrerDomain` or
  `$utmCampaign`, goes into that step's `event.filters`.
- `include_step_timing` adds how long people took from each step to the next.
- A funnel counts people. To count each try, order or ad request instead, set `same_properties` to
  the property that names it, such as "attempt_id": all steps then need the same value of it.
- `granularity` only limits how long `time_range` can be. Send `GRANULARITY_DAY`, or
  `GRANULARITY_MONTH` for more than a year.

## How to read the answer

- `funnel.series` has an entry for each breakdown value, or a single one without breakdowns. It is
  empty if nobody did any of the steps, or with breakdowns the first one. That means 0 people, and
  nothing is missing from the answer.
- With `breakdown_step`, everybody in a series got to that step, so divide the later steps by it and
  not by the first. The series with `before_breakdown_step` is whoever began and never got there.
- `total` in `steps` is how many people got to a step, so divide it by that of the first step, or by
  that of the step before to see where they stop.
- `event_names` says what each saved event is called, by its `event.kind`. Say that, never the id.
- Whoever starts several times counts once, at the furthest step that any start got to.
- `final_time` says when the counts are final: until then, whoever took the first step at the end of
  `time_range` can still get further. It is absent once they are, and also for a `time_range` up to
  now, whose counts can still rise.
- `timing` has the `avg`, the `median` and the `p95` of the time since the step before.
- With `same_properties`, `total` counts tries, and `step_events` says how many events of each step
  have no value of the property and are left out (`skipped_event_count`). If those are all of them,
  `funnel.series` is empty too.

## A request that works

From the pricing page to a purchase within 7 days, by operating system. Take the project's own
names.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_FUNNEL",
    "events": [
      {"event": {
        "kind": "page_view",
        "filters": [
          {"property": "$pathname", "operator": "FILTER_OPERATOR_EQUALS", "value": "/pricing"}
        ]
      }},
      {"event": {"kind": "signup"}},
      {"event": {"kind": "purchase"}}
    ],
    "breakdowns": [{"property": "$os"}],
    "conversion_window": "604800s"
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
