package erasure

import (
	"slices"
	"testing"
)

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
		got, args := checkQuery(named(t, tt.table), []pair{{"p1", "a"}})
		if got != tt.want {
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
