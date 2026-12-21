package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// queue queues the ClickHouse deletes of processing erase requests. It forms a batch of the ones
// in none, then queues every statement no pass has queued yet: the new batch's, and any an earlier
// pass planned, or queued without recording it, before it ended. While a table holds a failing
// mutation or too many unfinished ones it queues nothing, not even those, and returns an error
// naming the table.
func (s *Service) queue(ctx context.Context, m mutations, turn string) error {
	if table, reason, ok := m.blocked(s.fullAt); ok {
		err := fmt.Errorf("%s holds %d unfinished mutations or more", table, s.fullAt)
		if reason != "" {
			err = fmt.Errorf("an unfinished mutation on %s is failing: %s", table, reason)
		}
		slog.ErrorContext(ctx, "erasure queued no deletes", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	formErr := s.form(ctx, turn)
	return errors.Join(formErr, s.resume(ctx, m))
}

// form plans a batch for the processing requests in none, in turns across projects (turn orders
// the projects of each round), and records it. It queues nothing.
func (s *Service) form(ctx context.Context, turn string) error {
	// Each request takes a tuple at least, so a batch holds no more requests than this.
	rows, err := s.read.ListUnbatchedEraseRequests(ctx, dbread.ListUnbatchedEraseRequestsParams{
		Turn:     turn,
		RowLimit: int32(s.lim.statements * s.lim.tuples),
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to list erase requests in no batch", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	reqs := make([]frozen, len(rows))
	byID := make(map[string]frozen, len(rows))
	for i, row := range rows {
		reqs[i] = frozen{id: row.ID, projectID: row.ProjectID, profileID: row.ProfileID.String, ids: row.DistinctIds}
		byID[row.ID] = reqs[i]
	}
	failed, err := s.recordBatch(ctx, s.newID(), planBatch(reqs, s.lim), byID)
	if err != nil {
		return err
	}
	for _, rf := range failed {
		slog.ErrorContext(ctx, "erase request failed", slog.String("request_id", rf.id),
			slog.String("project_id", byID[rf.id].projectID), slogx.Error(rf.cause))
		telemetry.RecordError(ctx, rf.cause)
	}
	return nil
}

// recordBatch records batch batchID as p planned it, in one transaction: the batch, each
// request's place in it, its statement rows, and a failure for each request p failed. A request
// that left processing since the pass listed it is neither placed nor failed. It deletes each
// placed request's Postgres devices and profile in the same transaction. That finds nothing for a
// request the freeze handled, but the old worker froze some before the cutover without deleting
// them yet, and in a batch always means they are gone. It returns the requests it failed.
func (s *Service) recordBatch(ctx context.Context, batchID string, p plan, byID map[string]frozen) ([]refusal, error) {
	log := []any{slog.String("batch_id", batchID)}
	fail := func(msg string, err error) error {
		slog.ErrorContext(ctx, msg, append(log, slogx.Error(err))...)
		telemetry.RecordError(ctx, err)
		return err
	}
	var failed []refusal
	err := s.inTx(ctx, "an erasure batch", log, func(q *dbwrite.Queries) error {
		if len(p.placed) > 0 {
			if err := q.CreateErasureBatch(ctx, batchID); err != nil {
				return fail("failed to create an erasure batch", err)
			}
		}
		var placed []placement
		for _, pl := range p.placed {
			r := byID[pl.id]
			done := []string{}
			if pl.noProfile {
				done = []string{aliasesTable.name}
			}
			n, err := q.PlaceEraseRequest(ctx, dbwrite.PlaceEraseRequestParams{
				ID:             r.id,
				ProjectID:      r.projectID,
				BatchID:        batchID,
				FirstStatement: int32(pl.first),
				StatementCount: int32(pl.count),
				DoneTables:     done,
			})
			if err != nil {
				return fail("failed to place an erase request in a batch", err)
			}
			if n == 0 {
				continue
			}
			placed = append(placed, pl)
			if r.profileID == "" {
				continue
			}
			// Devices first, as in the freeze.
			if _, err := q.DeleteDevicesByProfileID(ctx, dbwrite.DeleteDevicesByProfileIDParams{
				ProfileID: postgres.NewText(r.profileID),
				ProjectID: r.projectID,
			}); err != nil {
				return fail("failed to delete an erased profile's devices", err)
			}
			if _, err := q.HardDeleteProfileByIDAndProjectID(ctx, dbwrite.HardDeleteProfileByIDAndProjectIDParams{
				ID:        r.profileID,
				ProjectID: r.projectID,
			}); err != nil {
				return fail("failed to delete an erased profile", err)
			}
		}
		for _, k := range statementsOf(placed, byID) {
			if err := q.CreateErasureStatement(ctx, dbwrite.CreateErasureStatementParams{
				BatchID:   batchID,
				TableName: k.table,
				Statement: int32(k.n),
			}); err != nil {
				return fail("failed to create an erasure statement", err)
			}
		}
		for _, rf := range p.failed {
			r := byID[rf.id]
			n, err := q.FailEraseRequest(ctx, dbwrite.FailEraseRequestParams{
				ID:        r.id,
				ProjectID: r.projectID,
				Status:    "processing",
				Error:     postgres.NewOptionalText(rf.cause.Error()),
			})
			if err != nil {
				return fail("failed to mark an erase request failed", err)
			}
			if n > 0 {
				failed = append(failed, rf)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return failed, nil
}

// statementKey names a statement of a batch: its number and its table.
type statementKey struct {
	n     int
	table string
}

// statementsOf lists the statements placed requests have something to delete in, by number, and
// in the order of tables within one. An empty statement is not created, so it is never queued.
func statementsOf(placed []placement, byID map[string]frozen) []statementKey {
	has := map[statementKey]bool{}
	end := 0
	for _, pl := range placed {
		r := byID[pl.id]
		for n := pl.first; n < pl.first+pl.count; n++ {
			for _, t := range tables {
				if len(statementPairs(t, r, pl.first, pl.count, n)) > 0 {
					has[statementKey{n, t.name}] = true
				}
			}
		}
		end = max(end, pl.first+pl.count)
	}
	var out []statementKey
	for n := range end {
		for _, t := range tables {
			if k := (statementKey{n, t.name}); has[k] {
				out = append(out, k)
			}
		}
	}
	return out
}

// resume queues the statements batches planned that no pass has queued, oldest batch first, up to
// lim.statements deletes sent to each table: as many as a batch holds, however many statements
// earlier passes left unqueued. The rest wait for the next pass.
func (s *Service) resume(ctx context.Context, m mutations) error {
	stmts, err := s.read.ListUnqueuedErasureStatements(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to list erasure statements to queue", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	sent := map[string]int{} // the deletes this pass sent each table
	var errs []error
	for _, st := range stmts {
		if sent[st.TableName] >= s.lim.statements {
			continue
		}
		did, err := s.queueStatement(ctx, m, st.BatchID, st.TableName, int(st.Statement))
		if did {
			sent[st.TableName]++
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// queueStatement queues statement n of batchID on the table named tableName, unless m shows it
// queued already by a pass that ended before it recorded it, and records ClickHouse's time right
// after as its queued_at, the cut its row checks use. The statement is rebuilt from the requests
// that hold its number, whose frozen identifiers never change, so a request gone since, with its
// project, only shortens it. One left with nothing to delete is not queued. sent says it sent
// ClickHouse a delete, even one that failed: ClickHouse may have taken it all the same.
func (s *Service) queueStatement(ctx context.Context, m mutations, batchID, tableName string, n int) (sent bool, err error) {
	log := []any{slog.String("batch_id", batchID), slog.String("table", tableName), slog.Int("statement", n)}
	fail := func(msg string, err error) error {
		slog.ErrorContext(ctx, msg, append(log, slogx.Error(err))...)
		telemetry.RecordError(ctx, err)
		return err
	}
	t, ok := tableNamed(tableName)
	if !ok {
		return false, fail("an erasure statement names a table erasure doesn't delete from", fmt.Errorf("unknown table %q", tableName))
	}
	rows, err := s.read.ListErasureStatementRequests(ctx, dbread.ListErasureStatementRequestsParams{
		BatchID:   batchID,
		Statement: int32(n),
	})
	if err != nil {
		return false, fail("failed to list an erasure statement's requests", err)
	}
	var pairs []pair
	for _, row := range rows {
		r := frozen{id: row.ID, projectID: row.ProjectID, profileID: row.ProfileID.String, ids: row.DistinctIds}
		pairs = append(pairs, statementPairs(t, r, int(row.FirstStatement.Int32), int(row.StatementCount.Int32), n)...)
	}
	if len(pairs) == 0 {
		return false, nil
	}
	if !m.found(batchID, n, t.name) {
		sent = true
		q, args := deleteStatement(t, batchID, n, pairs)
		if err := s.ch.Exec(ctx, q, args...); err != nil {
			return sent, fail("failed to queue an erasure delete", err)
		}
	}
	var at time.Time
	if err := s.ch.QueryRow(ctx, "SELECT now64(3)").Scan(&at); err != nil {
		return sent, fail("failed to read ClickHouse's time for a queued erasure delete", err)
	}
	if err := s.write.MarkErasureStatementQueued(ctx, dbwrite.MarkErasureStatementQueuedParams{
		BatchID:   batchID,
		TableName: t.name,
		Statement: int32(n),
		QueuedAt:  postgres.NewTimestamptz(at),
	}); err != nil {
		return sent, fail("failed to record a queued erasure delete", err)
	}
	return sent, nil
}

// tableNamed is the table erasure deletes from that is called name.
func tableNamed(name string) (table, bool) {
	for _, t := range tables {
		if t.name == name {
			return t, true
		}
	}
	return table{}, false
}
