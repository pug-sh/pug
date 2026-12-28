package demo

import (
	"errors"
	"testing"
	"time"

	pgseed "github.com/pug-sh/pug/internal/app/seed/postgres"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/testutil"
)

// Whoever has the lock keeps others out until it ends, or until it loses its connection, which it notices before it writes again.
func TestLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	pg, ctx := testutil.SetupPostgres(t).PgW, t.Context()
	project, _, err := pgseed.SeedAccount(ctx, pg, false)
	if err != nil {
		t.Fatal(err)
	}
	take := func(who string) *Lock {
		t.Helper()
		for start := time.Now(); ; time.Sleep(20 * time.Millisecond) { // Postgres ends a closed connection a moment later.
			l, err := TakeLock(ctx, pg)
			if err == nil {
				if _, err := TakeLock(ctx, pg); !errors.Is(err, ErrBusy) {
					t.Errorf("while the %s has the lock, another try gets %v, want ErrBusy", who, err)
				}
				return l
			}
			if !errors.Is(err, ErrBusy) || time.Since(start) > 10*time.Second {
				t.Fatalf("the %s can't take the lock: %v", who, err)
			}
		}
	}

	first := take("first")
	first.Close(ctx)
	second := take("second")
	if err := first.check(ctx, project.ID); err == nil {
		t.Error("the lock was given back, but its check says nothing")
	}
	if err := second.check(ctx, project.ID); err != nil {
		t.Errorf("the lock is held, but its check says %v", err)
	}
	if _, err := pg.Exec(ctx, "select pg_terminate_backend($1, 10000)", second.conn.PgConn().PID()); err != nil {
		t.Fatal(err)
	}
	third := take("third")
	defer third.Close(ctx)
	if err := second.check(ctx, project.ID); err == nil || errors.Is(err, errDeleted) {
		t.Errorf("the lock is lost, but its check says %v", err)
	}

	if _, err := projects.NewService(pg, pg, nil).DeleteProjectByOperator(ctx, project.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := third.check(ctx, project.ID); !errors.Is(err, errDeleted) {
		t.Errorf("the project is deleted, but the check says %v", err)
	}
}
