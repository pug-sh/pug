package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// Pass moves every org's retention state on a run. Then it deletes the recordings past
// each org's length, whatever the switch says, and the history past each org's cut, or
// with the switch off logs what it would delete (docs/architecture/data-retention.md).
// An org that fails keeps all it has and fails the pass; the next day's run retries it.
func (s *Service) Pass(ctx context.Context, now time.Time) error {
	if s.ch == nil {
		return ErrNoClickHouse
	}
	slog.InfoContext(ctx, "retention pass", slog.Bool("enabled", s.cfg.Enabled))
	orgs, err := s.read.ListOrgIDs(ctx)
	if err != nil {
		return failed(ctx, "list orgs", err)
	}
	rows, err := s.read.ListRetentionStates(ctx)
	if err != nil {
		return failed(ctx, "list retention states", err)
	}
	states := make(map[string]orgState, len(rows))
	for _, row := range rows {
		states[row.OrgID] = stateFromRow(row)
	}

	var errs []error
	cuts, recordingDays := map[string]time.Time{}, map[string]int64{}
	for _, orgID := range orgs {
		// Else a pass past its deadline reports every org left as a failed read.
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, failed(ctx, "cut short", err))...)
		}
		cur, ok := states[orgID]
		if !ok {
			cur = noRow
		}
		next, err := s.advance(ctx, orgID, cur, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("org %s: %w", orgID, err))
			continue
		}
		recordingDays[orgID] = next.recordings.days
		if at, ok := cut(now, next.events.days); ok {
			cuts[orgID] = at
		}
	}
	// The recordings go first, so slow deletes of history can't use up their time.
	return errors.Join(append(errs, s.passRecordings(ctx, orgs, recordingDays, now), s.deleteBefore(ctx, cuts))...)
}

func (s *Service) passRecordings(ctx context.Context, orgs []string, days map[string]int64, now time.Time) error {
	e, err := s.recordingsExpiry(ctx, orgs, days, now)
	if err != nil {
		return err
	}
	if err := s.expireRecordings(ctx, e); err != nil {
		return err
	}
	// The servers' hourly check trusts this mark, so an org that failed leaves it off, and
	// so does a pass with no file storage, which looked at no files.
	if len(days) < len(orgs) || s.recordings == nil {
		return nil
	}
	if err := s.write.MarkCronRun(ctx, dbwrite.MarkCronRunParams{
		Task: recordings.RetentionTask, LastRunAt: postgres.NewTimestamptz(now),
	}); err != nil {
		return failed(ctx, "note that recordings are cleaned up", err)
	}
	return nil
}

// advance moves one org's state a run on, to the lengths its deletes use.
func (s *Service) advance(ctx context.Context, orgID string, cur orgState, now time.Time) (orgState, error) {
	ent, err := s.ents.GetEntitlement(ctx, orgID, now)
	if err != nil {
		return orgState{}, err
	}
	var days int64
	if ent.RetentionDays != nil {
		days = *ent.RetentionDays
	}
	lapsed := false
	if cur.events.drops(days) {
		if lapsed, err = s.lapsed(ctx, orgID, ent); err != nil {
			return orgState{}, err
		}
	}
	next := orgState{
		events: cur.events.next(days, lapsed, now),
		// Never held for an expire: a recording shows a person's screen, so it mustn't
		// stay because an operator forgot.
		recordings: cur.recordings.next(ent.RecordingsDays, false, now),
	}
	if next.events != cur.events {
		if err := s.write.UpsertRetentionState(ctx, next.events.params(orgID)); err != nil {
			return orgState{}, failed(ctx, "store the retention state of org "+orgID, err)
		}
	}
	if next.recordings != cur.recordings {
		if err := s.write.UpsertRecordingRetentionState(ctx, next.recordings.recordingParams(orgID)); err != nil {
			return orgState{}, failed(ctx, "store the recordings' retention state of org "+orgID, err)
		}
	}
	logMove(ctx, orgID, "events", cur.events, next.events)
	logMove(ctx, orgID, "recordings", cur.recordings, next.recordings)
	return next, nil
}

func logMove(ctx context.Context, orgID, of string, cur, next state) {
	attrs := []any{slog.String("org_id", orgID), slog.String("of", of), daysAttr("days", next.days)}
	if next.days != cur.days {
		slog.InfoContext(ctx, "retention length applies", append(attrs, daysAttr("was", cur.days),
			slog.String("expired_by", cur.expiredBy))...)
	}
	switch {
	case next.pendingDays == 0:
	case next.pendingSince.IsZero():
		slog.InfoContext(ctx, "retention drop waits for an expire", append(attrs, daysAttr("pending_days", next.pendingDays))...)
	default:
		slog.InfoContext(ctx, "retention drop waits", append(attrs, daysAttr("pending_days", next.pendingDays),
			slog.Time("applies_at", next.pendingSince.Add(wait)))...)
	}
}

// lapsed reports a drop to free's length after every subscription the org had
// has ended. Paid history then goes only once an operator expires it.
func (s *Service) lapsed(ctx context.Context, orgID string, ent entitlement.Entitlement) (bool, error) {
	if !ent.BillingEnabled || ent.Status != entitlement.StatusFree {
		return false, nil
	}
	rec, err := s.ents.StoredRecord(ctx, orgID)
	if err != nil {
		return false, err
	}
	// An operator's own length, not free's.
	if rec.RetentionDaysOverride > 0 {
		return false, nil
	}
	subs, err := s.read.ListBillingSubscriptionsByOrg(ctx, orgID)
	if err != nil {
		return false, failed(ctx, "list the subscriptions of org "+orgID, err)
	}
	// A failed subscription never took a payment.
	for _, sub := range subs {
		if billing.SubStatus(sub.Status) != billing.SubStatusFailed {
			return true, nil
		}
	}
	return false, nil
}
