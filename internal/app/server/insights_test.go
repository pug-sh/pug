package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
)

// tenConns is a pool of ten connections to a ClickHouse that never answers.
type tenConns struct {
	chdriver.Conn
	running atomic.Int64
}

func (*tenConns) Stats() chdriver.Stats { return chdriver.Stats{MaxOpenConns: 10} }

func (c *tenConns) Query(ctx context.Context, _ string, _ ...any) (chdriver.Rows, error) {
	c.running.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// One project may use half of a server's connections, and the rest stay free for the others.
func TestAProjectMayUseHalfTheConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := &tenConns{}
		executor := newInsightsExecutor(t.Context(), &deps{ch: &chdb.Conn{Conn: pool}})
		ctx, cancel := context.WithCancel(t.Context())
		var asked sync.WaitGroup
		for range 10 {
			asked.Go(func() { _, _ = executor.QueryStringColumn(ctx, "busy", "SELECT 1", nil) })
		}
		synctest.Wait()
		if got := pool.running.Load(); got != 5 {
			t.Errorf("%d of a project's 10 queries run at once, want 5", got)
		}
		cancel()
		asked.Wait()
	})
}
