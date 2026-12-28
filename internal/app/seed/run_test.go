package seed_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/app/seed"
	"github.com/pug-sh/pug/internal/app/workers/demo"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// `pug seed` refuses a wrong setting before its reset drops anything. Both stores are at a port nothing listens on, so a check behind the
// reset would fail on a connection error instead, and could never touch a real database.
func TestRunChecksItsSettingsFirst(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://pug:pug@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/none?dial_timeout=1s")
	for _, c := range []struct {
		password string
		months   int
		want     string
	}{
		{"too-short", 1, "PUG_DEMO_ADMIN_PASSWORD"},
		{"", 0, "1 to 6 months"},
		{"", 7, "1 to 6 months"},
	} {
		t.Setenv("PUG_DEMO_ADMIN_PASSWORD", c.password)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		err := seed.Run(ctx, seed.Options{Months: c.months})
		cancel()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("with password %q and %d months: err = %v, want one about %s", c.password, c.months, err, c.want)
		}
	}
}

// While a demo worker plays, `pug seed` leaves its databases alone.
func TestRunStopsBesideAWorker(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg, ctx := testutil.SetupPostgres(t).PgW, t.Context()
	t.Setenv("DATABASE_URL", pg.Config().ConnString())
	t.Setenv("CLICKHOUSE_URL", "clickhouse://127.0.0.1:1/none?dial_timeout=1s")
	lock, err := demo.TakeLock(ctx, pg)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close(ctx)
	if err := seed.Run(ctx, seed.Options{Months: 1}); !errors.Is(err, demo.ErrBusy) {
		t.Errorf("Run beside a worker: err = %v, want ErrBusy", err)
	}
	if _, err := pg.Exec(ctx, "select from projects"); err != nil {
		t.Errorf("Run dropped the tables beside a worker: %v", err)
	}
}
