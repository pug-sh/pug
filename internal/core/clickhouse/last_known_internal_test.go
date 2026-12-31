package clickhouse

import (
	"os"
	"strings"
	"testing"
)

const migration022Path = "../../../schema/clickhouse/migrations/022_last_known_place_and_client.sql"

// TestLastKnownMatchesMigration022 pins the groups to migration 022's copy of
// them: the two columns it adds, which store each group as one tuple, and what its
// view puts in them. A group that changes here needs a migration that changes the
// view and fills the rows it already wrote, and then this test's path is that
// migration's.
func TestLastKnownMatchesMigration022(t *testing.T) {
	sql, err := os.ReadFile(migration022Path)
	if err != nil {
		t.Fatalf("read migration 022: %v", err)
	}
	up, _, found := strings.Cut(string(sql), "-- +goose Down")
	if !found {
		t.Fatalf("%s has no goose Down marker", migration022Path)
	}
	up = strings.Join(strings.Fields(up), " ")

	names, exprs := LastKnownStates()
	for i, group := range []lastKnown{lastPlace, lastClient} {
		if names[i] != group.state {
			t.Errorf("LastKnownStates' column %d is %s, want %s", i, names[i], group.state)
		}
		types := strings.Join(strings.Fields(strings.Repeat("String ", len(group.columns))), ", ")
		column := "ADD COLUMN IF NOT EXISTS " + group.state + " AggregateFunction(argMax, Tuple(" + types + "), DateTime64(3))"
		if n := strings.Count(up, column); n != 1 {
			t.Errorf("migration 022 has this %d times, want once:\n  %s", n, column)
		}
		if n := strings.Count(up, exprs[i]); n != 1 {
			t.Errorf("migration 022's view has this %d times, want once:\n  %s", n, exprs[i])
		}
	}
}
