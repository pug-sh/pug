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

// busyPool is a pool of connections to a ClickHouse that never answers.
type busyPool struct {
	chdriver.Conn
	conns   int
	running atomic.Int64
}

func (p *busyPool) Stats() chdriver.Stats { return chdriver.Stats{MaxOpenConns: p.conns} }

func (p *busyPool) Query(ctx context.Context, _ string, _ ...any) (chdriver.Rows, error) {
	p.running.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// One project may use half of a server's connections, and at least one.
func TestAProjectMayUseHalfTheConnections(t *testing.T) {
	for conns, want := range map[int]int64{1: 1, 6: 3, 10: 5} {
		synctest.Test(t, func(t *testing.T) {
			pool := &busyPool{conns: conns}
			executor := newInsightsExecutor(t.Context(), &deps{ch: &chdb.Conn{Conn: pool}})
			ctx, cancel := context.WithCancel(t.Context())
			var asked sync.WaitGroup
			for range 10 {
				asked.Go(func() { _, _ = executor.QueryStringColumn(ctx, "busy", "SELECT 1", nil) })
			}
			synctest.Wait()
			if got := pool.running.Load(); got != want {
				t.Errorf("with %d connections, %d of a project's 10 queries run at once, want %d", conns, got, want)
			}
			cancel()
			asked.Wait()
		})
	}
}
