# Session stats

Several session metrics at once, also beside an earlier period.

## How to ask

- `spec.session.metrics` lists them: `SESSION_METRIC_SESSIONS` is how many started, `AVG_DURATION`
  their average length, `BOUNCE_RATE` the share with a single event, and `AVG_EVENTS_PER_SESSION`
  how many events they have. There are no events and no breakdowns.
- `session.scope` says which events count. With `page_view`, a bounce is a visit of one page, and
  events per session are pages.
- Passive events are in no session, since they can come while the person isn't there: a push that
  arrived, a renewal, an event with `$passive`. To count one all the same, name its `kind` in
  `session.scope`.
- `filter_groups` choose sessions, and each is measured over all its events in `session.scope`. By
  `$channel`, `$referrer`, `$referrerDomain`, `$utmCampaign` and its like, they go by the first
  event, whatever the operator, so by where a session began. By anything else, one event is enough:
  with `$pathname`, all visits that saw the page. With `NOT_EQUALS`, `NOT_CONTAINS`, `NOT_IN` and
  `IS_NOT_SET` on anything else, no event may have the value.
- For the visits that began on a page, give the filter on `$pathname` the `source`
  `PROPERTY_SOURCE_SESSION_ENTRY`, and for those that ended there `SESSION_EXIT`.
- Only `$hostname` leaves out events, those on other sites. To measure a part of each session by
  anything else, such as the time in the docs, put the filter in `filters` of `session.scope`.
- `comparison_time_range` is an earlier period to compare with. It ends when `time_range` starts or
  before that, is at most 4 days longer, and starts at most 370 days before it. For today so far,
  take yesterday until the same time of day.
- For totals alone, take a coarse `granularity`: `points` go by it.
- For one metric split by a property, such as landing pages (`ENTRY`), take `INSIGHT_TYPE_TRENDS`.

## How to read the answer

- `session_stats.metrics` has an entry for each metric, in the order you listed them. `total` is
  over `time_range`, and `comparison_total` over the earlier period.
- `AVG_DURATION` is in seconds, and `BOUNCE_RATE` in percent, from 0 to 100.
- `points` leave out buckets with no session.
- A session counts in the bucket and period it started in.
- There is no `chart_url`.

## A request that works

The visits of November beside those of October.

```json
{
  "spec": {
    "insight_type": "INSIGHT_TYPE_SESSION_STATS",
    "session": {
      "metrics": [
        "SESSION_METRIC_SESSIONS",
        "SESSION_METRIC_AVG_DURATION",
        "SESSION_METRIC_BOUNCE_RATE",
        "SESSION_METRIC_AVG_EVENTS_PER_SESSION"
      ],
      "scope": {"kind": "page_view"}
    }
  },
  "time_range": {"from": "2026-11-01T00:00:00+01:00", "to": "2026-12-01T00:00:00+01:00"},
  "comparison_time_range": {"from": "2026-10-01T00:00:00+02:00", "to": "2026-11-01T00:00:00+01:00"},
  "granularity": "GRANULARITY_DAY"
}
```
