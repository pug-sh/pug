package rollup30m

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// TestCleanupContextHasNoDeadline pins that a run cleans up under a context
// with no deadline, though its own had one and is done: clickhouse-go sends a
// deadline on as max_execution_time, which a profile can forbid the user to
// change. The context still ends, by a cancel, unlockTimeout later.
func TestCleanupContextHasNoDeadline(t *testing.T) {
	old := unlockTimeout
	unlockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { unlockTimeout = old })
	parent, cancelParent := context.WithTimeout(t.Context(), time.Hour)
	cancelParent()

	ctx, cancel := cleanupContext(parent)
	defer cancel()
	if d, ok := ctx.Deadline(); ok {
		t.Fatalf("the cleanup context has a deadline, %s", d)
	}
	if ctx.Err() != nil {
		t.Fatal("the cleanup context ended with the run's")
	}
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the cleanup context didn't end after unlockTimeout")
	}
}

// TestMonthTime pins the deadline a month runs under, given the time asked
// for and what the ClickHouse user's profile lets it send: clickhouse-go sends
// a deadline plus 5 seconds as max_execution_time, so a month's deadline stays
// 6 seconds under a cap.
func TestMonthTime(t *testing.T) {
	capped := func(d time.Duration) profile { return profile{capped: true, timeCap: d} }
	floored := func(d time.Duration) profile { return profile{floored: true, timeMin: d} }
	// A max_execution_time the user can't change, at d.
	fixedAt := func(d time.Duration) profile { return profile{timeFixed: true, timeFixedAt: d} }
	// A cap and a minimum on max_execution_time.
	bounded := func(lo, hi time.Duration) profile {
		return profile{capped: true, timeCap: hi, floored: true, timeMin: lo}
	}
	// Values of max_execution_time the profile refuses.
	refuses := func(p profile, ds ...time.Duration) profile {
		p.timeDisallowed = ds
		return p
	}
	for _, c := range []struct {
		name  string
		asked time.Duration
		p     profile
		want  time.Duration
		err   string
	}{
		{"no cap, the default", 0, profile{}, DefaultMaxExecutionTime, ""},
		{"no cap, asked", 90 * time.Minute, profile{}, 90 * time.Minute, ""},
		{"a cap over the default", 0, capped(2 * time.Hour), DefaultMaxExecutionTime, ""},
		{"a cap under the default", 0, capped(600500 * time.Millisecond), 594500 * time.Millisecond, ""},
		{"asked under the cap", 10 * time.Minute, capped(time.Hour), 10 * time.Minute, ""},
		{"asked at what the cap allows", 594 * time.Second, capped(600 * time.Second), 594 * time.Second, ""},
		{"asked over what the cap allows", 595 * time.Second, capped(600 * time.Second), 0, "at most 9m54s"},
		{"a cap that leaves no time", 0, capped(7 * time.Second), 0, "raise the cap"},
		{"a cap of 0", 0, capped(0), 0, "raise the cap"},
		{"fixed at no limit, the default", 0, profile{timeFixed: true}, 0, ""},
		{"fixed at no limit, asked", time.Hour, profile{timeFixed: true}, 0, "drop the flag"},
		{"fixed at whole seconds, the default", 0, fixedAt(10 * time.Minute), 10*time.Minute - 4*time.Second - time.Millisecond, ""},
		{"fixed at whole seconds, asked", time.Hour, fixedAt(10 * time.Minute), 0, "drop the flag"},
		{"fixed at 7 seconds", 0, fixedAt(7 * time.Second), 2999 * time.Millisecond, ""},
		{"fixed under 7 seconds", 0, fixedAt(6 * time.Second), 0, ""},
		{"fixed at a fraction of a second", 0, fixedAt(600500 * time.Millisecond), 0, ""},
		{"a minimum under the default", 0, floored(time.Minute), DefaultMaxExecutionTime, ""},
		{"a minimum over the default", 0, floored(2 * time.Hour), 2 * time.Hour, ""},
		{"asked at the minimum", time.Minute, floored(time.Minute), time.Minute, ""},
		{"asked under the minimum", 59 * time.Second, floored(time.Minute), 0, "at least 1m0s"},
		{"a minimum and a cap, the default", 0, bounded(time.Minute, 10*time.Minute), 594 * time.Second, ""},
		{"a minimum and a cap, asked under the minimum", 10 * time.Second, bounded(time.Minute, 10*time.Minute), 0, "at least 1m0s"},
		{"a minimum over what the cap allows", 0, bounded(595*time.Second, 10*time.Minute), 0, "lower the minimum"},
		{"fixed with a minimum, the default", 0, profile{timeFixed: true, floored: true, timeMin: time.Minute}, 0, ""},
		{"the default's time, refused", 0, refuses(profile{}, 3604*time.Second), 0, "refuses 3604 for max_execution_time"},
		{"the time asked for, refused", 90 * time.Minute, refuses(profile{}, 5404*time.Second), 0, "refuses 5404 for max_execution_time"},
		{"what a cap leaves, refused", 0, refuses(capped(10*time.Minute), 598*time.Second), 0, "refuses 598 for max_execution_time"},
		{"a cap's fraction, refused", 0, refuses(capped(600500*time.Millisecond), 599*time.Second), 0, "refuses 599 for max_execution_time"},
		{"times a month doesn't send, refused", 0, refuses(profile{}, 3600*time.Second, 3605*time.Second, 3604500*time.Millisecond), DefaultMaxExecutionTime, ""},
		{"fixed, its value refused", 0, refuses(fixedAt(10*time.Minute), 10*time.Minute), 10*time.Minute - 4*time.Second - time.Millisecond, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Numeric.monthTime(t.Context(), c.asked, c.p)
			switch {
			case c.err == "" && err != nil:
				t.Fatalf("monthTime = %v", err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Fatalf("monthTime = %s, %v, want a refusal naming %q", got, err, c.err)
			case got != c.want:
				t.Errorf("monthTime = %s, want %s", got, c.want)
			}
		})
	}
}

