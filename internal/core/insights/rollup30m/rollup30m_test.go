package rollup30m

import (
	"regexp"
	"strings"
	"testing"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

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
