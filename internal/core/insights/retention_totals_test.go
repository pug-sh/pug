package insights

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// RetentionTotalsLines writes an answer out: everybody, then each group and its cohorts, the
// currencies, and how many events had no amount. "2 for 20" are 2 people that cost 20, and "by [1 2]" is how many
// of them each value is over.
func RetentionTotalsLines(r *insightsv1.RetentionResult) []string {
	line := func(name string, people float64, row interface {
		GetValues() []float64
		HasSpend() bool
		GetSpend() float64
		GetConvertedPersonCounts() []int64
	}) string {
		words := []string{fmt.Sprintf("%s, %v:", name, people)}
		if row.HasSpend() {
			words[0] = fmt.Sprintf("%s, %v for %v:", name, people, row.GetSpend())
		}
		for _, v := range row.GetValues() {
			words = append(words, fmt.Sprintf("%.4g", v))
		}
		if converted := row.GetConvertedPersonCounts(); len(converted) > 0 {
			words = append(words, fmt.Sprintf("by %d", converted))
		}
		return strings.Join(words, " ")
	}
	overall := func(name string, o *insightsv1.RetentionOverall) string {
		words := []string{line(name, float64(o.GetPersonCount()), o)}
		if over := o.GetMaturePersonCounts(); len(over) > 0 {
			words = append(words, fmt.Sprintf("over %d", over))
		}
		if spends := o.GetMatureSpends(); len(spends) > 0 {
			words = append(words, fmt.Sprintf("for %v", spends))
		}
		return strings.Join(words, " ")
	}
	lines := []string{overall("everybody", r.GetOverall())}
	for _, s := range r.GetSeries() {
		var values []string
		for _, property := range slices.Sorted(maps.Keys(s.GetBreakdown())) {
			values = append(values, s.GetBreakdown()[property])
		}
		name := strings.Join(values, "/")
		if len(s.GetBreakdown()) == 0 {
			name = "all"
		}
		lines = append(lines, overall(name, s.GetOverall()))
		for _, c := range s.GetCohorts() {
			cohort := c.GetCohort()
			if start, err := time.Parse(time.RFC3339, cohort); err == nil {
				cohort = start.Format("2 Jan 15:04")
			}
			lines = append(lines, line(name+", "+cohort, c.GetCohortSize(), c))
		}
	}
	if codes := r.GetCurrencyCodes(); len(codes) > 0 {
		lines = append(lines, strings.Join(codes, " "))
	}
	if n := r.GetSkippedEventCount(); n > 0 {
		lines = append(lines, fmt.Sprintf("%d skipped", n))
	}
	if codes := r.GetSpendCurrencyCodes(); len(codes) > 0 {
		lines = append(lines, "spent "+strings.Join(codes, " "))
	}
	if n := r.GetSkippedSpendEventCount(); n > 0 {
		lines = append(lines, fmt.Sprintf("%d skipped of what was spent", n))
	}
	return lines
}