// TestFixedDeadlineSendsTheFixedValue pins the deadline a month runs under
// where the user's profile fixes max_execution_time against how clickhouse-go
// 2.51 sends a deadline on (queryOptions, in its context.go): as
// max_execution_time, the seconds left plus 5, truncated. For up to a second
// after the deadline is set, that is the fixed value, the only one the profile
// takes.
func TestFixedDeadlineSendsTheFixedValue(t *testing.T) {
	for _, fixed := range []time.Duration{7 * time.Second, 10 * time.Minute, time.Hour, 365 * 24 * time.Hour} {
		d, ok := fixedDeadline(fixed)
		if !ok {
			t.Errorf("fixedDeadline(%s) gives no deadline", fixed)
			continue
		}
		for _, gone := range []time.Duration{0, time.Millisecond, 500 * time.Millisecond, 998 * time.Millisecond} {
			left := (d - gone).Seconds()
			if left <= 1 {
				t.Errorf("fixed at %s, %s after its deadline is set: %gs left, which clickhouse-go sends nothing for", fixed, gone, left)
			}
			if sent := int(left + 5); sent != int(fixed/time.Second) {
				t.Errorf("fixed at %s, %s after its deadline is set: clickhouse-go sends %d", fixed, gone, sent)
			}
		}
	}
	for _, fixed := range []time.Duration{0, 6 * time.Second, 600500 * time.Millisecond} {
		if d, ok := fixedDeadline(fixed); ok {
			t.Errorf("fixedDeadline(%s) = %s, want none: no deadline clickhouse-go sends on matches it", fixed, d)
		}
	}
}

