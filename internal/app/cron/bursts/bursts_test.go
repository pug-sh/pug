package bursts

import (
	"testing"

	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestRunPasses(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	pg, ch := testutil.SetupPostgres(t), testutil.SetupClickHouse(t)
	t.Setenv("DATABASE_URL", pg.PgW.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", ch.URL)
	if err := Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}
