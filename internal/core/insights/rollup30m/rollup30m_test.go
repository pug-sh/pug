package rollup30m

import (
	"regexp"
	"strings"
	"testing"
	"time"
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

// TestColumnsInSelectOrder pins Columns and the table's column list to
// selectColumns' names, in order: insights unions the table's Columns with
// DimColumns' rows, and UNION ALL matches columns by position.
func TestColumnsInSelectOrder(t *testing.T) {
	var names []string
	for col := range strings.SplitSeq(selectColumns("n", "v"), ",\n") {
		f := strings.Fields(col)
		names = append(names, f[len(f)-1])
	}
	if got := strings.Join(names, ", "); got != Columns {
		t.Errorf("selectColumns names %q, Columns is %q", got, Columns)
	}
	var table []string
	for _, c := range Events.TableColumns() {
		table = append(table, c.Name)
	}
	if got := strings.Join(table, ", "); got != Columns {
		t.Errorf("Events.TableColumns names %q, Columns is %q", got, Columns)
	}
}