// TestMemoryFix pins the --max-memory-usage a refusal names, given the
// profile's limits on max_memory_usage and on the spill, which a month sets to
// half the cap, rounded down: two caps share each spill, so a spill of at most
// n bounds the cap at 2n+1, and one fixed at n leaves it 2n or 2n+1. Where the
// profile refuses the cap asked for, or its spill, it names the nearest cap
// that meets every limit, next to a refused value, before the profile's own
// value.
func TestMemoryFix(t *testing.T) {
	const asked = 4294967296
	limits := func(l map[string]limit) profile { return profile{limits: l} }
	for _, c := range []struct {
		name string
		p    profile
		want string // the cap named, or "" for none
	}{
		{"a spill maximum and a memory minimum one over twice it", limits(map[string]limit{
			"max_memory_usage":                   {value: "0", min: "2147483649"},
			"max_bytes_before_external_group_by": {value: "0", max: "1073741824"},
		}), "2147483649"},
		{"a fixed spill and a memory minimum one over twice it", limits(map[string]limit{
			"max_memory_usage":                   {value: "0", min: "2147483649"},
			"max_bytes_before_external_group_by": {value: "1073741824", fixed: true},
		}), "2147483649"},
		{"a spill maximum too large to double", limits(map[string]limit{
			"max_memory_usage":                   {value: "0", min: "18446744073709551615"},
			"max_bytes_before_external_group_by": {value: "0", max: "18446744073709551615"},
		}), "18446744073709551615"},
		{"a spill maximum under what a memory minimum allows", limits(map[string]limit{
			"max_memory_usage":                   {value: "0", min: "2147483650"},
			"max_bytes_before_external_group_by": {value: "0", max: "1073741824"},
		}), ""},
		{"the cap asked for, refused", limits(map[string]limit{
			"max_memory_usage": {value: "0", disallowed: []string{"4294967296"}},
		}), "4294967295"},
		{"the spill of the cap asked for, refused", limits(map[string]limit{
			"max_bytes_before_external_group_by": {value: "0", disallowed: []string{"2147483648"}},
		}), "4294967295"},
		{"a cap and a spill refused next to the cap asked for", limits(map[string]limit{
			"max_memory_usage":                   {value: "0", disallowed: []string{"4294967295"}},
			"max_bytes_before_external_group_by": {value: "0", disallowed: []string{"2147483648"}},
		}), "4294967294"},
		{"the cap asked for, refused, under the profile's own", limits(map[string]limit{
			"max_memory_usage": {value: "8589934592", disallowed: []string{"4294967296"}},
		}), "4294967295"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := Numeric.memoryFix(c.p, asked, false, "change the profile")
			if c.want == "" {
				if !strings.Contains(got, "no --max-memory-usage meets") {
					t.Errorf("memoryFix = %q, want that no cap meets the limits", got)
				}
				return
			}
			if want := " --max-memory-usage " + c.want + ", "; !strings.Contains(got, want) {
				t.Errorf("memoryFix = %q, want it to name%s", got, strings.TrimSuffix(want, ", "))
			}
		})
	}
}

