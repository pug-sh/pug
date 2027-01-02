package clickhouse

const botColumn = "bot"

// BotFilter is the row-level `bot = 0`, or no predicate when bots are included. bot is a key
// column on the event rollup, so the same predicate serves its fast path; a session-scoped read
// wants SessionBotHaving instead (docs/architecture/bot-detection.md).
func BotFilter(includeBots bool, alias string) Condition {
	return When(!includeBots, RawCond(tablePrefix(alias)+botColumn+" = 0"))
}

// SessionBotHaving excludes at the session level: a row-level WHERE would keep the
// untagged half of a straddling session (false bounce, truncated entry/exit).
// HAVING only sees what WHERE lets through, so a query that goes by some of a
// session's events wants SessionsOf instead.
func SessionBotHaving(q *Query, includeBots bool) {
	if !includeBots {
		q.Having("max(" + botColumn + ") = 0")
	}
}

// SessionsOf has q, which groups events by session, go by the events that cond holds
// for. Without bots it reads a bot's events as well, whatever they are, since one of
// them takes its whole session out. So the sessions that are left only have events
// that cond holds for. Alias is the query's name for its events.
func SessionsOf(q *Query, alias string, cond Condition, includeBots bool) {
	if !includeBots && !cond.IsZero() {
		cond = Or(cond, RawCond(tablePrefix(alias)+botColumn))
	}
	q.Where(cond)
	SessionBotHaving(q, includeBots)
}
