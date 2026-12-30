package selfanalytics

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// subscriptions reports what happened to each subscription since the last look at it.
func (s *Service) subscriptions(ctx context.Context) error {
	return s.compare(ctx, "subscriptions", func(last time.Time) error {
		return eachPage(ctx, "changed subscriptions", func(afterID string) ([]dbread.ListChangedSubscriptionsRow, error) {
			return s.reads.ListChangedSubscriptions(ctx, dbread.ListChangedSubscriptionsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
		}, func(row dbread.ListChangedSubscriptionsRow) string { return row.ID }, func(rows []dbread.ListChangedSubscriptionsRow) error {
			errs := make([]error, len(rows))
			for i, row := range rows {
				errs[i] = s.look(ctx, row, last)
			}
			return errors.Join(errs...)
		})
	})
}

// look stores what happened to a subscription together with what it saw, or neither while there is nobody to tell.
func (s *Service) look(ctx context.Context, row dbread.ListChangedSubscriptionsRow, last time.Time) error {
	if stateOf(row.Status) == unpaid && stateOf(row.LastStatus.String) != unpaid {
		return nil // pug has no word for what it is now, so the next look compares with what it was before
	}
	reports := changes(row, last)
	events, err := s.rows(ctx, reports)
	if err != nil || len(events.Keys) < len(reports) {
		return err
	}
	if err := pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		w := s.writes.WithTx(tx)
		if err := w.CreateSelfAnalyticsEvents(ctx, events); err != nil {
			return err
		}
		return w.SaveSelfAnalyticsSubscription(ctx, dbwrite.SaveSelfAnalyticsSubscriptionParams{
			ProjectID: s.projectID, SubscriptionID: row.ID,
			Status: row.Status, PlanSlug: row.PlanSlug, CurrentPeriodStart: row.CurrentPeriodStart,
		})
	}); err != nil {
		return failed(ctx, "store what happened to a subscription", err, slog.String("subscription_id", row.ID))
	}
	return nil
}

// state is what a subscription's status means to a reader of the events.
type state int

const (
	unpaid state = iota // its first payment failed or is still to come, or pug has no word for it
	live
	paused
	over
)

func stateOf(status string) state {
	switch billing.SubStatus(status) {
	case billing.SubStatusActive, billing.SubStatusPastDue: // a failed card has its time to be replaced
		return live
	case billing.SubStatusPaused:
		return paused
	case billing.SubStatusCancelled, billing.SubStatusExpired:
		return over
	case billing.SubStatusFailed:
	}
	return unpaid
}

// changes returns what happened to a subscription since the last look, which began at last, or since it was made when there was none.
//
// Only two times come from the provider or from the making: the start, and that of a period. The rest has the time when pug
// last heard of the subscription, which is right for a change that the last look didn't see yet, but not for an old one: the
// reconcile job hears of each subscription anew on every run. So on the first look, one that is paused or over is only said to have started.
func changes(row dbread.ListChangedSubscriptionsRow, last time.Time) []report {
	var (
		was, is = unpaid, stateOf(row.Status)
		heard   = row.ProviderUpdatedAt.Time
		since   = row.CreateTime.Time // the start of the last period we know
		id      = &row.ID
		plan    = &row.PlanSlug
		name    = planName(row.PlanSlug)
		reports []report
	)
	if row.LastStatus.Valid {
		was = stateOf(row.LastStatus.String)
	}
	if neverRan := row.LastStatus.Valid && was == unpaid && is != live; neverRan || is == unpaid {
		return nil
	}
	tell := func(key string, at time.Time, event proto.Message) {
		reports = append(reports, report{about: subject{orgID: row.OrgID}, key: key, at: at, event: event, extra: props{"workspaceId": text(row.OrgID)}})
	}
	// notice tells what has no other time than when pug heard of it.
	notice := func(key string, event proto.Message) {
		tell(key, heard, event)
		reports[len(reports)-1].earliest = last
	}
	at := func(t time.Time) string { return row.ID + "/" + t.UTC().Format(time.RFC3339Nano) }

	switch {
	case was == unpaid:
		started := commoneventsv1.SubscriptionStartedProperties_builder{SubscriptionId: id, PlanId: plan, PlanName: name}
		if row.PriceCents > 0 && row.Currency == billing.Currency { // others needn't have hundredths, such as yen
			started.Amount, started.Currency = new(float64(row.PriceCents)/100), &row.Currency
		}
		if row.LastStatus.Valid {
			since = heard
			notice(row.ID, started.Build())
		} else {
			tell(row.ID, since, started.Build())
		}
	case row.LastPeriodStart.Valid:
		since = row.LastPeriodStart.Time
	}
	if was != unpaid && was != is {
		switch is {
		case live:
			notice(at(heard), commoneventsv1.SubscriptionResumedProperties_builder{SubscriptionId: id, PlanId: plan, PlanName: name}.Build())
		case paused:
			notice(at(heard), commoneventsv1.SubscriptionPausedProperties_builder{SubscriptionId: id, PlanId: plan, PlanName: name}.Build())
		case over:
			notice(at(heard), commoneventsv1.SubscriptionCanceledProperties_builder{SubscriptionId: id, PlanId: plan, PlanName: name}.Build())
		case unpaid:
		}
	}
	if was != unpaid && row.LastPlanSlug.String != row.PlanSlug {
		notice(at(heard)+"/"+row.PlanSlug, commoneventsv1.SubscriptionChangedProperties_builder{ // two changes can have one time
			SubscriptionId: id, PreviousPlanId: &row.LastPlanSlug.String, PreviousPlanName: planName(row.LastPlanSlug.String), NewPlanId: plan, NewPlanName: name,
		}.Build())
		return reports // the period that starts with another plan is no renewal
	}
	// The provider can set the start of a period right by a little.
	if start := row.CurrentPeriodStart; is == live && start.Valid && start.Time.Sub(since) > 24*time.Hour {
		tell(at(start.Time), start.Time, commoneventsv1.SubscriptionRenewedProperties_builder{SubscriptionId: id, PlanId: plan, PlanName: name}.Build())
	}
	return reports
}

// planName is a plan's name in the catalog. A deal has a name of its own, which can be the customer's, so it is just Custom.
func planName(slug string) *string {
	if slug == entitlement.SlugCustom {
		return new(entitlement.CustomDisplayName)
	}
	if plan, ok := entitlement.PlanBySlug(slug); ok {
		return &plan.DisplayName
	}
	return nil
}