// Every bucket but the last is over, and whoever joined right before the range's end has all of
// their values once the last of them is.
func TestRetentionTotalsBuckets(t *testing.T) {
	at := func(year int, month time.Month, day, hour int) time.Time {
		return time.Date(year, month, day, hour, 0, 0, 0, time.UTC)
	}
	const (
		hour  = insightsv1.Granularity_GRANULARITY_HOUR
		day   = insightsv1.Granularity_GRANULARITY_DAY
		week  = insightsv1.Granularity_GRANULARITY_WEEK
		month = insightsv1.Granularity_GRANULARITY_MONTH
	)
	for _, c := range []struct {
		name          string
		granularity   insightsv1.Granularity
		from, to, now time.Time
		count         int
		last          time.Time
		values        int // of who joined in the first
	}{
		{"today is the last", day, at(2026, 1, 1, 0), at(2026, 1, 10, 15), at(2026, 1, 10, 15), 10, at(2026, 1, 10, 0), 9},
		{"at midnight, the day before is over", day, at(2026, 1, 1, 0), at(2026, 1, 10, 0), at(2026, 1, 10, 0), 10, at(2026, 1, 10, 0), 9},
		{"a past range goes on to today", day, at(2026, 1, 1, 0), at(2026, 1, 3, 0), at(2026, 1, 10, 15), 10, at(2026, 1, 10, 0), 9},
		{"for 90 days", day, at(2026, 1, 1, 0), at(2026, 1, 31, 0), at(2026, 12, 1, 0), 121, at(2026, 5, 1, 0), 91},
		{"for 48 hours", hour, at(2026, 1, 1, 0), at(2026, 1, 1, 3), at(2026, 12, 1, 0), 52, at(2026, 1, 3, 3), 49},
		{"for 52 weeks", week, at(2026, 1, 5, 0), at(2026, 1, 12, 0), at(2027, 12, 1, 0), 54, at(2027, 1, 11, 0), 53},
		{"for 24 months", month, at(2024, 1, 1, 0), at(2024, 2, 1, 0), at(2026, 12, 1, 0), 26, at(2026, 2, 1, 0), 25},
		{"a range to come has none", day, at(2026, 1, 1, 0), at(2026, 1, 10, 0), at(2025, 12, 31, 23), 0, time.Time{}, 0},
	} {
		buckets, over, until := retentionTotalsBuckets(c.granularity, c.from, c.to, c.now)
		values := 0
		if len(buckets) > 0 {
			values = over[0]
		}
		if len(buckets) != c.count || len(over) != c.count || !until.Equal(c.last) || values != c.values {
			t.Errorf("%s: %d buckets to %s and %d values, want %d to %s and %d", c.name, len(buckets), until, values, c.count, c.last, c.values)
		}
	}
}

// Whoever joins right before their bucket ends, or before the range does, has their days last. Nothing that comes
// after all of them is read.
func TestRetentionDayBuckets(t *testing.T) {
	at := func(month time.Month, day, hour int) time.Time {
		return time.Date(2026, month, day, hour, 0, 0, 0, time.UTC)
	}
	by24Hours := insightsv1.InsightQuerySpec_builder{RetentionRollingDays: proto.Bool(true)}.Build()
	days1To3And4To7 := insightsv1.InsightQuerySpec_builder{RetentionDayRanges: []*insightsv1.RetentionDayRange{
		insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(1), LastDay: proto.Int32(3)}.Build(),
		insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(4), LastDay: proto.Int32(7)}.Build(),
	}}.Build()
	both := proto.CloneOf(days1To3And4To7)
	both.SetRetentionRollingDays(true)
	const (
		day  = insightsv1.Granularity_GRANULARITY_DAY
		week = insightsv1.Granularity_GRANULARITY_WEEK
	)
	for _, c := range []struct {
		name        string
		spec        *insightsv1.InsightQuerySpec
		granularity insightsv1.Granularity
		to, now     time.Time
		over        []int
		until       time.Time
	}{
		{"24 hours", by24Hours, day, at(1, 3, 0), at(1, 5, 12), []int{3, 2}, at(1, 5, 12)},
		{"24 hours long ago", by24Hours, day, at(1, 3, 0), at(12, 1, 0), []int{91, 91}, at(4, 4, 0)},
		{"24 hours until noon", by24Hours, day, at(1, 2, 12), at(1, 4, 12), []int{2, 2}, at(1, 4, 12)},
		{"days", days1To3And4To7, day, at(1, 3, 0), at(1, 9, 0), []int{2, 1}, at(1, 9, 0)},
		{"days long ago", days1To3And4To7, day, at(1, 2, 12), at(12, 1, 0), []int{2, 2}, at(1, 10, 0)},
		{"24-hour days long ago", both, day, at(1, 2, 12), at(12, 1, 0), []int{2, 2}, at(1, 10, 12)},
		{"days by week", days1To3And4To7, week, at(1, 12, 0), at(1, 15, 0), []int{2, 1}, at(1, 15, 0)},
	} {
		buckets, over, until := retentionDayBuckets(c.spec, c.granularity, at(1, 1, 0), c.to, c.now)
		if len(buckets) != len(over) || !slices.Equal(over, c.over) || !until.Equal(c.until) {
			t.Errorf("%s: %d over of %d buckets until %s, want %d until %s", c.name, over, len(buckets), until, c.over, c.until)
		}
	}
}

