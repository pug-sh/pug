package clickhouse

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const migration020Path = "../../../schema/clickhouse/migrations/020_screen_name_app_version_columns.sql"

// materializedColumnPattern matches one column of an ADD COLUMN statement
// joined onto one line: its name, its type and its MATERIALIZED expression,
// which runs up to the column's COMMENT.
var materializedColumnPattern = regexp.MustCompile(`ADD COLUMN IF NOT EXISTS (\w+) (.+?) MATERIALIZED (.+?) COMMENT '`)

// TestCopiedPropertyColumnsMatchMigration020 pins copiedPropertyColumns to
// migration 020 both ways: every key's column is one the migration adds,
// every column it adds has a key, and each column's expression is exactly the
// map read of its key, so the column holds the text that read gives.
func TestCopiedPropertyColumnsMatchMigration020(t *testing.T) {
	sql, err := os.ReadFile(migration020Path)
	if err != nil {
		t.Fatalf("read migration 020: %v", err)
	}
	up, _, found := strings.Cut(string(sql), "-- +goose Down")
	if !found {
		t.Fatalf("%s has no goose Down marker", migration020Path)
	}
	var code []string
	for line := range strings.Lines(up) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "--") {
			code = append(code, line)
		}
	}
	added := map[string]string{} // column: its MATERIALIZED expression
	for _, m := range materializedColumnPattern.FindAllStringSubmatch(strings.Join(code, " "), -1) {
		added[m[1]] = m[3]
	}
	if len(added) == 0 {
		t.Fatalf("found no MATERIALIZED column in %s", migration020Path)
	}

	keyOf := map[string]string{}
	for key, col := range copiedPropertyColumns {
		keyOf[col] = key
		expr, ok := added[col]
		if !ok {
			t.Errorf("copiedPropertyColumns maps %s to %s, which migration 020 does not add", key, col)
			continue
		}
		if want := mapPropertyExpr(key, ""); expr != want {
			t.Errorf("migration 020 computes %s as\n  %s\nwant the map read of %s:\n  %s", col, expr, key, want)
		}
	}
	for col := range added {
		if _, ok := keyOf[col]; !ok {
			t.Errorf("migration 020 adds %s, which copiedPropertyColumns gives no key", col)
		}
	}
}
