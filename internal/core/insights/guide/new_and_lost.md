# New and lost

For each day, week or month: how many of the people who did one event are new, came back or stayed,
and how many of the period before were lost.

## How to ask

- Set one event in `spec.events`. `event.kind` names it, and without one it is any event. All of
  `event.filters` have to fit, and are part of the event: with a filter on a page, whoever sees that
  page for the first time is new.
- `granularity` is the period: `GRANULARITY_DAY`, `GRANULARITY_WEEK` or `GRANULARITY_MONTH`. Take
  one in which a regular would do it. By day, somebody who comes every Monday is lost every Tuesday.
- `filter_groups` make nobody new: whoever did the event in an earlier period without passing them
  is in `back_count`.
- It takes no breakdowns: filter on one value instead. Visitors who refuse cookies are never
  counted, since they get a new id every day and would all be new.

## How to read the answer

- `new_and_lost.periods` has an entry for each period that `time_range` touches. Each counts as a
  whole, so the first and the last can reach beyond it.
- `new_count` is who did the event for the first time ever, `back_count` who did it before, but not
  in the period before, and `stayed_count` who did it then too. The three add up to everybody.
- `lost_count` is who did it in the period before and not in this one. They can still come back
  later. It is absent until the period is over.
- Only `new_count` can be added up over several periods. The others count somebody again each time
  they stay, are lost or come back.
- pug's record of the event begins around `history_start_time`. Somebody whose earlier events pug
  doesn't have looks new, so don't take the first periods after it for growth.
- There is no `chart_url`.

## A request that works

Who was new, came back, stayed or was lost in each week of October and November. Take the project's
own name for the event.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_NEW_AND_LOST",
    "events": [{"event": {"kind": "app_open"}}]
  },
  "time_range": {"from": "2026-10-05T00:00:00+02:00", "to": "2026-11-30T00:00:00+01:00"},
  "granularity": "GRANULARITY_WEEK"
}
```