// everyOver is how many values are over for who joined in each of n buckets, by the bucket and up to values.
func everyOver(n, values int) []int {
	over := make([]int, n)
	for i := range over {
		over[i] = min(values, n-1-i)
	}
	return over
}

// retentionSpec asks by measure for what people spent, split by properties.
func retentionSpec(measure insightsv1.RetentionMeasure, limit int, properties ...string) *insightsv1.InsightQuerySpec {
	spec := insightsv1.InsightQuerySpec_builder{
		Events:           []*insightsv1.EventQuery{{}, insightsv1.EventQuery_builder{Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum()}.Build()},
		RetentionMeasure: measure.Enum(),
		BreakdownLimit:   proto.Int32(int32(limit)),
	}.Build()
	for _, property := range properties {
		spec.SetBreakdowns(append(spec.GetBreakdowns(), insightsv1.Breakdown_builder{Property: proto.String(property)}.Build()))
	}
	return spec
}

func TestGroupRetentionTotals(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	joined := func(on int, people int64, group ...string) retentionTotalsRow {
		return retentionTotalsRow{CohortTime: day(on), Time: day(on), People: people, Breakdowns: group}
	}
	did := func(on, at int, value float64, currency string, group ...string) retentionTotalsRow {
		return retentionTotalsRow{CohortTime: day(on), Time: day(at), Value: value, Currency: currency, Breakdowns: group}
	}
	skipped := func(on, at int, n int64) retentionTotalsRow {
		return retentionTotalsRow{CohortTime: day(on), Time: day(at), Skipped: n}
	}
	spent := func(on int, amount float64, currency string, group ...string) retentionTotalsRow {
		return retentionTotalsRow{CohortTime: day(on), Time: day(on), Spend: amount, SpendCurrency: currency, Breakdowns: group}
	}
	converted := func(on, at int, people int64, group ...string) retentionTotalsRow {
		return retentionTotalsRow{CohortTime: day(on), Time: day(at), Converted: people, Breakdowns: group}
	}
	const (
		total        = insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL
		onSpend      = insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND
		perConverted = insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_CONVERTED_PERSON
		onOrAfter    = insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK_ON_OR_AFTER
	)
	for _, c := range []struct {
		name    string
		measure insightsv1.RetentionMeasure
		rows    []retentionTotalsRow
		today   int
		values  int
		limit   int
		want    []string
	}{
		{"everybody counts, whoever did nothing too", total, []retentionTotalsRow{
			joined(1, 2), did(1, 1, 10, "USD"), did(1, 2, 4, "USD"), joined(2, 1),
		}, 3, 91, 10, []string{
			"everybody, 3: 10 14 over [3 2]",
			"all, 3: 10 14 over [3 2]",
			"all, 1 Jan 00:00, 2: 10 14",
			"all, 2 Jan 00:00, 1: 0",
			"USD",
		}},
		{"what comes too late or today adds nothing", total, []retentionTotalsRow{
			joined(2, 1), did(2, 2, 1, "USD"), did(2, 4, 100, "GBP"),
			joined(4, 1), did(4, 5, 100, "JPY"),
			skipped(2, 2, 2), skipped(2, 4, 4), skipped(4, 5, 8),
		}, 5, 2, 10, []string{
			"everybody, 2: 1 1 over [2 1]",
			"all, 2: 1 1 over [2 1]",
			"all, 2 Jan 00:00, 1: 1 1",
			"all, 4 Jan 00:00, 1: 0",
			"USD",
			"2 skipped",
		}},
		{"the groups with the most people stay", total, []retentionTotalsRow{
			joined(1, 1, "rich"), did(1, 1, 100, "", "rich"),
			joined(1, 3, "big"), did(1, 1, 3, "", "big"),
			joined(2, 2, "new"), did(2, 2, 7, "", "new"),
		}, 3, 91, 1, []string{
			"everybody, 6: 110 103 over [6 4]",
			"big, 3: 3 3 over [3 3]",
			"big, 1 Jan 00:00, 3: 3 3",
			"$others, 3: 107 100 over [3 1]",
			"$others, 1 Jan 00:00, 1: 100 100",
			"$others, 2 Jan 00:00, 2: 7",
		}},
		{"groups of one size go by name", total, []retentionTotalsRow{
			joined(1, 1, "b"), joined(1, 1, "a!"), joined(1, 1, "a"),
		}, 1, 91, 1, []string{
			"everybody, 3:",
			"a, 1:", "a, 1 Jan 00:00, 1:",
			"$others, 2:", "$others, 1 Jan 00:00, 2:",
		}},
		{"groups whose values have a NUL", total, []retentionTotalsRow{
			joined(1, 1, "a\x00b", "c"), joined(1, 2, "a", "b\x00c"),
		}, 1, 91, 10, []string{
			"everybody, 3:",
			"a/b\x00c, 2:", "a/b\x00c, 1 Jan 00:00, 2:",
			"a\x00b/c, 1:", "a\x00b/c, 1 Jan 00:00, 1:",
		}},
		{"currencies are named once", total, []retentionTotalsRow{
			joined(1, 1), did(1, 1, 1, "USD"), did(1, 1, 1, "EUR"), did(1, 2, 1, "USD"), did(1, 2, 1, ""),
		}, 3, 91, 10, []string{
			"everybody, 1: 2 4 over [1 1]",
			"all, 1: 2 4 over [1 1]",
			"all, 1 Jan 00:00, 1: 2 4",
			"EUR USD",
		}},
		{"nobody joined", total, nil, 3, 91, 10, []string{"everybody, 0:"}},
		{"what a day's people brought in, by what was spent that day", onSpend, []retentionTotalsRow{
			joined(1, 2), did(1, 1, 10, "USD"), did(1, 2, 4, "USD"), joined(2, 1), spent(1, 12, "USD"), spent(1, 8, ""), spent(2, 10, "USD"),
		}, 3, 91, 10, []string{
			"everybody, 3 for 30: 33.33 70 over [3 2] for [30 20]",
			"all, 3 for 30: 33.33 70 over [3 2] for [30 20]",
			"all, 1 Jan 00:00, 2 for 20: 50 70",
			"all, 2 Jan 00:00, 1 for 10: 0",
			"USD", "spent USD",
		}},
		{"spend that brought nobody, also today", onSpend, []retentionTotalsRow{
			joined(1, 1), did(1, 1, 10, ""), spent(1, 10, ""), spent(2, 30, ""), spent(3, 5, ""),
		}, 3, 91, 10, []string{
			"everybody, 1 for 45: 25 100 over [1 1] for [40 10]",
			"all, 1 for 45: 25 100 over [1 1] for [40 10]",
			"all, 1 Jan 00:00, 1 for 10: 100 100",
			"all, 2 Jan 00:00, 0 for 30: 0",
			"all, 3 Jan 00:00, 0 for 5:",
		}},
		// Two more people on each of days 2 to 4 brought in 100 a day.
		{"revenue without spend, or with a correction of an earlier day's", onSpend, []retentionTotalsRow{
			joined(1, 1), did(1, 1, 10, "USD"), spent(1, 10, "USD"),
			joined(2, 2), did(2, 2, 100, "EUR"), skipped(2, 2, 1),
			joined(3, 2), did(3, 3, 100, "EUR"), spent(3, 5, "GBP"), spent(3, -5, "GBP"),
			joined(4, 2), did(4, 4, 100, "EUR"), spent(4, -1, "GBP"), spent(5, -1, "GBP"),
		}, 6, 91, 10, []string{
			"everybody, 7 for 10: 100 100 100 100 100 over [1 1 1 1 1] for [10 10 10 10 10]",
			"all, 7 for 10: 100 100 100 100 100 over [1 1 1 1 1] for [10 10 10 10 10]",
			"all, 1 Jan 00:00, 1 for 10: 100 100 100 100 100",
			"all, 2 Jan 00:00, 2 for 0:",
			"all, 3 Jan 00:00, 2 for 0:",
			"all, 4 Jan 00:00, 2 for 0:",
			"USD", "spent USD",
		}},
		{"the groups with the most spend stay, and the others' revenue without spend is in no value", onSpend, []retentionTotalsRow{
			joined(1, 9, ""), did(1, 1, 900, "EUR", ""),
			joined(1, 1, "small"), did(1, 1, 3, "USD", "small"), spent(1, 2, "USD", "small"),
			joined(1, 5, "late"), did(1, 1, 500, "", "late"), joined(2, 1, "late"), did(2, 2, 1, "", "late"), spent(2, 4, "", "late"),
			spent(1, 50, "USD", "nobody"),
		}, 3, 91, 1, []string{
			"everybody, 16 for 56: 7.143 5.769 over [2 1] for [56 52]",
			"nobody, 0 for 50: 0 0 over [0 0] for [50 50]",
			"nobody, 1 Jan 00:00, 0 for 50: 0 0",
			"$others, 16 for 6: 66.67 150 over [2 1] for [6 2]",
			"$others, 1 Jan 00:00, 15 for 2: 150 150",
			"$others, 2 Jan 00:00, 1 for 4: 25",
			"USD", "spent USD",
		}},
		{"groups of one spend go by people, then by name", onSpend, []retentionTotalsRow{
			spent(1, 1, "", "b"), spent(1, 1, "", "c"), spent(1, 1, "", "a"), joined(1, 1, "c"),
		}, 1, 91, 2, []string{
			"everybody, 1 for 3:",
			"c, 1 for 1:", "c, 1 Jan 00:00, 1 for 1:",
			"a, 0 for 1:", "a, 1 Jan 00:00, 0 for 1:",
			"$others, 0 for 1:", "$others, 1 Jan 00:00, 0 for 1:",
		}},
		// Three people came on day 1: one pays 10 then, one 2 the day after, and one never. Of ten on day 2, five pay 1.
		{"what those who have paid by then have paid", perConverted, []retentionTotalsRow{
			joined(1, 3), did(1, 1, 10, "USD"), converted(1, 1, 1), did(1, 2, 2, "USD"), converted(1, 2, 1),
			joined(2, 10), did(2, 2, 5, "USD"), converted(2, 2, 5), did(2, 4, 100, "USD"), converted(2, 4, 5),
			joined(3, 2),
		}, 4, 91, 10, []string{
			"everybody, 15: 2.5 2.429 6 by [6 7 2] over [15 13 3]",
			"all, 15: 2.5 2.429 6 by [6 7 2] over [15 13 3]",
			"all, 1 Jan 00:00, 3: 10 6 6 by [1 2 2]",
			"all, 2 Jan 00:00, 10: 1 1 by [5 5]",
			"all, 3 Jan 00:00, 2: 0 by [0]",
			"USD",
		}},
		{"what the others who have paid by then have paid", perConverted, []retentionTotalsRow{
			joined(1, 3, "big"), joined(1, 1, "a"), did(1, 1, 6, "", "a"), converted(1, 1, 1, "a"), joined(1, 2, "b"), did(1, 1, 3, "", "b"), converted(1, 1, 2, "b"),
		}, 2, 91, 1, []string{
			"everybody, 6: 3 by [3] over [6]",
			"big, 3: 0 by [0] over [3]", "big, 1 Jan 00:00, 3: 0 by [0]",
			"$others, 3: 3 by [3] over [3]", "$others, 1 Jan 00:00, 3: 3 by [3]",
		}},
		// The rows have what each person did last.
		{"who came back on a day or after it", onOrAfter, []retentionTotalsRow{
			joined(1, 4), did(1, 1, 1, ""), did(1, 2, 1, ""), did(1, 4, 1, ""), joined(5, 1), did(5, 5, 1, ""),
		}, 5, 91, 10, []string{
			"everybody, 5: 75 50 25 25 over [4 4 4 4]",
			"all, 5: 75 50 25 25 over [4 4 4 4]",
			"all, 1 Jan 00:00, 4: 75 50 25 25",
			"all, 5 Jan 00:00, 1:",
		}},
		{"today and what is past the last value are after it too", onOrAfter, []retentionTotalsRow{
			joined(1, 4), did(1, 2, 1, ""), did(1, 3, 1, ""), did(1, 5, 1, ""), joined(4, 1), did(4, 5, 1, ""),
		}, 5, 2, 10, []string{
			"everybody, 5: 80 75 over [5 4]",
			"all, 5: 80 75 over [5 4]",
			"all, 1 Jan 00:00, 4: 75 75",
			"all, 4 Jan 00:00, 1: 100",
		}},
		{"only a correction, and events without an amount", onSpend, []retentionTotalsRow{
			spent(1, -5, "USD"), {CohortTime: day(2), Time: day(2), SkippedSpend: 2},
		}, 3, 91, 10, []string{"everybody, 0 for 0:", "2 skipped of what was spent"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var properties []string
			if len(c.rows) > 0 {
				properties = []string{"campaign", "source"}[:len(c.rows[0].Breakdowns)]
			}
			buckets := chartBuckets(insightsv1.Granularity_GRANULARITY_DAY, day(1), day(c.today+1))
			got, err := groupRetentionTotals(t.Context(), retentionSpec(c.measure, c.limit, properties...), c.rows, buckets, everyOver(len(buckets), c.values))
			if err != nil {
				t.Fatal(err)
			}
			if lines := RetentionTotalsLines(got); !slices.Equal(lines, c.want) {
				t.Errorf("got %q, want %q", lines, c.want)
			}
		})
	}
}

