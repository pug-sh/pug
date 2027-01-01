package lastknown

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// emptyTimeout is how long ClickHouse may take to empty what BackfillActive fills in.
// Tests shorten it.
var emptyTimeout = 30 * time.Minute

// hadPassive is the WHERE of whoever had a passive event, as soon as last_passive_state
// is filled in.
const hadPassive = " WHERE finalizeAggregation(last_passive_state) > toDateTime64(0, 3)"

// activeColumns are the columns that BackfillActive works out again for whoever had a
// passive event. ofAll says the same of all of their events. enough is what events has to
// hold of these to tell, in the names of tellable: all of them for somebody's sessions, so
// that none is lost, and for when they were last active that, or an active one after which
// none is missing.
var activeColumns = []struct{ name, ofAll, enough string }{
	{"last_active_state", "last_seen_state", complete + " OR last_active >= whole_from"},
	{"active_sessions_state", "sessions_state", complete},
}

// BackfillActive tells what people did before migration 025 from the passive events
// that came meanwhile. 025 had last_active_state and active_sessions_state start out
// with what the table said of all of somebody's events, which is right for whoever never
// had a passive one. So only the others are worked out again, from their events.
//
// A first pass fills in last_passive_state, which says who they are. A latest time never
// goes back and a set of sessions never loses one, so the other two columns are emptied
// for them, before a second pass fills those in. Wherever events can't tell, what the
// table said stands.
//
// As with Backfill, events may come in and people may be erased all the while, and it
// can run again whenever it was cut off. Until then, whoever it had emptied a column for
// seems never to have been there.
//
// It is for the time right after 025 and not for a later change of what is passive. By
// then the view has told passive events apart for people whom events can't tell any more,
// and keepUntold would count those as active again.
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
	if err := (pass{"active events of whoever had a passive one", names, exprs, "NOT passive", hadPassive}).run(ctx, db, erased); err != nil {
		return err
	}
	return keepUntold(ctx, db)
}

// emptyActive empties the active columns in the rows of whoever had a passive event, if
// events can tell them, and waits until that is done.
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
	if _, killErr := db.ExecContext(killing, stopEmptyingQuery()); killErr != nil {
		err = errors.Join(err, fmt.Errorf("stop it: %w", killErr))
	}
	return fmt.Errorf("empty the active events of whoever had a passive one: %w", err)
}

// emptyQuery is the statement that emptyActive sends.
func emptyQuery() string {
	updates := make([]string, len(activeColumns))
	for i, c := range activeColumns {
		updates[i] = "UPDATE " + emptied(c.name) + " WHERE " + tellable(c.enough)
	}
	return "ALTER TABLE " + statesTable + "\n" + strings.Join(updates, ",\n") + "\nSETTINGS mutations_sync = 1"
}

// stopEmptyingQuery is the statement that stops what emptyQuery began.
func stopEmptyingQuery() string {
	return "KILL MUTATION WHERE database = currentDatabase() AND table = '" + statesTable +
		"' AND position(command, '" + emptied("last_active_state") + "') > 0"
}

// keepUntold fills in the active columns of whoever had a passive event wherever events
// can't tell them, with what the table says of all of their events, as 025 did. emptyActive
// leaves those alone, but retention may have deleted events since, or after an earlier run
// that was cut off. So this comes last, and a run ends with the same whatever happened
// before.
func keepUntold(ctx context.Context, db *sql.DB) error {
	for _, c := range activeColumns {
		if err := fill(ctx, db, fillStart+"(project_id, distinct_id, bot, "+c.name+`)
SELECT project_id, distinct_id, bot, `+c.ofAll+`
FROM `+statesTable+`
WHERE (project_id, distinct_id, bot) IN `+keysOf(hadPassive)+`
  AND NOT (`+tellable(c.enough)+`)
SETTINGS apply_mutations_on_fly = 0, `+fillSettings()); err != nil {
			return fmt.Errorf("keep %s where events can't tell: %w", c.name, err)
		}
	}
	return nil
}

// complete holds, in the names of tellable, if events has all that somebody ever had. Only
// if their first event came late, as in an import, it also takes events from as many
// sessions as the table counts. Of anybody else that would ask too much: the row of an
// insert that runs can be in the table while its events can't be read yet.
const complete = "(whole_from <= first_seen OR (oldest <= first_seen AND sessions_held >= sessions))"

// tellable holds for the rows of whoever had a passive event, if events holds enough of
// theirs.
//
// Retention deletes what is from before some day, which is four weeks past at least. So an
// event that came within a day of when it happened, and is still there, proves that no
// later one was deleted: from whole_from on, events has everything. An event that came late
// proves nothing. It can be from before months that are gone, and then it looks like the
// first one that somebody ever had.
//
// As in fillQuery, the deletes that wait on events are applied as it reads them, and the
// activity table is read as it is.
func tellable(enough string) string {
	return `(project_id, distinct_id, bot) IN (
  SELECT project_id, distinct_id, bot
  FROM (
    SELECT project_id, distinct_id, toUInt8(bot) AS bot, min(occur_time) AS oldest,
      minOrNullIf(occur_time, insert_time < occur_time + INTERVAL 1 DAY) AS whole_from,
      maxIf(occur_time, NOT passive) AS last_active, uniq(session_id) AS sessions_held
    FROM events
    WHERE (project_id, distinct_id, toUInt8(bot)) IN ` + keysOf(hadPassive) + `
    GROUP BY project_id, distinct_id, bot
    SETTINGS apply_mutations_on_fly = 1, use_query_condition_cache = 0
  ) AS held
  INNER JOIN (
    SELECT project_id, distinct_id, bot, minMerge(first_seen_state) AS first_seen, uniqMerge(sessions_state) AS sessions
    FROM ` + statesTable + `
    WHERE (project_id, distinct_id, bot) IN ` + keysOf(hadPassive) + `
    GROUP BY project_id, distinct_id, bot
  ) AS person USING (project_id, distinct_id, bot)
  WHERE ` + enough + `)`
}
