// Package dlq is what `pug events` and `pug profiles` share. When a worker gives up on a message,
// a copy goes to a dead letter queue, the DLQ. Both commands read it, look in the databases for
// what is missing, send that to the worker again, and wait for it.
package dlq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/sethvargo/go-envconfig"

	"github.com/pug-sh/pug/internal/deps/clickhouse"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// Queue is a stream, the DLQ of its workers, and the databases they store its messages in.
type Queue struct {
	NATS       *natsworker.NATSClient
	Accepted   jetstream.Stream // every message, stored or not
	DLQ        jetstream.Stream // a second copy of those a worker gave up on
	ClickHouse *clickhouse.Conn
	Postgres   *pgxpool.Pool

	Patience time.Duration // with a worker that finishes nothing
}

// Open connects only to NATS, so that the DLQ can be listed while a database is down.
func Open(ctx context.Context, accepted, dlq string) (*Queue, error) {
	client, err := natsworker.New(ctx)
	if err != nil {
		return nil, err
	}
	q := &Queue{NATS: client, Patience: 3 * time.Minute} // A worker's five tries of a message take less.
	js := client.GetJetStream()
	if q.Accepted, err = js.Stream(ctx, accepted); err != nil {
		client.Close()
		return nil, fmt.Errorf("look up the %s stream: %w", accepted, err)
	}
	if q.DLQ, err = js.Stream(ctx, dlq); err != nil {
		client.Close()
		return nil, fmt.Errorf("look up the %s stream: %w", dlq, err)
	}
	return q, nil
}

func (q *Queue) Close() {
	if q.Postgres != nil {
		q.Postgres.Close()
	}
	if q.ClickHouse != nil {
		_ = q.ClickHouse.Close()
	}
	q.NATS.Close()
}

// OpenStores also prints which servers a restore uses, since .env fills in what isn't exported.
func (q *Queue) OpenStores(ctx context.Context, out io.Writer) error {
	var chCfg clickhouse.Config
	var pgCfg postgres.Config
	if err := errors.Join(envconfig.Process(ctx, &chCfg), envconfig.Process(ctx, &pgCfg)); err != nil {
		return err
	}
	chAt, err := ch.ParseDSN(chCfg.URL)
	if err != nil {
		return fmt.Errorf("read CLICKHOUSE_URL: %w", err)
	}
	if q.ClickHouse, err = clickhouse.NewWriterPool(ctx, &chCfg); err != nil {
		return fmt.Errorf("connect to ClickHouse: %w", err)
	}
	if q.Postgres, err = postgres.NewWriterPool(ctx, &pgCfg); err != nil {
		return fmt.Errorf("connect to Postgres: %w", err)
	}
	pgAt := q.Postgres.Config().ConnConfig
	fmt.Fprintf(out, "Using NATS at %s, ClickHouse at %s/%s and Postgres at %s:%d/%s.\n", q.NATS.Address(),
		strings.Join(chAt.Addr, ","), chAt.Auth.Database, pgAt.Host, pgAt.Port, pgAt.Database)
	return nil
}

// KnownProjects has those of these projects that Postgres knows, true if deleted.
func (q *Queue) KnownProjects(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := dbread.New(q.Postgres).ListKnownProjects(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("look projects up in Postgres: %w", err)
	}
	deleted := make(map[string]bool, len(rows))
	for _, r := range rows {
		deleted[r.ID] = deleted[r.ID] || r.Deleted
	}
	return deleted, nil
}
