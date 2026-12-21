package profiles

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pug-sh/pug/internal/cookieless"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/rs/xid"
)

// GDPR/DPDP data-subject erasure (roadmap section 4.1). This file is the
// synchronous prelude: it records the request, soft-deletes the PostgreSQL
// profile and deactivates its devices. The erasure pass (internal/core/erasure,
// run by pug cron erasure) carries the request out later, deleting the subject
// from every store. The pass's ClickHouse profile delete is the authoritative
// read-hide; the prelude writes no separate ClickHouse tombstone (it would race
// the pass's delete and could resurrect a hidden row).

var (
	ErrDeletionRequestNotFound = errors.New("profiles: deletion request not found")
	// ErrDegradedAliasErasure is returned when an erase-by-id resolves through an
	// alias to a canonical that has no live profile row AND is itself an alias,
	// i.e. the subject spans an alias CHAIN whose full identifier fan-out cannot
	// be frozen by single-level resolution. Rather than silently erase only the
	// presented id's residual events and report the DSAR 'completed' (a partial
	// erasure misreported as fulfilled), the request fails closed so the
	// inconsistency is surfaced for manual reconciliation.
	ErrDegradedAliasErasure = errors.New("profiles: erase-by-id resolved to a chained alias with no live canonical")
	// ErrInvalidComplianceStatus is returned by ParseComplianceStatus when a DB value
	// is not a recognized lifecycle status, so a corrupt column surfaces loudly
	// instead of flowing through as an unchecked cast. (There is no kind parse: the
	// erase read boundary enforces kind = 'erase' in SQL via GetEraseRequestByID,
	// which is stronger than a Go-side check.)
	ErrInvalidComplianceStatus = errors.New("profiles: invalid compliance status")
	// ErrTooManyOpenErasures is returned when a new erase request, or a failed one
	// asked again, would put a project past MaxOpenErasures open requests. A request
	// already open for the subject is still returned.
	ErrTooManyOpenErasures = errors.New("profiles: too many open erase requests")
)

// MaxOpenErasures is how many erase requests a project may have open (pending or
// processing) at once: one pass's freeze limit, so a pass can freeze a project's
// whole backlog. Concurrent requests can each pass the count, so the cap can be
// passed by however many run at once.
const MaxOpenErasures = 1000

// ComplianceStatus is the lifecycle of a compliance request. Mirrors the
// compliance_requests.status CHECK constraint and the proto
// ComplianceRequestStatus enum. The DB column is plain text, so values cross the
// sqlc boundary as strings; this type keeps the service surface honest.
type ComplianceStatus string

const (
	ComplianceStatusPending    ComplianceStatus = "pending"
	ComplianceStatusProcessing ComplianceStatus = "processing"
	ComplianceStatusCompleted  ComplianceStatus = "completed"
	ComplianceStatusFailed     ComplianceStatus = "failed"
)

// ComplianceKind discriminates the unified DSAR ledger. Mirrors the
// compliance_requests.kind CHECK constraint.
type ComplianceKind string

const (
	ComplianceKindErase  ComplianceKind = "erase"
	ComplianceKindExport ComplianceKind = "export"
)

// ParseComplianceStatus validates a raw DB status string at the single read
// boundary, so the rest of the service works with a known-good value rather than
// an unchecked ComplianceStatus(...) cast that would silently propagate a corrupt
// column. The status CHECK constraint makes a bad value unreachable in practice;
// this is the defensive complement.
func ParseComplianceStatus(s string) (ComplianceStatus, error) {
	switch ComplianceStatus(s) {
	case ComplianceStatusPending, ComplianceStatusProcessing, ComplianceStatusCompleted, ComplianceStatusFailed:
		return ComplianceStatus(s), nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidComplianceStatus, s)
	}
}

// canReopen reports whether a repeated request in this state needs its status
// reset to 'pending'. Only 'failed' is revived; 'pending'/'processing' are already
// open, and the erasure pass carries them on.
func (s ComplianceStatus) canReopen() bool { return s == ComplianceStatusFailed }

// Postgres open-status unique indexes (migration 015) that dedup concurrent
// first-time requests for the same subject.
const (
	complianceOpenProfileUnique  = "compliance_requests_open_profile_uniq"
	complianceOpenExternalUnique = "compliance_requests_open_external_uniq"
)

