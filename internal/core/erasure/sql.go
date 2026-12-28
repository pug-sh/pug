package erasure

import (
	"fmt"
	"slices"
	"strings"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

// marker is the predicate that names statement n of a batch. It is always true, so it changes
// nothing a delete removes. It shows up word for word in system.mutations.command, which is how a
// pass finds its own deletes, since an ALTER returns no mutation id. A batch id is an xid, so it
// needs no escaping.
func marker(batchID string, n int) string {
	return fmt.Sprintf("'erasure:%s:%d' != ''", batchID, n)
}

// where matches the rows of pairs on t: each pair as a tuple, after a list of each project and
// one of each key value. The lists are the tuples' own columns, so they match no row the tuples
// don't, and they make the rows cheaper to find. Each value is listed once and bound with a ?
// placeholder, so it reaches ClickHouse as a literal.
func where(t table, pairs []pair) (string, []any) {
	var projects, ids, tuples []any
	seenProject, seenID, seenTuple := map[string]bool{}, map[string]bool{}, map[pair]bool{}
	for _, p := range pairs {
		if !seenProject[p.project] {
			seenProject[p.project] = true
			projects = append(projects, p.project)
		}
		if !seenID[p.id] {
			seenID[p.id] = true
			ids = append(ids, p.id)
		}
		if !seenTuple[p] {
			seenTuple[p] = true
			tuples = append(tuples, p.project, p.id)
		}
	}
	q := "project_id IN (" + placeholders(len(projects), "?") + ") AND " +
		t.key + " IN (" + placeholders(len(ids), "?") + ") AND " +
		"(project_id, " + t.key + ") IN (" + placeholders(len(tuples)/2, "(?, ?)") + ")"
	return q, slices.Concat(projects, ids, tuples)
}

// placeholders is n of p, separated by ", ".
func placeholders(n int, p string) string {
	if n == 0 {
		return ""
	}
	return strings.Repeat(p+", ", n-1) + p
}

// deleteStatement is statement n of batchID on t: it queues the deletion of pairs' rows, and
// doesn't wait for ClickHouse to apply it.
func deleteStatement(t table, batchID string, n int, pairs []pair) (string, []any) {
	w, args := where(t, pairs)
	return "ALTER TABLE " + t.name + " DELETE WHERE " + w + " AND " + marker(batchID, n) +
		" SETTINGS mutations_sync = 0", args
}

// checkQuery reads what is left of pairs' rows on t. Where the rows carry insert_time it reads
// each pair's earliest, which the row check compares with the cut of the statement that deleted
// it. On a table without, it reads which pairs have a row at all.
func checkQuery(t table, pairs []pair) *chq.Query {
	w, args := where(t, pairs)
	q := chq.NewQuery().
		From(t.name). // puglint:exempt (where names the project of each pair)
		Where(chq.RawCond(w, args...))
	if !t.insertTime {
		return q.Select("DISTINCT project_id", t.key)
	}
	return q.Select("project_id", t.key, "min(insert_time)").GroupBy("project_id", t.key)
}

// aliasQuery reads the aliases of pairs' profiles, as they stand once merged.
func aliasQuery(pairs []pair) *chq.Query {
	w, args := where(aliasesTable, pairs)
	return chq.NewQuery().
		Select("DISTINCT project_id", "profile_id", "alias_id").
		From("profile_aliases FINAL"). // puglint:exempt (where names the project of each pair)
		Where(chq.RawCond(w, args...))
}

// countQuery counts each of pairs' events. Without FINAL, it counts a row not yet merged with its
// duplicate twice, as the request's events_affected always has.
func countQuery(pairs []pair) *chq.Query {
	w, args := where(eventsTable, pairs)
	return chq.NewQuery().
		Select("project_id", "distinct_id", "count()").
		From("events"). // puglint:exempt (where names the project of each pair)
		Where(chq.RawCond(w, args...)).
		GroupBy("project_id", "distinct_id")
}

// emptyQueryLen is the length of the query read makes for no pairs.
func emptyQueryLen(read func([]pair) *chq.Query) (int, error) {
	q, args, err := read(nil).Build()
	return renderedLen(q, args), err
}

// chunks divides pairs, in order, into the runs a read queries them in, each within lim.tuples
// tuples and lim.bytes of text, where empty is the length of the read's query with no pairs. A
// pair too long for a query of its own is left out, in tooLong.
func chunks(pairs []pair, empty int, lim limits) (runs [][]pair, tooLong []pair) {
	var run []pair
	var l lists // what run holds
	for _, p := range pairs {
		ps := []pair{p}
		var alone lists
		if n, _ := alone.with(ps); empty+n > lim.bytes {
			tooLong = append(tooLong, p)
			continue
		}
		if n, tuples := l.with(ps); empty+n > lim.bytes || tuples > lim.tuples {
			runs = append(runs, run)
			run, l = nil, lists{}
		}
		l.add(ps)
		run = append(run, p)
	}
	if len(run) > 0 {
		runs = append(runs, run)
	}
	return runs, tooLong
}

// renderedLen is the length of query once clickhouse-go binds args into it client-side, each ?
// replaced by its literal, which is the text ClickHouse's max_query_size counts. query holds one
// ? for each arg and no other. Every value this package binds is a string; anything else counts
// as fmt prints it.
func renderedLen(query string, args []any) int {
	n := len(query) - len(args)
	for _, a := range args {
		if s, ok := a.(string); ok {
			n += literalLen(s)
		} else {
			n += len(fmt.Sprint(a))
		}
	}
	return n
}

// literalLen is the length of s as clickhouse-go binds it: quoted, with each backslash, quote and
// NUL byte escaped by one more byte.
func literalLen(s string) int {
	return len(s) + 2 + strings.Count(s, `\`) + strings.Count(s, "'") + strings.Count(s, "\x00")
}
