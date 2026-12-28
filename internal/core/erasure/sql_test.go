package erasure

import (
	"slices"
	"strings"
	"testing"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

func built(t *testing.T, q *chq.Query) (string, []any) {
	t.Helper()
	sql, args, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	return sql, args
}

func oneLine(sql string) string { return strings.Join(strings.Fields(sql), " ") }

func emptyLenOf(t *testing.T, read func([]pair) *chq.Query) int {
	t.Helper()
	n, err := emptyQueryLen(read)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// named is the table erasure deletes from by that name.
func named(t *testing.T, name string) table {
	t.Helper()
	for _, tb := range tables {
		if tb.name == name {
			return tb
		}
	}
	t.Fatalf("erasure doesn't delete from %s", name)
	return table{}
}

func TestMarker(t *testing.T) {
	if got, want := marker("b1", 3), `'erasure:b1:3' != ''`; got != want {
		t.Errorf("marker = %q, want %q", got, want)
	}
}

func TestWhere(t *testing.T) {
	tests := []struct {
		name     string
		pairs    []pair
		wantSQL  string
		wantArgs []any
	}{
		{
			name:  "two projects, three pairs",
			pairs: []pair{{"p1", "a"}, {"p1", "b"}, {"p2", "c"}},
			wantSQL: "project_id IN (?, ?) AND distinct_id IN (?, ?, ?)" +
				" AND (project_id, distinct_id) IN ((?, ?), (?, ?), (?, ?))",
			wantArgs: []any{"p1", "p2", "a", "b", "c", "p1", "a", "p1", "b", "p2", "c"},
		},
		{
			// Two projects can share an identifier, and two requests can freeze the same one.
			name:     "each project, identifier and tuple listed once",
			pairs:    []pair{{"p1", "a"}, {"p2", "a"}, {"p1", "a"}},
			wantSQL:  "project_id IN (?, ?) AND distinct_id IN (?) AND (project_id, distinct_id) IN ((?, ?), (?, ?))",
			wantArgs: []any{"p1", "p2", "a", "p1", "a", "p2", "a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, args := where(named(t, "events"), tt.pairs)
			if got != tt.wantSQL {
				t.Errorf("where =\n %q\nwant\n %q", got, tt.wantSQL)
			}
			if !slices.Equal(args, tt.wantArgs) {
				t.Errorf("args = %q, want %q", args, tt.wantArgs)
			}
		})
	}
}

func TestDeleteStatement(t *testing.T) {
	got, args := deleteStatement(named(t, "events"), "b1", 0, []pair{{"p1", "a"}})
	want := "ALTER TABLE events DELETE WHERE project_id IN (?) AND distinct_id IN (?)" +
		" AND (project_id, distinct_id) IN ((?, ?)) AND 'erasure:b1:0' != '' SETTINGS mutations_sync = 0"
	if got != want {
		t.Errorf("deleteStatement =\n %q\nwant\n %q", got, want)
	}
	if want := []any{"p1", "a", "p1", "a"}; !slices.Equal(args, want) {
		t.Errorf("args = %q, want %q", args, want)
	}
}

// The row check reads each pair's earliest row where rows carry insert_time, and on
// distinct_id_activity_states, which has none, whether the pair has a row at all.
func TestCheckQuery(t *testing.T) {
	tests := []struct {
		table string
		want  string
	}{
		{"events", "SELECT project_id, distinct_id, min(insert_time) FROM events WHERE project_id IN (?)" +
			" AND distinct_id IN (?) AND (project_id, distinct_id) IN ((?, ?)) GROUP BY project_id, distinct_id"},
		{"distinct_id_activity_states", "SELECT DISTINCT project_id, distinct_id FROM distinct_id_activity_states" +
			" WHERE project_id IN (?) AND distinct_id IN (?) AND (project_id, distinct_id) IN ((?, ?))"},
		{"profile_aliases", "SELECT project_id, profile_id, min(insert_time) FROM profile_aliases WHERE project_id IN (?)" +
			" AND profile_id IN (?) AND (project_id, profile_id) IN ((?, ?)) GROUP BY project_id, profile_id"},
		{"profiles", "SELECT project_id, id, min(insert_time) FROM profiles WHERE project_id IN (?)" +
			" AND id IN (?) AND (project_id, id) IN ((?, ?)) GROUP BY project_id, id"},
	}
	for _, tt := range tests {
		sql, args := built(t, checkQuery(named(t, tt.table), []pair{{"p1", "a"}}))
		if got := oneLine(sql); got != tt.want {
			t.Errorf("checkQuery(%s) =\n %q\nwant\n %q", tt.table, got, tt.want)
		}
		if want := []any{"p1", "a", "p1", "a"}; !slices.Equal(args, want) {
			t.Errorf("checkQuery(%s) args = %q, want %q", tt.table, args, want)
		}
	}
}

// clickhouse-go quotes a bound string and escapes each backslash, quote and NUL byte with one more
// byte.
func TestRenderedLen(t *testing.T) {
	tests := []struct {
		query string
		args  []any
		want  int
	}{
		{"a = ?", []any{"o'b\\c"}, 4 + 9},
		{"a = ? AND b = ?", []any{"x\x00", "y"}, 13 + 5 + 3},
		{"a IN (?, ?)", []any{"", "''"}, 9 + 2 + 6},
	}
	for _, tt := range tests {
		if got := renderedLen(tt.query, tt.args); got != tt.want {
			t.Errorf("renderedLen(%q, %q) = %d, want %d", tt.query, tt.args, got, tt.want)
		}
	}
}

func TestReadQueries(t *testing.T) {
	pairs := []pair{{"p1", "a"}}
	tests := []struct {
		name string
		read func([]pair) *chq.Query
		want string
	}{
		{"aliasQuery", aliasQuery,
			"SELECT DISTINCT project_id, profile_id, alias_id FROM profile_aliases FINAL WHERE " +
				"project_id IN (?) AND profile_id IN (?) AND (project_id, profile_id) IN ((?, ?))"},
		{"countQuery", countQuery,
			"SELECT project_id, distinct_id, count() FROM events WHERE " +
				"project_id IN (?) AND distinct_id IN (?) AND (project_id, distinct_id) IN ((?, ?)) " +
				"GROUP BY project_id, distinct_id"},
	}
	for _, tt := range tests {
		sql, args := built(t, tt.read(pairs))
		if got := oneLine(sql); got != tt.want {
			t.Errorf("%s =\n %q\nwant\n %q", tt.name, got, tt.want)
		}
		if want := []any{"p1", "a", "p1", "a"}; !slices.Equal(args, want) {
			t.Errorf("%s args = %q, want %q", tt.name, args, want)
		}
	}
}

// A read is cut into queries that each keep within the limits, in order. A pair too long for a
// query of its own is left out, and doesn't split the run around it.
func TestChunks(t *testing.T) {
	long := strings.Repeat("x", 600)
	pairs := []pair{{"p1", "a"}, {"p1", "b"}, {"p2", "c"}, {"p1", long}, {"p2", "d"}, {"p2", "e"}}
	lim := limits{tuples: 2, bytes: 1000}
	empty := emptyLenOf(t, countQuery)

	runs, tooLong := chunks(pairs, empty, lim)

	want := [][]pair{{{"p1", "a"}, {"p1", "b"}}, {{"p2", "c"}, {"p2", "d"}}, {{"p2", "e"}}}
	if !slices.EqualFunc(runs, want, slices.Equal) {
		t.Errorf("runs %q, want %q", runs, want)
	}
	if wantLong := []pair{{"p1", long}}; !slices.Equal(tooLong, wantLong) {
		t.Errorf("too long %d pairs, want the one %d-byte identifier", len(tooLong), len(long))
	}
	for _, run := range runs {
		if q, args := built(t, countQuery(run)); renderedLen(q, args) > lim.bytes {
			t.Errorf("the query for %q binds to %d bytes, past %d", run, renderedLen(q, args), lim.bytes)
		}
	}
	if q, args := built(t, countQuery([]pair{{"p1", long}})); renderedLen(q, args) <= lim.bytes {
		t.Errorf("the long identifier's own query binds to %d bytes, within %d", renderedLen(q, args), lim.bytes)
	}
}

// The freeze fails a request it can't read as too long for a delete statement, which holds
// because a delete statement on the table is never shorter than the read for the same pairs.
func TestReadsAreNoLongerThanDeletes(t *testing.T) {
	for _, tt := range []struct {
		name  string
		read  func([]pair) *chq.Query
		table string
	}{
		{"countQuery", countQuery, "events"},
		{"aliasQuery", aliasQuery, "profile_aliases"},
		{"checkQuery on events", checkOn(named(t, "events")), "events"},
		{"checkQuery on distinct_id_activity_states", checkOn(named(t, "distinct_id_activity_states")), "distinct_id_activity_states"},
		{"checkQuery on profile_aliases", checkOn(named(t, "profile_aliases")), "profile_aliases"},
		{"checkQuery on profiles", checkOn(named(t, "profiles")), "profiles"},
	} {
		if r, d := emptyLenOf(t, tt.read), emptyLen(named(t, tt.table), 0); r > d {
			t.Errorf("the empty %s is %d bytes, longer than the empty delete on %s, %d", tt.name, r, tt.table, d)
		}
	}
}

// A profile id too long for the alias read is one of its request's identifiers, and the count
// fails the request for it, as long as the count is no shorter a query.
func TestAliasQueryIsNoLongerThanCountQuery(t *testing.T) {
	if a, c := emptyLenOf(t, aliasQuery), emptyLenOf(t, countQuery); a > c {
		t.Errorf("the empty alias read is %d bytes, longer than the empty count's %d", a, c)
	}
}

// checkOn is checkQuery on t.
func checkOn(t table) func([]pair) *chq.Query {
	return func(pairs []pair) *chq.Query { return checkQuery(t, pairs) }
}
