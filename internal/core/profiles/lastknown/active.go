package lastknown

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// emptyTimeout is how long ClickHouse may take to empty what BackfillActive fills in.
// Tests shorten it.
var emptyTimeout = 30 * time.Minute

// hadPassive selects the keys of whoever had a passive event, as soon as
// last_passive_state is filled in.
const hadPassive = everybody + " WHERE finalizeAggregation(last_passive_state) > toDateTime64(0, 3)"

// BackfillActive tells what people did before migration 026 from the passive events
// that came meanwhile. 026 had last_active_state and active_sessions_state start out
// with what the table said of all of somebody's events, which is right for whoever never
// had a passive one. So only the others are worked out again, from their events.
//
// A first pass fills in last_passive_state, which says who they are. A latest time never
// goes back and a set of sessions never loses one, so the other two columns are emptied
// for them, before a second pass fills those in.
//
// As with Backfill, events may come in and people may be erased all the while, and it
// can run again whenever it was cut off. Until then, whoever it had emptied a column for
// seems never to have been there.
func BackfillActive(ctx context.Context, db *sql.DB) error {
	erased := erasures{}
	failed := tellActive(ctx, db, erased)
	return finish(ctx, db, failed, erased, []string{
		// Of an erased person, the other columns hold only what came since. Their last event
		// counts as an active one until the next, since nothing says any more which it was.
		"last_active_state = last_seen_state",
		"active_sessions_state = sessions_state",
		emptied("last_passive_state"),
	})
}

func tellActive(ctx context.Context, db *sql.DB, erased erasures) error {
	names, exprs := chq.ActiveStates()
	if err := (pass{"passive events", names, exprs, "passive", everybody}).run(ctx, db, erased); err != nil {
		return err
	}
	if err := emptyActive(ctx, db); err != nil {
		return err
	}
	// This pass has to wait for inserts again. The row of one that runs now may have been
	// there to empty, while its events aren't there to read yet.
	return pass{"active events of whoever had a passive one", names, exprs, "NOT passive", hadPassive}.run(ctx, db, erased)
}

// emptyActive empties last_active_state and active_sessions_state in the rows of whoever
// had a passive event, and waits until that is done. It leaves alone what the events
// can't tell any more, since retention deletes old ones.
func emptyActive(ctx context.Context, db *sql.DB) error {
	waiting, cancel := context.WithTimeout(ctx, emptyTimeout)
	defer cancel()
	_, err := db.ExecContext(waiting, emptyQuery())
	if err == nil {
		return nil
	}
	// ClickHouse goes on with a change that nobody waits for, and everything that changes
	// the table later waits behind it, such as the deletes of erasure.
	killing, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if _, killErr := db.ExecContext(killing, "KILL MUTATION WHERE database = currentDatabase() AND table = '"+statesTable+
		"' AND position(command, '"+emptied("last_active_state")+"') > 0"); killErr != nil {
		err = errors.Join(err, fmt.Errorf("stop it: %w", killErr))
	}
	return fmt.Errorf("empty the active events of whoever had a passive one: %w", err)
}

// emptyQuery is the statement that emptyActive sends.
//
// Somebody's sessions are worked out again only if events still holds their first event,
// so that none of them is lost. When they were last active is also worked out if it holds
// any active event of theirs. If not, their last seen stands, as it did before 026.
//
// As in fillQuery, the deletes that wait on events are applied as it reads them, and the
// activity table is read as it is.
func emptyQuery() string {
	keys := func(enough string) string {
		return `(project_id, distinct_id, bot) IN (
  SELECT project_id, distinct_id, bot
  FROM (
    SELECT project_id, distinct_id, toUInt8(bot) AS bot, min(occur_time) AS oldest, countIf(NOT passive) AS active
    FROM events
    WHERE (project_id, distinct_id, toUInt8(bot)) IN (` + hadPassive + ` SETTINGS apply_mutations_on_fly = 0)
    GROUP BY project_id, distinct_id, bot
    SETTINGS apply_mutations_on_fly = 1, use_query_condition_cache = 0
  ) AS held
  INNER JOIN (
    SELECT project_id, distinct_id, bot, minMerge(first_seen_state) AS first_seen
    FROM ` + statesTable + `
    GROUP BY project_id, distinct_id, bot
  ) AS person USING (project_id, distinct_id, bot)
  WHERE ` + enough + `)`
	}
	return "ALTER TABLE " + statesTable + `
UPDATE ` + emptied("last_active_state") + " WHERE " + keys("oldest <= first_seen OR active > 0") + `,
UPDATE ` + emptied("active_sessions_state") + " WHERE " + keys("oldest <= first_seen") + `
SETTINGS mutations_sync = 1`
}
