A segmentation is one number over all its events, by the first one's aggregation, so ask for each on
its own.

Session insights (trends, segmentation or usual range with spec.session.metric, or session stats)
take no events either, and only trends takes breakdowns: SESSION_METRIC_ENTRY and EXIT need exactly
one.

For what is typical of a property's values, trends and segmentation take AGGREGATION_TYPE_PERCENTILE
(with percentile 50, the median), TRIMMED_AVG (the average without the lowest and the highest 5%),
MODE (the most common value) and STDDEV, all of numbers. DISTINCT is how many different values there
are, texts included.