// ClickHouse can start a day an hour away from where Go does, while its time zone data misses a new rule.
func TestRetentionTotalsBucketOfARow(t *testing.T) {
	day := func(d, hour int) time.Time { return time.Date(2026, 1, d, hour, 0, 0, 0, time.UTC) }
	got, err := groupRetentionTotals(t.Context(), retentionSpec(insightsv1.RetentionMeasure_RETENTION_MEASURE_TOTAL, 10), []retentionTotalsRow{
		{CohortTime: day(1, 1), Time: day(1, 1), People: 1},
		{CohortTime: day(1, 1), Time: day(1, 23), Value: 5},
	}, []time.Time{day(1, 0), day(2, 0), day(3, 0)}, []int{2, 1, 0})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"everybody, 1: 0 5 over [1 1]", "all, 1: 0 5 over [1 1]", "all, 1 Jan 00:00, 1: 0 5"}
	if lines := RetentionTotalsLines(got); !slices.Equal(lines, want) {
		t.Errorf("got %q, want %q", lines, want)
	}
}

// A year by day fits 14 groups and "$others", and one group more doesn't. Spend that brought nobody
// counts like people do.
func TestRetentionTotalsLimit(t *testing.T) {
	first := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	buckets := chartBuckets(insightsv1.Granularity_GRANULARITY_DAY, first, first.AddDate(0, 0, 365+91))
	for measure, row := range map[insightsv1.RetentionMeasure]retentionTotalsRow{
		insightsv1.RetentionMeasure_RETENTION_MEASURE_PER_PERSON:      {People: 1},
		insightsv1.RetentionMeasure_RETENTION_MEASURE_RETURN_ON_SPEND: {Spend: 1},
	} {
		var rows []retentionTotalsRow
		for group := range 16 {
			for _, day := range buckets[:365] {
				row.CohortTime, row.Time, row.Breakdowns = day, day, []string{strconv.Itoa(group)}
				rows = append(rows, row)
			}
		}
		for limit, want := range map[int]error{14: nil, 15: errTooMuchMemory} {
			if _, err := groupRetentionTotals(t.Context(), retentionSpec(measure, limit, "campaign"), rows, buckets, everyOver(len(buckets), 91)); !errors.Is(err, want) {
				t.Errorf("%s, %d groups: err = %v, want %v", measure, limit, err, want)
			}
		}
	}
}
