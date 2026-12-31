Usual range tells whether a count is normal for the time of day, such as today's visitors so far.
Set one event with UNIQUE_USERS or TOTAL, or spec.session.metric to SESSIONS, with GRANULARITY_HOUR
and a time_range of at most 25 hours. total is the count over time_range, usual_total the median of
the same count on similar past days, and points are each hour's lowest and highest on them. With too
little history or under about 500 visitors a day, usual_total and points are absent: nothing can be
said.

Session insights (trends, segmentation or usual range with spec.session.metric, or session stats)
take no events either, and only trends takes breakdowns: SESSION_METRIC_ENTRY and EXIT need exactly
one.
