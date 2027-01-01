package clickhouse

import "time"

// Active holds for an event that says somebody was there, so for every one that
// isn't passive. What a person did in a session, or did next, goes by these alone,
// unless a chart names a passive event. Alias is the query's name for its events.
func Active(alias string) Condition { return RawCond("NOT " + tablePrefix(alias) + "passive") }

// ActiveStates are the three columns of distinct_id_activity_states that tell a
// person's active events from their passive ones, which can come while they aren't
// there. They keep when each kind last came and the sessions with an active event,
// as the table's view computes them from events. Migration 025 holds a copy.
func ActiveStates() (names, exprs []string) {
	return []string{"last_active_state", "last_passive_state", "active_sessions_state"}, []string{
		"maxStateIf(occur_time, NOT passive) AS last_active_state",
		"maxStateIf(occur_time, passive) AS last_passive_state",
		"uniqStateIf(session_id, NOT passive) AS active_sessions_state",
	}
}

// LastTime returns t, the latest time that ClickHouse found, or the zero time when it
// found none. Its max over no rows is the epoch, so an event stamped exactly then, as
// from a clock that was never set, reads as none.
func LastTime(t time.Time) time.Time {
	if t.UnixMilli() == 0 {
		return time.Time{}
	}
	return t
}
