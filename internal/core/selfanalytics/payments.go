package selfanalytics

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/deps/dodo"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// payments reports each payment that succeeded or failed, by the provider's message about it.
func (s *Service) payments(ctx context.Context) error {
	return eachPage(ctx, "payments", func(afterID string) ([]dbread.ListUnreportedPaymentDeliveriesRow, error) {
		return s.reads.ListUnreportedPaymentDeliveries(ctx, dbread.ListUnreportedPaymentDeliveriesParams{
			ProjectID: s.projectID, Provider: dodo.Name, EventTypes: []string{dodo.PaymentSucceeded, dodo.PaymentFailed}, AfterID: afterID, PageSize: pageSize,
		})
	}, func(d dbread.ListUnreportedPaymentDeliveriesRow) string { return d.WebhookID }, func(deliveries []dbread.ListUnreportedPaymentDeliveriesRow) error {
		var (
			reports []report
			errs    []error
		)
		for _, d := range deliveries {
			payment, err := s.payment(ctx, d)
			reports, errs = append(reports, payment...), append(errs, err)
		}
		return errors.Join(append(errs, s.store(ctx, reports))...)
	})
}

// payment returns the report of one payment. There is none for a card that was only replaced, which costs nothing, and none
// while pug doesn't know the subscription, because the payment can arrive first.
func (s *Service) payment(ctx context.Context, d dbread.ListUnreportedPaymentDeliveriesRow) ([]report, error) {
	p, err := dodo.DecodePayment(d.Payload)
	if err != nil {
		return nil, failed(ctx, "read the message "+d.WebhookID, err)
	}
	if p.TotalAmount == 0 {
		return nil, nil
	}
	sub, err := s.reads.GetPaidSubscription(ctx, dbread.GetPaidSubscriptionParams{Provider: dodo.Name, ProviderSubID: p.SubscriptionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, failed(ctx, "look up what the payment in "+d.WebhookID+" is for", err)
	}

	var amount *float64
	var currency *string
	// The tax is no income. Other currencies needn't have hundredths, such as yen.
	if p.Tax != nil && p.TotalAmount > *p.Tax && p.Currency == billing.Currency {
		amount, currency = new(float64(p.TotalAmount-*p.Tax)/100), &p.Currency
	}
	var event proto.Message
	if d.EventType == dodo.PaymentSucceeded {
		event = commoneventsv1.PaymentSucceededProperties_builder{
			PaymentId: &p.PaymentID, SubscriptionId: &sub.ID, PlanId: &sub.PlanSlug, PlanName: planName(sub.PlanSlug), Amount: amount, Currency: currency,
		}.Build()
	} else {
		event = commoneventsv1.PaymentFailedProperties_builder{
			PaymentId: &p.PaymentID, SubscriptionId: &sub.ID, PlanId: &sub.PlanSlug, PlanName: planName(sub.PlanSlug), Amount: amount, Currency: currency, Reason: p.ErrorCode,
		}.Build()
	}
	return []report{{about: subject{orgID: sub.OrgID}, key: d.WebhookID, at: p.CreatedAt, event: event, extra: props{"workspaceId": text(sub.OrgID)}}}, nil
}

// freeEvents reports each organization that has used up the free events of its present usage period.
func (s *Service) freeEvents(ctx context.Context) error {
	now, least := time.Now(), int64(math.MaxInt64)
	for _, plan := range entitlement.Plans() {
		least = min(least, plan.FreeEvents)
	}
	return eachPage(ctx, "usage periods", func(afterKey string) ([]dbread.ListUnreportedFullPeriodsRow, error) {
		return s.reads.ListUnreportedFullPeriods(ctx, dbread.ListUnreportedFullPeriodsParams{
			ProjectID: s.projectID, FreeEvents: least, AfterKey: afterKey, PageSize: pageSize,
		})
	}, func(p dbread.ListUnreportedFullPeriodsRow) string { return p.Key }, func(periods []dbread.ListUnreportedFullPeriodsRow) error {
		var (
			reports []report
			errs    []error
		)
		for _, p := range periods {
			ent, err := s.ents.GetEntitlement(ctx, p.OrgID, now)
			if err != nil {
				errs = append(errs, err) // which it has logged
				continue
			}
			// There is no number of them with billing off. And a period with another start is left from before the organization's were
			// moved to another day.
			if ent.IncludedEvents == nil || p.EventCount < *ent.IncludedEvents || !p.PeriodStart.Time.Equal(ent.PeriodStart) {
				continue
			}
			reports = append(reports, report{
				about: subject{orgID: p.OrgID}, kind: "free_events_used_up", key: p.Key, at: p.UsageComputedAt.Time, earliest: p.PeriodStart.Time,
				extra: props{"workspaceId": text(p.OrgID), "planId": text(ent.Slug)},
			})
		}
		return errors.Join(append(errs, s.store(ctx, reports))...)
	})
}
