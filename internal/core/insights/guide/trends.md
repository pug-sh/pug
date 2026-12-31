Session insights (trends, segmentation or usual range with spec.session.metric, or session stats)
take no events either, and only trends takes breakdowns: SESSION_METRIC_ENTRY and EXIT need exactly
one.

In trends, event_index is the event's index in spec.events. An event without a kind has a series per
kind, or with combine_kinds one for all. With several events and a breakdown, every event keeps the
values the first one counts most and adds the rest under "$others", so put first the event whose top
values matter, not one without data.

For what is typical of a property's values, trends and segmentation take AGGREGATION_TYPE_PERCENTILE
(with percentile 50, the median), TRIMMED_AVG (the average without the lowest and the highest 5%),
MODE (the most common value) and STDDEV, all of numbers. DISTINCT is how many different values there
are, texts included. With these five, and with an average or a rate of sessions, each series of a
trend has total, the number over all of time_range. Take it from there: it can't be made from the
points, since a median of medians is no median.

To split a total by one property and each part by the next, such as revenue by $country and each
country's by $city, set nest_breakdowns on a trend of one event's TOTAL or SUM, or of session.metric
SESSIONS, with the breakdowns in that order. nested_totals then takes the place of series, over all
of time_range: the first row is everything, and every row is followed by its parts, largest first.
Each keeps breakdown_limit parts, and one with is_others adds up the rest. With three or more
breakdowns ask for few, such as 5. By $channel and then $utmCampaign, split sessions, which have
those of their first event. Don't split purchases by them: an event has those of its own page, and
people usually buy on a later one than they land on. For what a campaign brought in, use retention
as above.
