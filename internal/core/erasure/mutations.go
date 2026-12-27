package erasure

import (
	"context"
	"log/slog"
	"strings"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// mutation is a mutation ClickHouse holds on one of the tables erasure deletes from: a delete of
// erasure's or any other job's, or any other ALTER that rewrites parts.
type mutation struct {
	table, command string
	done           bool
	failReason     string // why applying it last failed, empty when it hasn't failed
}

// mutations are the mutations system.mutations holds on the tables erasure deletes from, done or
// not, as one pass read them.
type mutations []mutation

// readMutations reads system.mutations on the tables erasure deletes from.
func (s *Service) readMutations(ctx context.Context) (mutations, error) {
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = t.name
	}
	q, args, err := chq.NewQuery().
		Select("table", "command", "is_done", "latest_fail_reason").
		From("system.mutations").
		Where(chq.RawCond("database = currentDatabase()"), chq.In("table", names)).
		Build()
	if err != nil {
		slog.ErrorContext(ctx, "failed to build the query for ClickHouse's mutations", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	var m mutations
	if err := s.scan(ctx, q, args, func(rows interface{ Scan(...any) error }) error {
		var mu mutation
		var done uint8
		if err := rows.Scan(&mu.table, &mu.command, &done, &mu.failReason); err != nil {
			return err
		}
		mu.done = done == 1
		m = append(m, mu)
		return nil
	}); err != nil {
		slog.ErrorContext(ctx, "failed to read ClickHouse's mutations", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	return m, nil
}

// blocked names a table no batch may add deletes to, and why. One holds an unfinished mutation
// that is failing, which holds back every delete queued after it, so more deletes would only grow
// system.mutations; reason is its latest_fail_reason. Or one holds fullAt unfinished mutations,
// short of where ClickHouse starts to slow new ones and then refuses them, purge's and
// retention's included; reason is empty.
func (m mutations) blocked(fullAt int) (table, reason string, ok bool) {
	open := map[string]int{}
	for _, mu := range m {
		if mu.done {
			continue
		}
		if mu.failReason != "" {
			return mu.table, mu.failReason, true
		}
		open[mu.table]++
	}
	for _, t := range tables {
		if open[t.name] >= fullAt {
			return t.name, "", true
		}
	}
	return "", "", false
}

// found reports whether a mutation on table holds statement n of batchID: whether its command
// holds the statement's whole marker predicate, which no identifier can pose as, since a bound
// identifier's own quotes are escaped.
func (m mutations) found(batchID string, n int, table string) bool {
	mk := marker(batchID, n)
	for _, mu := range m {
		if mu.table == table && strings.Contains(mu.command, mk) {
			return true
		}
	}
	return false
}

// done reports whether a mutation on table holds statement n of batchID, and every one that does
// is done.
func (m mutations) done(batchID string, n int, table string) bool {
	mk := marker(batchID, n)
	found := false
	for _, mu := range m {
		if mu.table == table && strings.Contains(mu.command, mk) {
			if !mu.done {
				return false
			}
			found = true
		}
	}
	return found
}
