Retention groups people by when they first did the first event in time_range. If they can have done
it before, as with app opens, retention_join RETENTION_JOIN_FIRST_EVER leaves out those who did. A
cohort's points are the percentage that did the second event in each bucket of time_range; a missing
one is 0. Every other spec.retention_measure answers in values and goes on past time_range:
values[n] is for the end of the n-th bucket after their own, up to 48 hours, 90 days, 52 weeks or 24
months. By day, values[6] covers 7 days. A bucket that isn't over has no value, and overall leaves
out cohorts without one, so it can fall. filter_groups and breakdowns then go by the first event.

PER_PERSON is what they have done by then: what they paid (lifetime value, LTV) if the second event
has AGGREGATION_TYPE_SUM and an aggregation_property, how often with TOTAL, or the percentage who
did it with UNIQUE_USERS. TOTAL doesn't divide it, and PER_CONVERTED_PERSON divides by those who did
it by then. RETURN_ON_SPEND (ROAS) is the sum as a percentage of what retention_spend, such as an
ad_spend event's amount, adds up for the same bucket and breakdown values: without spend there is no
value. CAME_BACK_ON_OR_AFTER is the percentage that did it in the n-th bucket or later.
retention_rolling_days counts 24-hour days since each person joined. With retention_day_ranges,
values[i] is for the i-th range alone, such as days 1 to 3. With either, CAME_BACK has values.

values get long: past 30 days or with breakdowns, ask by week or month.

Amounts are added up as they are, since pug converts no currencies. When an event has a currency
property, filter on one, spelled as the events have it: retention lists the codes it found as
currency_codes, in upper case.

For return on ad spend, look for an event the project sends with what it spent, and for the property
that names the campaign in it. Pug's own is ad_spend, with amount, currency, source, medium,
campaign, term and content. retention_spend.breakdown_properties needs one of them for each
breakdown, such as campaign for $utmCampaign. filter_groups don't apply to the spend: with a filter
on $country, one country's revenue is divided by what was spent on all of them. If the spend has
such a property too, filter retention_spend.event by it, and otherwise say that the value reads too
low.

Web events have $utmCampaign only while the page's address does, so most sign-ups have none. Then
start from page_view with RETENTION_JOIN_FIRST_EVER, and new visitors join by the campaign of their
first visit. pug's app SDKs send no $utmCampaign.

What an app earned by showing somebody ads is the amount of ad_impression, pug's own event for it.
Lifetime value is then that and what they paid, added up.
