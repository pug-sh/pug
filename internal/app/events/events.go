// Package events is the operator CLI behind `pug events`. It lists the batches of events that
// the events worker gave up on. A restore finds the events ClickHouse doesn't have, sends them
// back to the worker, and clears a batch from the DLQ once its events are stored.
package events

import (
	"context"

	"github.com/pug-sh/pug/internal/app/dlq"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
)

type CLI struct{ *dlq.Queue }

func New(ctx context.Context) (*CLI, error) {
	q, err := dlq.Open(ctx, natsworker.EventsStream, natsworker.DLQEventsStream)
	if err != nil {
		return nil, err
	}
	return &CLI{q}, nil
}

var worker = dlq.Worker{Name: "events", Consumer: natsworker.EventsConsumer, Store: "ClickHouse", One: "batch", Many: "batches"}
