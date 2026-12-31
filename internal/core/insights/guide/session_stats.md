Session insights (trends, segmentation or usual range with spec.session.metric, or session stats)
take no events either, and only trends takes breakdowns: SESSION_METRIC_ENTRY and EXIT need exactly
one.

Session stats returns several session metrics at once: set spec.session.metrics to any but ENTRY and
EXIT. Each has its total over time_range and its points per bucket, leaving out buckets with no
session (for totals alone, take a coarse granularity). With comparison_time_range, an earlier
period, it has comparison_total too. A session counts in the bucket and period it started in.
