// Package profiles is the operator CLI behind `pug profiles`. It lists the changes to people that
// the profile workers gave up on. A profile changes, unlike an event, so a restore can't just send
// an old change again: it sends what is still true of it.
package profiles

import (
	"context"

	"github.com/pug-sh/pug/internal/app/dlq"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
)

type CLI struct{ *dlq.Queue }

func New(ctx context.Context) (*CLI, error) {
	q, err := dlq.Open(ctx, natsworker.ProfilesStream, natsworker.DLQProfilesStream)
	if err != nil {
		return nil, err
	}
	return &CLI{q}, nil
}
