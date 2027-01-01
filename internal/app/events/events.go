// Package events is the operator CLI behind `pug events`. It lists the batches of events that
// the events worker gave up on. A restore finds the events ClickHouse doesn't have, sends them
// back to the worker, and clears a batch from the DLQ once its events are stored.
package events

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
)

type CLI struct {
	nats     *natsworker.NATSClient
	accepted jetstream.Stream // every batch the API took
	dlq      jetstream.Stream // a second copy of those the worker gave up on
	ch       *clickhouse.Conn
	pg       *pgxpool.Pool

	patience time.Duration // with a worker that finishes nothing
}

// New connects only to NATS, so that the DLQ can be listed while a database is down.
func New(ctx context.Context) (*CLI, error) {
	client, err := natsworker.New(ctx)
	if err != nil {
		return nil, err
	}
	c := &CLI{nats: client, patience: 3 * time.Minute} // The worker's five tries of a batch take less.
	js := client.GetJetStream()
	accepted, err := js.Stream(ctx, natsworker.EventsStream)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("look up the %s stream: %w", natsworker.EventsStream, err)
	}
	dlq, err := js.Stream(ctx, natsworker.DLQEventsStream)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("look up the %s stream: %w", natsworker.DLQEventsStream, err)
	}
	c.accepted, c.dlq = accepted, dlq
	return c, nil
}

func (c *CLI) Close() {
	if c.pg != nil {
		c.pg.Close()
	}
	if c.ch != nil {
		_ = c.ch.Close()
	}
	c.nats.Close()
}

// openStores also prints which servers a restore uses, since .env fills in what isn't exported.
func (c *CLI) openStores(ctx context.Context, out io.Writer) error {
	var chCfg clickhouse.Config
	var pgCfg postgres.Config
	if err := errors.Join(envconfig.Process(ctx, &chCfg), envconfig.Process(ctx, &pgCfg)); err != nil {
		return err
	}
	chAt, err := ch.ParseDSN(chCfg.URL)
	if err != nil {
		return fmt.Errorf("read CLICKHOUSE_URL: %w", err)
	}
	if c.ch, err = clickhouse.NewWriterPool(ctx, &chCfg); err != nil {
		return fmt.Errorf("connect to ClickHouse: %w", err)
	}
	if c.pg, err = postgres.NewWriterPool(ctx, &pgCfg); err != nil {
		return fmt.Errorf("connect to Postgres: %w", err)
	}
	pgAt := c.pg.Config().ConnConfig
	fmt.Fprintf(out, "Using NATS at %s, ClickHouse at %s/%s and Postgres at %s:%d/%s.\n", c.nats.Address(),
		strings.Join(chAt.Addr, ","), chAt.Auth.Database, pgAt.Host, pgAt.Port, pgAt.Database)
	return nil
}
