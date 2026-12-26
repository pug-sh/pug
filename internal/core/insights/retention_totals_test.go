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

	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// RetentionTotalsLines writes an answer out: everybody, then each group and its cohorts, the
// currencies, and how many events had no amount.
func RetentionTotalsLines(r *insightsv1.RetentionResult) []string {
	line := func(name string, people float64, values []float64, over []int64) string {
		words := []string{fmt.Sprintf("%s, %v:", name, people)}
		for _, v := range values {
			words = append(words, fmt.Sprintf("%.4g", v))
		}
		if len(over) > 0 {
			words = append(words, fmt.Sprintf("over %d", over))
		}
		return strings.Join(words, " ")
	}
	overall := func(name string, o *insightsv1.RetentionOverall) string {
		return line(name, float64(o.GetPersonCount()), o.GetValues(), o.GetMaturePersonCounts())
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
			lines = append(lines, line(name+", "+cohort, c.GetCohortSize(), c.GetValues(), nil))
		}
	}
	if codes := r.GetCurrencyCodes(); len(codes) > 0 {
		lines = append(lines, strings.Join(codes, " "))
	}
	if n := r.GetSkippedEventCount(); n > 0 {
		lines = append(lines, fmt.Sprintf("%d skipped", n))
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
		values        int
	}{
		{"today is the last", day, at(2026, 1, 1, 0), at(2026, 1, 10, 15), at(2026, 1, 10, 15), 10, at(2026, 1, 10, 0), 91},
		{"at midnight, the day before is over", day, at(2026, 1, 1, 0), at(2026, 1, 10, 0), at(2026, 1, 10, 0), 10, at(2026, 1, 10, 0), 91},
		{"a past range goes on to today", day, at(2026, 1, 1, 0), at(2026, 1, 3, 0), at(2026, 1, 10, 15), 10, at(2026, 1, 10, 0), 91},
		{"for 90 days", day, at(2026, 1, 1, 0), at(2026, 1, 31, 0), at(2026, 12, 1, 0), 121, at(2026, 5, 1, 0), 91},
		{"for 48 hours", hour, at(2026, 1, 1, 0), at(2026, 1, 1, 3), at(2026, 12, 1, 0), 52, at(2026, 1, 3, 3), 49},
		{"for 52 weeks", week, at(2026, 1, 4, 0), at(2026, 1, 11, 0), at(2027, 12, 1, 0), 54, at(2027, 1, 10, 0), 53},
		{"for 24 months", month, at(2024, 1, 1, 0), at(2024, 2, 1, 0), at(2026, 12, 1, 0), 26, at(2026, 2, 1, 0), 25},
		{"a range to come has none", day, at(2026, 1, 1, 0), at(2026, 1, 10, 0), at(2025, 12, 31, 23), 0, time.Time{}, 91},
	} {
		buckets, values := retentionTotalsBuckets(c.granularity, c.from, c.to, c.now)
		var last time.Time
		if len(buckets) > 0 {
			last = buckets[len(buckets)-1]
		}
		if len(buckets) != c.count || !last.Equal(c.last) || values != c.values {
			t.Errorf("%s: %d buckets to %s and %d values, want %d to %s and %d", c.name, len(buckets), last, values, c.count, c.last, c.values)
		}
	}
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
	for _, c := range []struct {
		name   string
		rows   []retentionTotalsRow
		today  int
		values int
		limit  int
		want   []string
	}{
		{"everybody counts, whoever did nothing too", []retentionTotalsRow{
			joined(1, 2), did(1, 1, 10, "USD"), did(1, 2, 4, "USD"), joined(2, 1),
		}, 3, 91, 10, []string{
			"everybody, 3: 10 14 over [3 2]",
			"all, 3: 10 14 over [3 2]",
			"all, 1 Jan 00:00, 2: 10 14",
			"all, 2 Jan 00:00, 1: 0",
			"USD",
		}},
		{"what comes too late or today adds nothing", []retentionTotalsRow{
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
		{"the groups with the most people stay", []retentionTotalsRow{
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
		{"groups of one size go by name", []retentionTotalsRow{
			joined(1, 1, "b"), joined(1, 1, "a!"), joined(1, 1, "a"),
		}, 1, 91, 1, []string{
			"everybody, 3:",
			"a, 1:", "a, 1 Jan 00:00, 1:",
			"$others, 2:", "$others, 1 Jan 00:00, 2:",
		}},
		{"groups whose values have a NUL", []retentionTotalsRow{
			joined(1, 1, "a\x00b", "c"), joined(1, 2, "a", "b\x00c"),
		}, 1, 91, 10, []string{
			"everybody, 3:",
			"a/b\x00c, 2:", "a/b\x00c, 1 Jan 00:00, 2:",
			"a\x00b/c, 1:", "a\x00b/c, 1 Jan 00:00, 1:",
		}},
		{"currencies are named once", []retentionTotalsRow{
			joined(1, 1), did(1, 1, 1, "USD"), did(1, 1, 1, "EUR"), did(1, 2, 1, "USD"), did(1, 2, 1, ""),
		}, 3, 91, 10, []string{
			"everybody, 1: 2 4 over [1 1]",
			"all, 1: 2 4 over [1 1]",
			"all, 1 Jan 00:00, 1: 2 4",
			"EUR USD",
		}},
		{"nobody joined", nil, 3, 91, 10, []string{"everybody, 0:"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var properties []string
			if len(c.rows) > 0 {
				properties = []string{"campaign", "source"}[:len(c.rows[0].Breakdowns)]
			}
			buckets := chartBuckets(insightsv1.Granularity_GRANULARITY_DAY, day(1), day(c.today+1))
			got, err := groupRetentionTotals(t.Context(), c.rows, properties, c.limit, buckets, c.values)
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
	got, err := groupRetentionTotals(t.Context(), []retentionTotalsRow{
		{CohortTime: day(1, 1), Time: day(1, 1), People: 1},
		{CohortTime: day(1, 1), Time: day(1, 23), Value: 5},
	}, nil, 10, []time.Time{day(1, 0), day(2, 0), day(3, 0)}, 91)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"everybody, 1: 0 5 over [1 1]", "all, 1: 0 5 over [1 1]", "all, 1 Jan 00:00, 1: 0 5"}
	if lines := RetentionTotalsLines(got); !slices.Equal(lines, want) {
		t.Errorf("got %q, want %q", lines, want)
	}
}

// A year by day fits 14 groups and "$others", and one group more doesn't.
func TestRetentionTotalsLimit(t *testing.T) {
	first := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	buckets := chartBuckets(insightsv1.Granularity_GRANULARITY_DAY, first, first.AddDate(0, 0, 365+91))
	var rows []retentionTotalsRow
	for group := range 16 {
		for _, day := range buckets[:365] {
			rows = append(rows, retentionTotalsRow{CohortTime: day, Time: day, People: 1, Breakdowns: []string{strconv.Itoa(group)}})
		}
	}
	for limit, want := range map[int]error{14: nil, 15: errTooMuchMemory} {
		if _, err := groupRetentionTotals(t.Context(), rows, []string{"campaign"}, limit, buckets, 91); !errors.Is(err, want) {
			t.Errorf("%d groups: err = %v, want %v", limit, err, want)
		}
	}
}
