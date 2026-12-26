package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// stallAfter is how old a batch with a request still open is when each pass reports it.
const stallAfter = 24 * time.Hour

// batch is a batch with requests open.
type batch struct {
	id        string
	created   time.Time
	checkedAt time.Time // when its last scheduled row check ran, zero before the first
}

// due says whether b's scheduled row check runs at now: when b's age has passed a point of the
// schedule that its last check hadn't.
func (b *batch) due(now time.Time) bool {
	p := checkPoint(now.Sub(b.created))
	return p > 0 && (b.checkedAt.IsZero() || p > checkPoint(b.checkedAt.Sub(b.created)))
}

// batchedRequest is a processing erase request in a batch.
type batchedRequest struct {
	frozen
	batch        *batch
	first, count int
	done         map[string]bool // which of doneNames it is done on
	stored       int             // how many of them its row holds
}

// doneOnAll says whether r is done on every table and on its recordings.
func (r *batchedRequest) doneOnAll() bool {
	for _, name := range doneNames() {
		if !r.done[name] {
			return false
		}
	}
	return true
}

// doneTables are the doneNames r is done on, in their order.
func (r *batchedRequest) doneTables() []string {
	out := []string{}
	for _, name := range doneNames() {
		if r.done[name] {
			out = append(out, name)
		}
	}
	return out
}

// statementID names one of a batch's statements on a table.
type statementID struct {
	batchID string
	table   string
	n       int
}

// statementState is what a pass knows of a statement.
type statementState struct {
	queuedAt time.Time // its cut; zero until it is queued
	done     bool      // a pass saw its mutation done
	vanished bool      // queued, never seen done, and gone from system.mutations
}

// onTable is what a request's statements on a table say of it.
type onTable struct {
	pairs    []pair    // the keys of its rows there; none when it has nothing to delete there
	done     bool      // a pass saw each of its statements there done; so with none
	queued   bool      // each of them is queued
	cut      time.Time // the latest of their cuts
	vanished bool      // one of them vanished
}

func (r *batchedRequest) on(t table, sts map[statementID]*statementState) onTable {
	if r.count < 1 {
		// A request in a batch has a statement there, which Postgres holds it to. One without is
		// done nowhere: its batch is reported as stalled, rather than a pass completing an
		// erasure that deleted nothing.
		return onTable{}
	}
	o := onTable{done: true, queued: true}
	for n := r.first; n < r.first+r.count; n++ {
		ps := statementPairs(t, r.frozen, r.first, r.count, n)
		if len(ps) == 0 {
			continue
		}
		o.pairs = append(o.pairs, ps...)
		st := sts[statementID{r.batch.id, t.name, n}]
		if st == nil || st.queuedAt.IsZero() {
			o.done, o.queued = false, false
			continue
		}
		o.done = o.done && st.done
		o.vanished = o.vanished || st.vanished
		if st.queuedAt.After(o.cut) {
			o.cut = st.queuedAt
		}
	}
	return o
}

// running says whether m shows a statement of r's unfinished, on any table.
func (r *batchedRequest) running(m mutations) bool {
	for _, t := range tables {
		for n := r.first; n < r.first+r.count; n++ {
			if len(statementPairs(t, r.frozen, r.first, r.count, n)) > 0 &&
				m.found(r.batch.id, n, t.name) && !m.done(r.batch.id, n, t.name) {
				return true
			}
		}
	}
	return false
}

// rowCheck is a request's table whose rows a pass reads.
type rowCheck struct {
	r *batchedRequest
	t table
	onTable
}