// isComplianceOpenRequestConflict reports whether err is the unique-violation
// raised when a concurrent first-time request for the same subject already holds
// the open (pending/processing) slot. The caller returns the winner instead of
// surfacing the error.
func isComplianceOpenRequestConflict(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == pgerrcode.UniqueViolation &&
		(pgErr.ConstraintName == complianceOpenProfileUnique ||
			pgErr.ConstraintName == complianceOpenExternalUnique)
}

// RequestErasureByID enqueues erasure of the data subject identified by a
// person id (the dashboard "delete this profile" path). The id can name an
// identified profile (PostgreSQL row), a derived anonymous person (the id IS
// the events distinct_id, no Postgres row exists), an alias claimed by an
// identify merge (the canonical data subject is erased), an external_id a
// caller picked up from an events row, or an id a note's chart query still
// holds. An id that resolves to none of these returns ErrProfileNotFound.
func (s *Service) RequestErasureByID(ctx context.Context, projectID, profileID, requestedBy string) (string, ComplianceStatus, error) {
	// Idempotency: reuse an existing non-completed erase request for
	// this profile rather than creating a duplicate ledger row. This must run
	// before the profile lookup below, the prelude soft-deletes the profile, so
	// a retry after the first request would otherwise 404 here and lose the only
	// path to revive a failed erasure.
	if requestID, status, ok, err := s.reopenErasure(ctx, projectID, profileID, ""); err != nil {
		return requestID, status, err
	} else if ok {
		return requestID, status, nil
	}

	profile, err := s.read.GetProfileByIDAndProjectID(ctx, dbread.GetProfileByIDAndProjectIDParams{
		ID:        profileID,
		ProjectID: projectID,
	})
	switch {
	case err == nil:
		return s.requestErasure(ctx, projectID, profile.ExternalID.String, profile.ID, requestedBy)
	case errors.Is(err, pgx.ErrNoRows):
		// No PostgreSQL profile, the id may still name a real person in
		// ClickHouse. Resolve below.
		return s.requestErasureByUnresolvedID(ctx, projectID, profileID, requestedBy)
	default:
		slog.ErrorContext(ctx, "failed resolving profile for erasure", slogx.Error(err),
			slog.String("profile_id", profileID), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}
}

// requestErasureByUnresolvedID handles a by-id erasure whose id has no
// PostgreSQL profile row. Three legitimate shapes reach here, tried in order:
//
//  1. an alias claimed by an identify merge, the data subject is the
//     canonical profile, so erase that (its fan-out covers this alias);
//  2. an id that is actually an external_id (event rows display external_ids
//     as the user key post-identify), route to the external_id path, which
//     resolves the profile and its full fan-out itself;
//  3. a derived anonymous person, the id IS the events distinct_id; erase by
//     the bare id, which touches no Postgres profile/device rows: the ledger
//     row is written as for every shape, but the prelude's soft-delete +
//     device-deactivate and the pass's hard-deletes all match zero rows for
//     an id with no Postgres profile. Its ClickHouse profiles/aliases deletes
//     cover any stray rows keyed by this id.
//
// The third shape also takes an id with no activity left that a note's chart
// query still holds, such as once retention deleted the person's events: the
// freeze clears that query.
func (s *Service) requestErasureByUnresolvedID(ctx context.Context, projectID, id, requestedBy string) (string, ComplianceStatus, error) {
	if id == "" {
		// An empty id can never name a person; without this guard a stray
		// empty-distinct_id activity row would make Delete("") erasable.
		return "", "", ErrProfileNotFound
	}
	if s.ch == nil {
		// No ClickHouse conn wired: the derived-person store is unreachable, so
		// we cannot tell whether this id names a subject. Fail loud (matching
		// getPerson) rather than reporting ErrProfileNotFound, on an erasure a
		// false "not found" would tell a controller the subject has no data when
		// the system merely could not check.
		return "", "", errors.New("profiles: clickhouse conn is nil")
	}
	canonicalID, isAlias, err := s.resolveAliasTarget(ctx, projectID, id)
	if err != nil {
		err = fmt.Errorf("resolve alias for erasure: %w", err)
		slog.ErrorContext(ctx, "failed resolving alias target for erasure", slogx.Error(err),
			slog.String("id", id), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}
	if isAlias && canonicalID != id {
		// Reuse an open request for the canonical subject before creating a
		// fresh one (the caller's reopen check was keyed by the alias id).
		if requestID, status, ok, err := s.reopenErasure(ctx, projectID, canonicalID, ""); err != nil {
			return requestID, status, err
		} else if ok {
			return requestID, status, nil
		}
		canonical, err := s.read.GetProfileByIDAndProjectID(ctx, dbread.GetProfileByIDAndProjectIDParams{
			ID:        canonicalID,
			ProjectID: projectID,
		})
		switch {
		case err == nil:
			return s.requestErasure(ctx, projectID, canonical.ExternalID.String, canonical.ID, requestedBy)
		case errors.Is(err, pgx.ErrNoRows):
			// The canonical has no live profile row. Discriminate two shapes by
			// asking whether the canonical is ITSELF an alias:
			//   - terminal (not an alias): a real canonical whose own erasure
			//     already completed. The bare-id fall-through cleans up any
			//     residual events for the presented id and returns
			//     ErrProfileNotFound when there are none, correct and safe.
			//   - chained (itself an alias): the subject spans an alias chain
			//     (id to canonicalID to ...) whose full identifier fan-out
			//     single-level resolution cannot freeze. Erasing only the
			//     presented id's residual events and reporting the DSAR completed
			//     would be a partial erase misreported as fulfilled, so fail
			//     closed and surface it for reconciliation.
			_, canonicalIsAlias, aerr := s.resolveAliasTarget(ctx, projectID, canonicalID)
			if aerr != nil {
				aerr = fmt.Errorf("resolve alias chain for erasure: %w", aerr)
				slog.ErrorContext(ctx, "failed resolving alias chain for erasure", slogx.Error(aerr),
					slog.String("alias_id", id), slog.String("canonical_id", canonicalID),
					slog.String("project_id", projectID))
				telemetry.RecordError(ctx, aerr)
				return "", "", aerr
			}
			if canonicalIsAlias {
				recordDegradedAliasErasure(ctx, "failed_closed")
				slog.ErrorContext(ctx, "erase-by-id resolved to a chained alias with no live canonical; failing closed",
					slog.String("alias_id", id), slog.String("canonical_id", canonicalID),
					slog.String("project_id", projectID))
				telemetry.RecordError(ctx, ErrDegradedAliasErasure)
				return "", "", ErrDegradedAliasErasure
			}
			// Terminal canonical: observable but safe residual cleanup.
			recordDegradedAliasErasure(ctx, "residual_cleanup")
			slog.WarnContext(ctx, "alias resolved to a terminal canonical with no Postgres row; degrading to bare-alias erasure",
				slog.String("alias_id", id), slog.String("canonical_id", canonicalID),
				slog.String("project_id", projectID))
		default:
			slog.ErrorContext(ctx, "failed resolving canonical profile for erasure", slogx.Error(err),
				slog.String("profile_id", canonicalID), slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return "", "", err
		}
	}

	_, err = s.read.GetProfileByProjectAndExternalID(ctx, dbread.GetProfileByProjectAndExternalIDParams{
		ProjectID:  projectID,
		ExternalID: id,
	})
	switch {
	case err == nil:
		return s.RequestErasureByExternalID(ctx, projectID, id, requestedBy)
	case errors.Is(err, pgx.ErrNoRows):
		// Not an external_id either, last shape below.
	default:
		slog.ErrorContext(ctx, "failed resolving profile by external_id for erasure", slogx.Error(err),
			slog.String("external_id", id), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}

	has, err := s.hasErasableActivity(ctx, projectID, id)
	if err != nil {
		err = fmt.Errorf("probe activity for erasure: %w", err)
		slog.ErrorContext(ctx, "failed probing activity for erasure", slogx.Error(err),
			slog.String("id", id), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}
	if !has {
		has, err = s.read.HasAnnotationChartQueryNaming(ctx, dbread.HasAnnotationChartQueryNamingParams{
			ProjectID: projectID,
			ID:        id,
		})
		if err != nil {
			err = fmt.Errorf("probe chart queries for erasure: %w", err)
			slog.ErrorContext(ctx, "failed probing chart queries for erasure", slogx.Error(err),
				slog.String("id", id), slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return "", "", err
		}
	}
	if !has {
		return "", "", ErrProfileNotFound
	}
	return s.requestErasure(ctx, projectID, "", id, requestedBy)
}

// hasErasableActivity reports whether an id names data this project actually
// holds, choosing the probe that can see it.
//
// The activity rollup is the right probe for ordinary ids because it is what the
// read path surfaces people from. It is the WRONG probe for a cookieless id:
// migration 011's WHERE keeps that prefix out of the activity MV by design (each
// daily rotation would mint a ghost person), so the rollup is blind to ids whose
// events plainly exist. Erasure asked the rollup anyway and answered
// ErrProfileNotFound for real data.
//
// That mattered once it became clear a controller can SEE these ids,
// GetEventExplorer and GetActivityFeed both return distinct_id without the
// rollup's cookieless filter (a bot-tagged one needs include_bots), so
// "not found" was reachable from a UI, on an Art. 17 obligation, for data the
// system was still holding. Cookieless ids therefore probe the events table
// directly. Pinned by TestErasure_ByID_CookielessIsErasable.
func (s *Service) hasErasableActivity(ctx context.Context, projectID, distinctID string) (bool, error) {
	if strings.HasPrefix(distinctID, cookieless.IDPrefix) {
		var n uint64
		if err := s.ch.QueryRow(ctx,
			"SELECT count() FROM events WHERE project_id = ? AND distinct_id = ?",
			projectID, distinctID,
		).Scan(&n); err != nil {
			return false, err
		}
		return n > 0, nil
	}
	return s.hasActivity(ctx, projectID, distinctID)
}

// hasActivity reports whether any activity rollup rows exist for the
// distinct_id, the same source that surfaces it as a derived anonymous person
// on the read path, so erasure-by-id accepts every id Profiles surfaces from
// that rollup.
//
// It is a superset of "is listed as a person", not an exact match: it does not
// re-apply the read path's claim exclusion, so (e.g.) a distinct_id reached via
// the degraded-alias fall-through is erasable without being separately listed.
// It is NOT a valid probe for cookieless ids, see hasErasableActivity, which
// routes those to the events table instead.
func (s *Service) hasActivity(ctx context.Context, projectID, distinctID string) (bool, error) {
	var n uint64
	if err := s.ch.QueryRow(ctx,
		"SELECT count() FROM distinct_id_activity_states WHERE project_id = ? AND distinct_id = ?",
		projectID, distinctID,
	).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// RequestErasureByExternalID enqueues erasure of the data subject identified by
// external_id (the controller-facing handle). It proceeds even when no profile
// row resolves, events can be keyed directly by external_id, and those must
// still be erased.
func (s *Service) RequestErasureByExternalID(ctx context.Context, projectID, externalID, requestedBy string) (string, ComplianceStatus, error) {
	// An empty external_id can never name a subject: anonymous rows carry a NULL
	// external_id, and the compliance_requests CHECK forbids an all-null row.
	// Mirror GetByExternalID and the by-id empty guard, report a clean
	// not-found rather than tripping the CHECK constraint as an opaque internal
	// error.
	if externalID == "" {
		return "", "", ErrProfileNotFound
	}
	// Idempotency: reuse an existing non-completed erase request for
	// this external_id rather than creating a duplicate ledger row.
	if requestID, status, ok, err := s.reopenErasure(ctx, projectID, "", externalID); err != nil {
		return requestID, status, err
	} else if ok {
		return requestID, status, nil
	}

	profileID := ""
	profile, err := s.read.GetProfileByProjectAndExternalID(ctx, dbread.GetProfileByProjectAndExternalIDParams{
		ProjectID:  projectID,
		ExternalID: externalID,
	})
	switch {
	case err == nil:
		profileID = profile.ID
	case errors.Is(err, pgx.ErrNoRows):
		// No profile, events keyed directly by external_id are still erased.
		slog.InfoContext(ctx, "erasure requested for external_id with no profile row",
			slog.String("external_id", externalID), slog.String("project_id", projectID))
	default:
		slog.ErrorContext(ctx, "failed resolving profile by external_id for erasure", slogx.Error(err),
			slog.String("external_id", externalID), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}
	return s.requestErasure(ctx, projectID, externalID, profileID, requestedBy)
}

// requestErasure is the shared synchronous prelude: create the audit row, soft
// delete the PostgreSQL profile and deactivate its devices (when a profile
// resolved), in one transaction. The erasure pass finds the row and hard-deletes
// every store, the ClickHouse profile included. profileID is "" when erasing by
// external_id with no resolved profile.
func (s *Service) requestErasure(ctx context.Context, projectID, externalID, profileID, requestedBy string) (string, ComplianceStatus, error) {
	requestID := xid.New().String()

	tx, err := s.pgW.Begin(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "failed starting erasure request transaction", slogx.Error(err),
			slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}
	defer func() {
		if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			slog.ErrorContext(ctx, "failed rolling back erasure request transaction", slogx.Error(rbErr),
				slog.String("project_id", projectID), slog.String("request_id", requestID))
			telemetry.RecordError(ctx, rbErr)
		}
	}()

	qtx := s.write.WithTx(tx)

	if err := s.roomForErasure(ctx, s.read.WithTx(tx), projectID); err != nil {
		return "", "", err
	}

	if _, err := qtx.CreateComplianceRequest(ctx, dbwrite.CreateComplianceRequestParams{
		ID:          requestID,
		ProjectID:   projectID,
		Kind:        string(ComplianceKindErase),
		ProfileID:   postgres.NewOptionalText(profileID),
		ExternalID:  postgres.NewOptionalText(externalID),
		RequestedBy: postgres.NewOptionalText(requestedBy),
	}); err != nil {
		// A concurrent first-time request for the same subject won the open-status
		// unique index (migration 015). This is the concurrent twin of the sequential
		// reopen gate at the top, abandon this tx and return the winner instead of
		// surfacing a duplicate-key error. Not logged as an error: it's an expected,
		// handled race, not a fault.
		if isComplianceOpenRequestConflict(err) {
			if rbErr := tx.Rollback(ctx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
				slog.ErrorContext(ctx, "failed rolling back after compliance insert conflict", slogx.Error(rbErr),
					slog.String("project_id", projectID), slog.String("request_id", requestID))
				telemetry.RecordError(ctx, rbErr)
			}
			if rid, status, ok, rerr := s.reopenErasure(ctx, projectID, profileID, externalID); rerr != nil {
				return rid, status, rerr
			} else if ok {
				return rid, status, nil
			}
			// Conflict but nothing reopenable (the winner completed between our failed
			// insert and the reopen lookup): fall through to report the original error.
		}
		slog.ErrorContext(ctx, "failed creating deletion request", slogx.Error(err),
			slog.String("project_id", projectID), slog.String("request_id", requestID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}

	if profileID != "" {
		if _, err := qtx.SoftDeleteProfileByIDAndProjectID(ctx, dbwrite.SoftDeleteProfileByIDAndProjectIDParams{
			ID:        profileID,
			ProjectID: projectID,
		}); err != nil {
			slog.ErrorContext(ctx, "failed soft-deleting profile for erasure", slogx.Error(err),
				slog.String("profile_id", profileID), slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return "", "", err
		}
		if _, err := qtx.DeactivateDevicesByProfileID(ctx, dbwrite.DeactivateDevicesByProfileIDParams{
			ProfileID: postgres.NewText(profileID),
			ProjectID: projectID,
		}); err != nil {
			slog.ErrorContext(ctx, "failed deactivating devices for erasure", slogx.Error(err),
				slog.String("profile_id", profileID), slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return "", "", err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		slog.ErrorContext(ctx, "failed committing erasure request transaction", slogx.Error(err),
			slog.String("project_id", projectID), slog.String("request_id", requestID))
		telemetry.RecordError(ctx, err)
		return "", "", err
	}

	slog.InfoContext(ctx, "data subject erasure requested",
		slog.String("project_id", projectID), slog.String("request_id", requestID),
		slog.Bool("has_profile", profileID != ""))
	return requestID, ComplianceStatusPending, nil
}

// reopenErasure looks for an existing non-completed erase request for the same
// data subject and, if found, returns it instead of letting the caller create a
// duplicate ledger row. A 'failed' request is revived to 'pending', out of its
// batch, for the next erasure pass; a 'pending' or 'processing' one is already
// on its way. One that another retry revived after the read is returned as it
// now is. The pass resolves identity from the request row's profile_id, or its
// frozen identifiers, so a revived request stays correct even though the
// prelude has already soft-deleted the profile. Returns ok=false when no
// reopenable request exists, so the caller proceeds to create a fresh one.
// profileID is "" on the external_id path and externalID is "" on the by-id
// path; at least one is always set.
func (s *Service) reopenErasure(ctx context.Context, projectID, profileID, externalID string) (string, ComplianceStatus, bool, error) {
	existing, err := s.read.GetReopenableComplianceRequest(ctx, dbread.GetReopenableComplianceRequestParams{
		ProjectID:  projectID,
		Kind:       string(ComplianceKindErase),
		ProfileID:  profileID,
		ExternalID: externalID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", false, nil
		}
		slog.ErrorContext(ctx, "failed looking up reopenable erasure request", slogx.Error(err),
			slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", false, err
	}

	status, err := ParseComplianceStatus(existing.Status)
	if err != nil {
		slog.ErrorContext(ctx, "reopenable erasure request has invalid status", slogx.Error(err),
			slog.String("request_id", existing.ID), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", "", false, err
	}
	if status.canReopen() {
		if err := s.roomForErasure(ctx, s.read, projectID); err != nil {
			return "", "", false, err
		}
		n, err := s.write.ReopenComplianceRequest(ctx, dbwrite.ReopenComplianceRequestParams{
			ID:        existing.ID,
			ProjectID: projectID,
		})
		if err != nil {
			slog.ErrorContext(ctx, "failed reviving failed erasure request", slogx.Error(err),
				slog.String("request_id", existing.ID), slog.String("project_id", projectID))
			telemetry.RecordError(ctx, err)
			return "", "", false, err
		}
		status = ComplianceStatusPending
		if n == 0 {
			// Another retry revived it since the read, and a pass may have moved it on.
			if status, err = s.currentStatus(ctx, projectID, existing.ID); err != nil {
				return "", "", false, err
			}
		}
	}

	slog.InfoContext(ctx, "data subject erasure already requested",
		slog.String("project_id", projectID), slog.String("request_id", existing.ID),
		slog.String("prior_status", existing.Status))
	return existing.ID, status, true, nil
}

// roomForErasure returns ErrTooManyOpenErasures when the project already has
// MaxOpenErasures erase requests open.
func (s *Service) roomForErasure(ctx context.Context, q *dbread.Queries, projectID string) error {
	n, err := q.CountOpenEraseRequests(ctx, projectID)
	if err != nil {
		slog.ErrorContext(ctx, "failed counting open erasure requests", slogx.Error(err),
			slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return err
	}
	if n >= MaxOpenErasures {
		return ErrTooManyOpenErasures
	}
	return nil
}

// currentStatus reads the status an erase request has now.
func (s *Service) currentStatus(ctx context.Context, projectID, requestID string) (ComplianceStatus, error) {
	row, err := s.read.GetEraseRequestByID(ctx, dbread.GetEraseRequestByIDParams{ID: requestID, ProjectID: projectID})
	if err != nil {
		slog.ErrorContext(ctx, "failed rereading an erasure request another retry revived", slogx.Error(err),
			slog.String("request_id", requestID), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	status, err := ParseComplianceStatus(row.Status)
	if err != nil {
		slog.ErrorContext(ctx, "erasure request has invalid status", slogx.Error(err),
			slog.String("request_id", requestID), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return "", err
	}
	return status, nil
}

// GetDeletionRequest returns the audit row for an erasure request so a
// controller can prove fulfilment.
func (s *Service) GetDeletionRequest(ctx context.Context, projectID, requestID string) (dbread.ComplianceRequest, error) {
	// Scoped to kind = 'erase' (GetEraseRequestByID): an export row carrying this id
	// reads as not-found, so the erasure-status RPC can never surface an export row.
	req, err := s.read.GetEraseRequestByID(ctx, dbread.GetEraseRequestByIDParams{
		ID:        requestID,
		ProjectID: projectID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return dbread.ComplianceRequest{}, ErrDeletionRequestNotFound
		}
		slog.ErrorContext(ctx, "failed loading deletion request", slogx.Error(err),
			slog.String("request_id", requestID), slog.String("project_id", projectID))
		telemetry.RecordError(ctx, err)
		return dbread.ComplianceRequest{}, err
	}
	return req, nil
}
