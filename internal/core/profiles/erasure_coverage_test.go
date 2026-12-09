package profiles

import (
	"maps"
	"slices"
	"testing"

	"github.com/pug-sh/pug/internal/testutil"
)

// A table a migration adds with a distinct_id column holds per-person data, so
// an erasure must either delete from it or say why not.
func TestEraseCoversEveryDistinctIDTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	var got []string
	if err := ch.Conn.QueryRow(t.Context(), `
		SELECT arraySort(groupUniqArray(c.table))
		FROM system.columns AS c
		INNER JOIN system.tables AS tb ON tb.database = c.database AND tb.name = c.table
		WHERE c.database = currentDatabase() AND c.name = 'distinct_id'
		  AND tb.engine NOT IN ('View', 'MaterializedView')`).Scan(&got); err != nil {
		t.Fatalf("list distinct_id tables: %v", err)
	}
	want := slices.Concat(erasedByDistinctID, erasedBySession, slices.Collect(maps.Keys(eraseExempt)))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("erased and exempt tables = %v, want every table with a distinct_id column: %v", want, got)
	}
}
