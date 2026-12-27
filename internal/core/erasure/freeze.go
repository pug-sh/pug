package erasure

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

var (
	// errNoIdentifiers fails a request that names nobody: completing it would record an erasure
	// that deleted nothing.
	errNoIdentifiers = errors.New("erasure request resolved no identifiers")
	// errTooLong fails a request with an identifier too long for a delete statement of its own.
	errTooLong = errors.New("an identifier is too long for one delete statement")
)

// pendingRequest is a pending erase request, with what freezing it needs.
type pendingRequest struct {
	id, projectID         string
	profileID, externalID string // empty when the request has none
	// frozen says ids were frozen by an earlier pass, as a reopened request's were.
	frozen bool
	ids    []string // its identifiers, external id, profile id, then aliases
	events int64    // its events, as this pass counted them; unused when frozen
	// failure is why the request can't be erased, when it can't.
	failure error
}

// freeze freezes up to freezeLimit pending requests, oldest first. Each request's identifiers and
// event count are frozen, its Postgres devices and profile deleted, and it moves to processing, in
// one transaction, so processing always means its Postgres rows are gone. A request that can't
// be erased fails instead. A failing ClickHouse read fails the step; a failing transaction fails
// only its request's freeze, and the step goes on.
func (s *Service) freeze(ctx context.Context) error {
	reqs, err := s.pending(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range reqs {
		if err := s.freezeRequest(ctx, r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// pending lists up to freezeLimit pending requests, oldest first, each with its identifiers: the
// frozen ones, or else its external id, its profile id and the profile's aliases, with their
// events counted. A request no batch can hold gets its failure here, before anything is deleted.
func (s *Service) pending(ctx context.Context) ([]*pendingRequest, error) {
	rows, err := s.read.ListPendingEraseRequests(ctx, int32(s.freezeLimit))
	if err != nil {
		slog.ErrorContext(ctx, "failed to list pending erase requests", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	reqs := make([]*pendingRequest, len(rows))
	for i, row := range rows {
		reqs[i] = &pendingRequest{
			id:         row.ID,
			projectID:  row.ProjectID,
			profileID:  row.ProfileID.String,
			externalID: row.ExternalID.String,
			frozen:     row.Frozen,
			ids:        row.DistinctIds,
		}
	}
	if err := s.resolve(ctx, reqs); err != nil {
		return nil, err
	}
	for _, r := range reqs {
		switch {
		case r.failure != nil:
		case len(r.ids) == 0:
			r.failure = errNoIdentifiers
		case !placeable(frozen{id: r.id, projectID: r.projectID, profileID: r.profileID, ids: r.ids}, s.lim):
			// A count is shorter than a delete, so it holds identifiers no batch can.
			r.failure = errTooLong
		}
	}
	return reqs, nil
}

// resolve gives each request not yet frozen its identifiers and their event count, with one read
// of all their profiles' aliases and one count of all their events, each cut into as many
// queries as their limits need.
func (s *Service) resolve(ctx context.Context, reqs []*pendingRequest) error {
	var open []*pendingRequest
	var profiles []pair
	for _, r := range reqs {
		if r.frozen {
			continue
		}
		open = append(open, r)
		if r.profileID != "" {
			profiles = append(profiles, pair{r.projectID, r.profileID})
		}
	}
	if len(open) == 0 {
		return nil
	}
	aliases, err := s.aliases(ctx, profiles)
	if err != nil {
		return err
	}
	for _, r := range open {
		r.ids = identifiers(r.externalID, r.profileID, aliases[pair{r.projectID, r.profileID}])
	}
	return s.countEvents(ctx, open)
}

// identifiers lists a request's identifiers in the order erasure has always frozen them, each
// once.
func identifiers(externalID, profileID string, aliases []string) []string {
	var ids []string
	for _, id := range slices.Concat([]string{externalID, profileID}, aliases) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// aliases reads the aliases of profiles, sorted. A request can name a derived person, whose profile
// id is an identifier of any length, and one too long to read is left out: it is among its
// request's identifiers, so the count, a query no shorter, fails the request for it.
func (s *Service) aliases(ctx context.Context, profiles []pair) (map[pair][]string, error) {
	out := map[pair][]string{}
	if _, err := s.scanPairs(ctx, profiles, aliasQuery, func(rows interface{ Scan(...any) error }) error {
		var p pair
		var alias string
		if err := rows.Scan(&p.project, &p.id, &alias); err != nil {
			return err
		}
		out[p] = append(out[p], alias)
		return nil
	}); err != nil {
		slog.ErrorContext(ctx, "failed to read the aliases of erase requests", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, err
	}
	for _, as := range out {
		slices.Sort(as)
	}
	return out, nil
}

// countEvents counts the events of each request in open that can still be erased. A request with
// an identifier too long to count fails, since no delete statement can hold it either.
func (s *Service) countEvents(ctx context.Context, open []*pendingRequest) error {
	var pairs []pair
	for _, r := range open {
		if r.failure != nil {
			continue
		}
		for _, id := range r.ids {
			pairs = append(pairs, pair{r.projectID, id})
		}
	}
	counts := map[pair]int64{}
	tooLong, err := s.scanPairs(ctx, pairs, countQuery, func(rows interface{ Scan(...any) error }) error {
		var p pair
		var n uint64
		if err := rows.Scan(&p.project, &p.id, &n); err != nil {
			return err
		}
		counts[p] = int64(n)
		return nil
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to count the events of erase requests", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return err
	}
	for _, r := range open {
		if r.failure != nil {
			continue
		}
		for _, id := range r.ids {
			p := pair{r.projectID, id}
			if slices.Contains(tooLong, p) {
				r.failure = errTooLong
				break
			}
			r.events += counts[p]
		}
	}
	return nil
}

// scanPairs runs the query read makes for pairs, in as many runs as it takes to keep each within
// s.lim, and hands each row to row. It returns the pairs too long for a query of their own, which
// it reads nothing for.
func (s *Service) scanPairs(ctx context.Context, pairs []pair, read func([]pair) *chq.Query, row func(interface{ Scan(...any) error }) error) (tooLong []pair, err error) {
	empty, err := emptyQueryLen(read)
	if err != nil {
		return nil, err
	}
	runs, tooLong := chunks(pairs, empty, s.lim)
	for _, run := range runs {
		q, args, err := read(run).Build()
		if err != nil {
			return nil, err
		}
		if err := s.scan(ctx, q, args, row); err != nil {
			return nil, err
		}
	}
	return tooLong, nil
}

// scan runs a ClickHouse query and hands each row to row.
func (s *Service) scan(ctx context.Context, q string, args []any, row func(interface{ Scan(...any) error }) error) error {
	rows, err := s.ch.Query(ctx, q, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// freezeRequest freezes r and deletes its Postgres devices and profile in one transaction, or
// fails it when it can't be erased. A request that left pending since the pass listed it, or is
// gone, is left as it is.
func (s *Service) freezeRequest(ctx context.Context, r *pendingRequest) error {
	if r.failure != nil {
		return s.fail(ctx, r, r.failure)
	}
	log := []any{slog.String("request_id", r.id), slog.String("project_id", r.projectID)}
	return s.inTx(ctx, "an erase request's freeze", log, func(q *dbwrite.Queries) error {
		n, err := q.FreezeEraseRequest(ctx, dbwrite.FreezeEraseRequestParams{
			ID:             r.id,
			ProjectID:      r.projectID,
			DistinctIds:    r.ids,
			EventsAffected: r.events,
		})
		if err != nil {
			slog.ErrorContext(ctx, "failed to freeze an erase request", append(log, slogx.Error(err))...)
			telemetry.RecordError(ctx, err)
			return err
		}
		if n == 0 {
			slog.InfoContext(ctx, "erase request left pending before its freeze; skipped", log...)
			return nil
		}
		// A note's chart query can filter on the person, as a distinct id or an
		// external id. Its note stays; the chart it was written on goes.
		if _, err := q.ClearAnnotationChartQueriesNaming(ctx, dbwrite.ClearAnnotationChartQueriesNamingParams{
			ProjectID: r.projectID,
			Ids:       r.ids,
		}); err != nil {
			slog.ErrorContext(ctx, "failed to clear chart queries naming an erased person", append(log, slogx.Error(err))...)
			telemetry.RecordError(ctx, err)
			return err
		}
		if r.profileID != "" {
			// Devices first: the profile_id foreign key is on delete set null, so deleting the profile
			// first would leave its devices, push tokens included, with no profile to find them by.
			if _, err := q.DeleteDevicesByProfileID(ctx, dbwrite.DeleteDevicesByProfileIDParams{
				ProfileID: postgres.NewText(r.profileID),
				ProjectID: r.projectID,
			}); err != nil {
				slog.ErrorContext(ctx, "failed to delete an erased profile's devices", append(log, slogx.Error(err))...)
				telemetry.RecordError(ctx, err)
				return err
			}
			if _, err := q.HardDeleteProfileByIDAndProjectID(ctx, dbwrite.HardDeleteProfileByIDAndProjectIDParams{
				ID:        r.profileID,
				ProjectID: r.projectID,
			}); err != nil {
				slog.ErrorContext(ctx, "failed to delete an erased profile", append(log, slogx.Error(err))...)
				telemetry.RecordError(ctx, err)
				return err
			}
		}
		return nil
	})
}

// fail marks r failed for cause, which no later pass can change, if it is still pending: during
// the cutover the old worker may have finished it since the pass listed it.
func (s *Service) fail(ctx context.Context, r *pendingRequest, cause error) error {
	log := []any{slog.String("request_id", r.id), slog.String("project_id", r.projectID)}
	n, err := s.write.FailEraseRequest(ctx, dbwrite.FailEraseRequestParams{
		ID:        r.id,
		ProjectID: r.projectID,
		Status:    "pending",
		Error:     postgres.NewOptionalText(cause.Error()),
	})
	if err != nil {
		slog.ErrorContext(ctx, "failed to mark an erase request failed", append(log, slogx.Error(err))...)
		telemetry.RecordError(ctx, err)
		return err
	}
	if n == 0 {
		slog.InfoContext(ctx, "erase request left pending before it could be failed; skipped", log...)
		return nil
	}
	slog.ErrorContext(ctx, "erase request failed", append(log, slogx.Error(cause))...)
	telemetry.RecordError(ctx, cause)
	return nil
}