func TestCeilSecond(t *testing.T) {
	for _, c := range []struct{ in, want time.Time }{
		{time.Date(2026, 12, 9, 23, 19, 59, 400_000_000, time.UTC), time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC)},
		{time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC), time.Date(2026, 12, 9, 23, 20, 0, 0, time.UTC)},
	} {
		if got := ceilSecond(c.in); !got.Equal(c.want) {
			t.Errorf("ceilSecond(%s) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestUTCDateTime64(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	if got, want := utcDateTime64(time.Date(2026, 12, 10, 5, 30, 0, 0, ist)), "toDateTime64('2026-12-10 00:00:00', 3, 'UTC')"; got != want {
		t.Errorf("utcDateTime64 = %s, want %s", got, want)
	}
}

// TestDimColumnsMatchSelect pins DimColumns to the view: for every dimension in
// Select's ARRAY JOIN, its single-dimension expressions are Select's with
// dim_name and dim_value read from that tuple, so an edge row equals the
// view's row.
func TestDimColumnsMatchSelect(t *testing.T) {
	tuples := regexp.MustCompile(`\('(\$[A-Za-z_]+)', (.+)\),?\n`).FindAllStringSubmatch(Select, -1)
	if len(tuples) != 21 || len(tuples) != len(dims) {
		t.Fatalf("found %d dimensions in Select and %d in dims, want 21 each", len(tuples), len(dims))
	}
	if !strings.HasPrefix(Select, "SELECT\n    "+selectColumns("dim.1", "dim.2")+"\nFROM events\n") {
		t.Fatalf("Select's columns aren't selectColumns':\n%s", Select)
	}
	for i, m := range tuples {
		if dims[i].name != m[1] {
			t.Errorf("dims[%d] = %q, Select's is %q", i, dims[i].name, m[1])
		}
		name, value := m[1], m[2]
		got, ok := DimColumns(name)
		if !ok {
			t.Errorf("DimColumns(%q) not found", name)
			continue
		}
		want := strings.Replace(strings.Replace(selectColumns("dim.1", "dim.2"),
			"dim.1 AS dim_name", "'"+name+"' AS dim_name", 1),
			"dim.2 AS dim_value", value+" AS dim_value", 1)
		if got != want {
			t.Errorf("DimColumns(%q):\n%s\nwant:\n%s", name, got, want)
		}
	}
	squash := func(s string) string { return strings.Join(strings.Fields(s), "") }
	if want := "ARRAY JOIN " + DimTuples() + " AS dim"; !strings.HasSuffix(squash(Select), squash(want)) {
		t.Errorf("DimTuples isn't Select's array:\n%s", DimTuples())
	}
	if _, ok := DimColumns("screenName"); ok {
		t.Error("DimColumns found a dimension the rollup doesn't hold")
	}
	if _, ok := DimColumns("$country'); DROP TABLE events; --"); ok {
		t.Error("DimColumns found a name outside the list")
	}
}

// TestColumnsInSelectOrder pins each rollup's column constant and table column
// list to the names its view selects, in order, and the numeric rollup's edge
// reads to them too: insights unions a table's columns with rows read from
// events at a window's edges, and UNION ALL matches columns by position.
func TestColumnsInSelectOrder(t *testing.T) {
	events, values, _ := NumericEdgeColumns("dur")
	for _, tc := range []struct {
		r       *Rollup
		columns string
		selects []string
	}{
		{Events, Columns, []string{selectList(t, Events.selectSQL), selectColumns("n", "v")}},
		{Numeric, NumericColumns, []string{selectList(t, Numeric.selectSQL), events, values}},
	} {
		for _, sel := range tc.selects {
			if got := columnNames(sel); got != tc.columns {
				t.Errorf("%s: a select names %q, the columns are %q:\n%s", tc.r.Table(), got, tc.columns, sel)
			}
		}
		var table []string
		for _, c := range tc.r.TableColumns() {
			table = append(table, c.Name)
		}
		if got := strings.Join(table, ", "); got != tc.columns {
			t.Errorf("%s: TableColumns names %q, the columns are %q", tc.r.Table(), got, tc.columns)
		}
	}
}

// selectList returns the expressions a view's SELECT lists before FROM events.
func selectList(t *testing.T, query string) string {
	t.Helper()
	list, ok := strings.CutPrefix(query, "SELECT\n    ")
	if !ok {
		t.Fatalf("not a SELECT:\n%s", query)
	}
	list, _, ok = strings.Cut(list, "\nFROM events\n")
	if !ok {
		t.Fatalf("not a SELECT over events:\n%s", query)
	}
	return list
}

// columnNames returns the names a select list gives its columns, in order and
// comma-separated.
func columnNames(list string) string {
	var names []string
	for col := range strings.SplitSeq(list, ",\n") {
		f := strings.Fields(col)
		names = append(names, f[len(f)-1])
	}
	return strings.Join(names, ", ")
}

// TestNumericSelectReadsValuesThroughChq pins the numeric rollup's reads of a
// value to the raw aggregations': the view reads each map value, and an edge
// read the property, through chq's text and number functions
// (numeric-rollup.md, section 1).
func TestNumericSelectReadsValuesThroughChq(t *testing.T) {
	if want := chq.NumberExpr(chq.VariantTextExpr("v")); !strings.Contains(Numeric.selectSQL, want) {
		t.Errorf("the view doesn't read values as %s:\n%s", want, Numeric.selectSQL)
	}
	_, values, hasValue := NumericEdgeColumns("dur")
	n := chq.NumberExpr(chq.PropertyExpr("dur"))
	if want := "isNotNull(" + n + ")"; hasValue != want {
		t.Errorf("hasValue = %s, want %s", hasValue, want)
	}
	for _, want := range []string{"sum(assumeNotNull(" + n + ")) AS value_sum", "min(assumeNotNull(" + n + ")) AS value_min", "max(assumeNotNull(" + n + ")) AS value_max"} {
		if !strings.Contains(values, want) {
			t.Errorf("the edge's values don't hold %s:\n%s", want, values)
		}
	}
}
