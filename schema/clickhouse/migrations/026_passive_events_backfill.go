package migrations

import (
	"context"
	"database/sql"

	"github.com/pug-sh/pug/internal/core/profiles/lastknown"
)

// upPassiveEventsBackfill tells the active events of before migration 025 from the
// passive ones, for the people who had any of those. One that was cut off starts over
// without harm. It has no Down of its own: 025's drops the columns.
func upPassiveEventsBackfill(ctx context.Context, db *sql.DB) error {
	return lastknown.BackfillActive(ctx, db)
}