// check moves on the requests in batches, as if at now. It records the statements m shows done,
// and reads the rows of each request due a row check or whose delete vanished. A request is done
// on a table once a pass saw each of its statements there done, or found none of its rows there at
// or before its cut. It erases the requests' recordings, and completes each request done on every
// table and on its recordings, once its project's stored answers are gone too. It takes a request
// whose delete vanished with rows left out of its batch.
// It returns an error for each batch a day old with a request still open.
func (s *Service) check(ctx context.Context, m mutations, now time.Time) error {
	reqs, batches, err := s.listBatched(ctx)
	if err != nil || len(reqs) == 0 {
		return err
	}
	sts, err := s.statementStates(ctx, batches, m, now)
	if err != nil {
		return err
	}
	var checks []rowCheck
	for _, r := range reqs {
		for _, t := range tables {
			if r.done[t.name] {
				continue
			}
			switch o := r.on(t, sts); {
			case o.done:
				r.done[t.name] = true
			case o.queued && (o.vanished || r.batch.due(now)):
				checks = append(checks, rowCheck{r: r, t: t, onTable: o})
			}
		}
	}
	left, err := s.rowsLeft(ctx, checks)
	if err != nil {
		return err
	}
	var lost []*batchedRequest // requests whose delete vanished with rows left
	for i, c := range checks {
		switch {
		case !left[i]:
			c.r.done[c.t.name] = true
		case c.vanished && !slices.Contains(lost, c.r):
			lost = append(lost, c.r)
		}
	}
	recordingsErr := s.eraseRecordings(ctx, reqs)
	if err := s.store(ctx, reqs, batches, now); err != nil {
		return err
	}
	gone, err := s.requeue(ctx, m, lost)
	if err != nil {
		return err
	}
	if err := s.eraseAnswers(ctx, reqs); err != nil {
		return err
	}
	completed, err := s.complete(ctx, reqs)
	if err != nil {
		return err
	}
	var open []*batchedRequest
	for _, r := range reqs {
		if !gone[r] && !completed[r] {
			open = append(open, r)
		}
	}
	return errors.Join(recordingsErr, stalled(ctx, batches, open, now))
}

// listBatched lists the processing erase requests in batches, and their batches.
func (s *Service) listBatched(ctx context.Context) ([]*batchedRequest, []*batch, error) {
	rows, err := s.read.ListBatchedEraseRequests(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed to list erase requests in batches", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, nil, err
	}
	var batches []*batch
	reqs := make([]*batchedRequest, len(rows))
	for i, row := range rows {
		// The rows come by batch.
		if len(batches) == 0 || batches[len(batches)-1].id != row.BatchID {
			batches = append(batches, &batch{id: row.BatchID, created: row.CreateTime.Time, checkedAt: row.CheckedAt.Time})
		}
		r := &batchedRequest{
			id:        row.ID,
			projectID: row.ProjectID,
			profileID: row.ProfileID.String,
			ids:       row.DistinctIds,
			batch:     batches[len(batches)-1],
			first:     int(row.FirstStatement),
			count:     int(row.StatementCount),
			done:      map[string]bool{},
		}
		for _, t := range row.DoneTables {
			r.done[t] = true
		}
		r.stored = len(r.done)
		reqs[i] = r
	}
	return reqs, batches, nil
}

