package migrations

import (
	"context"
	"database/sql"

	"github.com/pug-sh/pug/internal/core/profiles/lastknown"
)

// upLastKnownBackfill gives the people who were there before migration 022 their
// last known place and client. One that was cut off starts over without harm, since
// a value written twice stays the same. It has no Down of its own: 022's drops the
// columns.
func upLastKnownBackfill(ctx context.Context, db *sql.DB) error {
	return lastknown.Backfill(ctx, db)
}