// statementStates reads the statements of batches, and records as done, at now, each queued one
// that m shows done. A queued one that m doesn't show, and no pass saw done, has vanished: killed,
// or finished and pruned from system.mutations before a pass saw it.
func (s *Service) statementStates(ctx context.Context, batches []*batch, m mutations, now time.Time) (map[statementID]*statementState, error) {
	ids := make([]string, len(batches))
	for i, b := range batches {
		ids[i] = b.id
	}
	rows, err := s.read.ListBatchErasureStatements(ctx, ids)
	if err != nil {
		slog.ErrorContext(ctx, "failed to list the statements of erasure batches", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	out := make(map[statementID]*statementState, len(rows))
	for _, row := range rows {
		id := statementID{row.BatchID, row.TableName, int(row.Statement)}
		st := &statementState{queuedAt: row.QueuedAt.Time, done: row.DoneAt.Valid}
		out[id] = st
		if !row.QueuedAt.Valid || st.done {
			continue
		}
		switch {
		case m.done(id.batchID, id.n, id.table):
			if err := s.write.MarkErasureStatementDone(ctx, dbwrite.MarkErasureStatementDoneParams{
				DoneAt:    postgres.NewTimestamptz(now),
				BatchID:   id.batchID,
				TableName: id.table,
				Statement: int32(id.n),
			}); err != nil {
				slog.ErrorContext(ctx, "failed to record an erasure statement done", slog.String("batch_id", id.batchID),
					slog.String("table", id.table), slog.Int("statement", id.n), slogx.Error(err))
				telemetry.RecordError(ctx, err)
				return nil, err
			}
			st.done = true
		case !m.found(id.batchID, id.n, id.table):
			st.vanished = true
		}
	}
	return out, nil
}

// rowsLeft reads, with one grouped query per table, which of checks find a row of their request
// at or before its cut. A row on a table without insert_time reads as the zero time, before any
// cut, so there any row of the request holds it.
func (s *Service) rowsLeft(ctx context.Context, checks []rowCheck) ([]bool, error) {
	left := make([]bool, len(checks))
	for _, t := range tables {
		var pairs []pair
		seen := map[pair]bool{}
		for _, c := range checks {
			if c.t.name != t.name {
				continue
			}
			for _, p := range c.pairs {
				if !seen[p] {
					seen[p] = true
					pairs = append(pairs, p)
				}
			}
		}
		if len(pairs) == 0 {
			continue
		}
		earliest, err := s.earliestRows(ctx, t, pairs)
		if err != nil {
			return nil, err
		}
		for i, c := range checks {
			if c.t.name != t.name {
				continue
			}
			left[i] = slices.ContainsFunc(c.pairs, func(p pair) bool {
				at, ok := earliest[p]
				return ok && !at.After(c.cut)
			})
		}
	}
	return left, nil
}

// rowsThere makes a read see the rows a table holds. With apply_mutations_on_fly on, which a
// profile or the connection's URL can set, a read applies the deletes ClickHouse hasn't finished
// as it goes, and rows still in the table read as gone. On ClickHouse 26.5 such a read also
// leaves that answer in the query condition cache, where a later read of the same query finds it
// whatever its own settings, so the check skips the cache too. The settings go with the query,
// not in its text, so the read stays no longer than a delete.
var rowsThere = clickhouse.WithSettings(clickhouse.Settings{
	"apply_mutations_on_fly":    0,
	"use_query_condition_cache": 0,
})

// earliestRows reads which of pairs have a row left on t, with each one's earliest insert_time, or
// the zero time on a table without insert_time. It reads the rows the table holds (rowsThere),
// since the row check is the proof of erasure. A pair too long for the read counts as having a
// row at the zero time too, so that it holds its request; none is while no read is longer than a
// delete, which TestReadsAreNoLongerThanDeletes pins.
func (s *Service) earliestRows(ctx context.Context, t table, pairs []pair) (map[pair]time.Time, error) {
	read := func(ps []pair) (string, []any) { return checkQuery(t, ps) }
	runs, tooLong := chunks(pairs, emptyQueryLen(read), s.lim)
	out := make(map[pair]time.Time, len(pairs))
	for _, p := range tooLong {
		out[p] = time.Time{}
	}
	readCtx := clickhouse.Context(ctx, rowsThere)
	for _, run := range runs {
		q, args := read(run)
		if err := s.scan(readCtx, q, args, func(rows interface{ Scan(...any) error }) error {
			var p pair
			var at time.Time
			dest := []any{&p.project, &p.id}
			if t.insertTime {
				dest = append(dest, &at)
			}
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			out[p] = at
			return nil
		}); err != nil {
			slog.ErrorContext(ctx, "failed to read the rows erase requests left", slog.String("table", t.name), slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return nil, err
		}
	}
	return out, nil
}

// store records the tables each request is done on, and the scheduled row check of each batch
// due one.
func (s *Service) store(ctx context.Context, reqs []*batchedRequest, batches []*batch, now time.Time) error {
	for _, r := range reqs {
		if len(r.done) == r.stored {
			continue
		}
		if err := s.write.SetEraseRequestDoneTables(ctx, dbwrite.SetEraseRequestDoneTablesParams{
			DoneTables: r.doneTables(),
			ID:         r.id,
			ProjectID:  r.projectID,
			BatchID:    r.batch.id,
		}); err != nil {
			slog.ErrorContext(ctx, "failed to record the tables an erase request is done on",
				slog.String("request_id", r.id), slog.String("project_id", r.projectID), slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return err
		}
	}
	for _, b := range batches {
		if !b.due(now) {
			continue
		}
		if err := s.write.MarkErasureBatchChecked(ctx, dbwrite.MarkErasureBatchCheckedParams{
			CheckedAt: postgres.NewTimestamptz(now),
			ID:        b.id,
		}); err != nil {
			slog.ErrorContext(ctx, "failed to record an erasure batch's row check", slog.String("batch_id", b.id), slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return err
		}
	}
	return nil
}

// requeue takes each of lost, whose delete vanished with rows left, out of its batch, so that the
// next batch takes it on every table. It waits while m shows a statement of the request's
// unfinished, so that no two unfinished deletes hold its identifiers. It returns the requests it
// took out.
func (s *Service) requeue(ctx context.Context, m mutations, lost []*batchedRequest) (map[*batchedRequest]bool, error) {
	gone := map[*batchedRequest]bool{}
	for _, r := range lost {
		if r.running(m) {
			continue
		}
		log := []any{slog.String("request_id", r.id), slog.String("project_id", r.projectID), slog.String("batch_id", r.batch.id)}
		n, err := s.write.RequeueEraseRequest(ctx, dbwrite.RequeueEraseRequestParams{
			ID:        r.id,
			ProjectID: r.projectID,
			BatchID:   r.batch.id,
		})
		if err != nil {
			slog.ErrorContext(ctx, "failed to take an erase request out of its batch", append(log, slogx.Error(err))...)
			telemetry.RecordError(ctx, err)
			return nil, err
		}
		if n > 0 {
			gone[r] = true
			slog.WarnContext(ctx, "a delete of an erase request's vanished with its rows left; the request goes into the next batch", log...)
		}
	}
	return gone, nil
}

// eraseAnswers deletes the stored answers of each project with a request of reqs done on every
// table. The requests' events are gone by then, so no later query can store them again.
func (s *Service) eraseAnswers(ctx context.Context, reqs []*batchedRequest) error {
	erased := map[string]bool{}
	for _, r := range reqs {
		if !r.doneOnAll() || erased[r.projectID] {
			continue
		}
		if err := s.answers.Erase(ctx, r.projectID); err != nil {
			slog.ErrorContext(ctx, "failed to delete a project's stored answers", slog.String("project_id", r.projectID), slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return err
		}
		erased[r.projectID] = true
	}
	return nil
}

// complete completes each of reqs done on every table, in one transaction, and clears the chart
// query of each note naming its person: one saved since the freeze, or one a request an older job
// froze still holds. Note writes wait while it runs. A request another writer moved on since the
// pass read it is left as it is. It returns the requests it completed.
func (s *Service) complete(ctx context.Context, reqs []*batchedRequest) (map[*batchedRequest]bool, error) {
	completed := map[*batchedRequest]bool{}
	if !slices.ContainsFunc(reqs, (*batchedRequest).doneOnAll) {
		return completed, nil
	}
	err := s.inTx(ctx, "completing erase requests", nil, func(q *dbwrite.Queries) error {
		// A note saved meanwhile then either commits before the clears below read the notes, or waits
		// and commits after the requests complete, which makes it new data. Taken before any request's
		// row, so a note write never holds what this waits for.
		if err := q.LockAnnotationWrites(ctx); err != nil {
			slog.ErrorContext(ctx, "failed to hold note writes back to complete erase requests", slogx.Error(err))
			telemetry.RecordError(ctx, err)
			return err
		}
		for _, r := range reqs {
			if !r.doneOnAll() {
				continue
			}
			n, err := q.CompleteEraseRequest(ctx, dbwrite.CompleteEraseRequestParams{
				ID:        r.id,
				ProjectID: r.projectID,
				BatchID:   r.batch.id,
			})
			if err != nil {
				slog.ErrorContext(ctx, "failed to complete an erase request",
					slog.String("request_id", r.id), slog.String("project_id", r.projectID), slogx.Error(err))
				telemetry.RecordError(ctx, err)
				return err
			}
			if n == 0 {
				continue
			}
			if _, err := q.ClearAnnotationChartQueriesNaming(ctx, dbwrite.ClearAnnotationChartQueriesNamingParams{
				ProjectID: r.projectID,
				Ids:       r.ids,
			}); err != nil {
				slog.ErrorContext(ctx, "failed to clear chart queries naming an erased person",
					slog.String("request_id", r.id), slog.String("project_id", r.projectID), slogx.Error(err))
				telemetry.RecordError(ctx, err)
				return err
			}
			completed[r] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return completed, nil
}

// stalled returns an error for each of batches over stallAfter old with a request of open in it,
// naming the tables those requests are not done on.
func stalled(ctx context.Context, batches []*batch, open []*batchedRequest, now time.Time) error {
	var errs []error
	for _, b := range batches {
		age := now.Sub(b.created)
		if age <= stallAfter {
			continue
		}
		var waits []string
		for _, name := range doneNames() {
			if slices.ContainsFunc(open, func(r *batchedRequest) bool { return r.batch == b && !r.done[name] }) {
				waits = append(waits, name)
			}
		}
		if len(waits) == 0 {
			continue
		}
		err := fmt.Errorf("erasure batch %s, created %s ago, has requests not done on %s",
			b.id, age.Round(time.Minute), strings.Join(waits, ", "))
		slog.ErrorContext(ctx, "erasure batch stalled", slog.String("batch_id", b.id), slogx.Error(err))
		telemetry.RecordError(ctx, err)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
