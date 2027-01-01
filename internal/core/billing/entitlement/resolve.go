// Package entitlement answers what an org is entitled to: the usage-plan catalog,
// the stored row, the live subscription the subscription package writes, and the
// resolution of the three against the clock, where a live subscription outranks the
// row. It counts nothing (consumption is internal/core/usage's job), and prices
// nothing: every rate lives on the provider's product.
//
// An allowance drives a banner and never a rejected event, so a wrong row costs a
// wrong number on a page. DomainNames only decides whether the dashboard adds a name.
// Nothing on the ingestion path imports this package, and nothing here issues a
// ClickHouse query.
package entitlement

import (
	"time"

	"github.com/pug-sh/pug/internal/core/billing"
	coreusage "github.com/pug-sh/pug/internal/core/usage"
)

// Status is the entitlement state, DERIVED at read time from the billing switch and
// the live subscription. A stored status would be a second source of truth that
// can disagree with the rows beside it, and keeping it honest costs a sweep job.
type Status string

const (
	StatusActive Status = "ACTIVE"
	StatusFree   Status = "FREE"
)

// AllStatuses is every status Resolve can produce, so a table-driven RPC mapping can
// assert it covers them: a status added here and missed there ships as UNSPECIFIED.
func AllStatuses() []Status { return []Status{StatusActive, StatusFree} }

// Record is the stored entitlement row. Absent for almost every org: the normal
// state, not a defect.
type Record struct {
	Present bool

	AnchorDay           int
	ContractEndsAt      time.Time
	DisplayNameOverride string
	Note                string
	PlanSlug            string
	// The provider product a negotiated deal is bought against: set exactly when
	// PlanSlug is custom. Operator-written, and what makes a deal purchasable.
	ProviderProductID string
	// The catalog plan a deal splits over, set exactly when PlanSlug is custom. Pinned
	// when the product is set, since the product carries one meter per tier of the plan
	// it was made against, so a reprice never moves a deal. Never operator-written.
	BasePlanSlug string

	// 0 means no override: each column is checked > 0, so zero cannot be a stored
	// value and none needs a pointer to stay distinguishable.
	IncludedEventsOverride  int64
	RetentionDaysOverride   int64
	RecordingsLimitOverride int64
	RecordingsDaysOverride  int64

	// DomainNames is an operator's yes to an org that pays for nothing: it may add names
	// on its own domains all the same.
	DomainNames bool
}

// Entitlement is the resolved answer: the plan as this org holds it, with any
// negotiated overrides applied. Nothing downstream recombines a plan with patches.
type Entitlement struct {
	Slug        string
	DisplayName string
	Status      Status

	// IncludedEvents is the free allowance: events below it are never billed, and past
	// it an org with no subscription sees a banner. nil means NONE: billing switched
	// off, or a subscription resolving to a plan the catalog no longer knows. Never
	// render it as zero.
	IncludedEvents *int64
	// How long this org's event history is kept (docs/architecture/data-retention.md).
	// nil means NO BOUND: no override, and billing off with no PUG_RETENTION_DAYS or
	// an unknown plan. Never render it as zero.
	RetentionDays *int64
	// RecordingsLimit is how many session replay recordings the org may make per
	// usage period, across its projects: its own number while its terms apply, else
	// FreeRecordings. nil is no number, which with billing on means the org can't
	// record at all (RecordingsAllowed). Always nil with billing off.
	RecordingsLimit *int64
	// RecordingsDays is how long the org's recordings are kept: its own length while
	// its terms apply, else DefaultRecordingsDays.
	RecordingsDays int64
	// DomainNames is whether the org may add names on its own domains: with billing on
	// only with a live subscription or an operator's yes. The names it has stay either way.
	DomainNames bool
	// TierUpTo is the tier layout this org's usage is split by. nil when nothing
	// splits it: billing off, free (nothing bills it), or an unknown plan. Empty is a
	// plan of one unbounded tier.
	TierUpTo []int64
	// TierPlanSlug is the catalog plan TierUpTo comes from: a subscriber's own plan,
	// or a deal's base plan. Empty exactly when TierUpTo is nil. What a record of the
	// split keeps, since TiersFor answers it and "custom" names no layout.
	TierPlanSlug string

	ContractEndsAt time.Time
	PeriodStart    time.Time
	PeriodEnd      time.Time

	BillingEnabled bool

	// The live provider subscription, if any; an empty SubStatus means none. These
	// describe the MONEY: SubPeriodStart and SubPeriodEnd bound the period the
	// provider bills, not PeriodStart and PeriodEnd. ProviderSubID names the
	// subscription the rest describe, which a caller that read it separately checks
	// it is still talking about.
	SubStatus          billing.SubStatus
	SubPeriodStart     time.Time
	SubPeriodEnd       time.Time
	ProviderCustomerID string
	ProviderSubID      string
	// When the provider's grace window for the failed card ends: the banner's
	// "update your card by". Set only beside past_due, and can be past until the
	// window's end lands; zero with no window open.
	SubGracePeriodEndsAt time.Time
}

// Resolve is the whole rule set, as a pure function. sub is separate from Record
// because their writers differ.
func Resolve(orgCreateTime time.Time, rec Record, sub *Subscription, now time.Time, cfg billing.Config) Entitlement {
	// An absent row means every field is meaningless, not just the plan: without
	// this, a caller that forgot Present would still have its anchor day honoured.
	if !rec.Present {
		rec = Record{}
	}
	// Only a live subscription supplies anything. A cancelled row is kept ("when
	// did this lapse" is a question support asks), but it is not consulted here.
	if sub != nil && !sub.Status.Live() {
		sub = nil
	}

	// Resolved through the same helper the meter uses, so the window shown and the
	// window summed are the same one. Independent of every branch below: a plan
	// changes what an org may send, never when its month turns over.
	start, end := coreusage.PeriodFor(now, coreusage.AnchorDay(orgCreateTime, rec.AnchorDay))
	ent := Entitlement{PeriodStart: start, PeriodEnd: end, BillingEnabled: cfg.Enabled}

	// Off means a self-hosted install, which has no allowance at all: the switch fails
	// OPEN on the number, so no banner can fire even if a client forgets to check the
	// flag. Safe precisely because the number enforces nothing.
	if !cfg.Enabled {
		ent.Slug, ent.DisplayName, ent.Status = SlugFree, FreeDisplayName, StatusFree
		ent.DomainNames = true
		ent.RetentionDays = retentionDays(rec, nil, cfg)
		// No deal can be live here, so only --until ends the org's own length.
		ent.RecordingsDays = DefaultRecordingsDays
		if !contractLapsed(rec, now) {
			ent.RecordingsDays = recordingsDays(rec.RecordingsDaysOverride)
		}
		return ent
	}
	if sub != nil {
		ent.SubStatus = sub.Status
		ent.SubPeriodStart = sub.CurrentPeriodStart
		ent.SubPeriodEnd = sub.CurrentPeriodEnd
		ent.ProviderCustomerID = sub.ProviderCustomerID
		ent.ProviderSubID = sub.ProviderSubID
		// Only a failing card has a window to date. Beside any other status a stored
		// deadline is stale, and must not tell a paying customer to fix their card.
		if sub.Status == billing.SubStatusPastDue {
			ent.SubGracePeriodEndsAt = sub.GracePeriodEndsAt
		}
	}
	resolved := resolvePlan(&ent, rec, sub)
	// Stays once past, where it answers "when did this lapse" rather than "when will
	// it".
	ent.ContractEndsAt = rec.ContractEndsAt
	var own Record
	if termsApply(rec, sub, now) {
		own = rec
	}
	if resolved {
		applyOverrides(&ent, own)
	}
	ent.RetentionDays = retentionDays(rec, ent.RetentionDays, cfg)
	// Not under resolved: no plan has a part in these. Any live subscription brings names,
	// also one to a plan that the catalog no longer knows.
	ent.RecordingsLimit = recordingsLimit(own.RecordingsLimitOverride, FreeRecordings)
	ent.RecordingsDays = recordingsDays(own.RecordingsDaysOverride)
	ent.DomainNames = sub != nil || own.DomainNames
	return ent
}

// recordingsLimit is the org's own number, or free, what every org gets.
func recordingsLimit(own, free int64) *int64 {
	switch {
	case own > 0:
		return i64(own)
	case free > 0:
		return i64(free)
	}
	return nil
}

func recordingsDays(own int64) int64 { return max(own, DefaultRecordingsDays) }

// RecordingsAllowed is whether an org may record sessions at all. Where billing is
// off (self-hosted) every org may; where it's on, only an org with a number.
func RecordingsAllowed(ent Entitlement) bool {
	return !ent.BillingEnabled || ent.RecordingsLimit != nil
}

// retentionDays is the first set of: the org's override, ungated by deal, contract
// or switch; the resolved plan's with billing on; PUG_RETENTION_DAYS with it off.
func retentionDays(rec Record, planDays *int64, cfg billing.Config) *int64 {
	switch {
	case rec.RetentionDaysOverride > 0:
		return i64(rec.RetentionDaysOverride)
	case cfg.Enabled:
		return planDays
	case cfg.RetentionDays > 0:
		return i64(cfg.RetentionDays)
	}
	return nil
}

// resolvePlan fills in the plan: a live subscription's, or the current plan's
// allowance on free. The row never supplies a plan on its own: without a
// subscription nothing bills, so a comp is an override on free, not a grant.
// False is a plan the catalog does not know, which has nothing to patch.
func resolvePlan(ent *Entitlement, rec Record, sub *Subscription) bool {
	switch {
	case sub == nil:
		fromPlan(ent, SlugFree, FreeDisplayName, CurrentPlan(), StatusFree)
		// Nothing bills a free org, so nothing splits its usage.
		ent.TierUpTo, ent.TierPlanSlug = nil, ""
		ent.RetentionDays = i64(freeRetentionDays)
		return true
	case sub.PlanSlug == SlugCustom:
		// A deal is priced by its own product over the plan pinned on its row, which a
		// reprice never moves; the row supplies whatever it negotiated on top.
		if p, ok := PlanBySlug(rec.BasePlanSlug); ok {
			fromPlan(ent, SlugCustom, CustomDisplayName, p, StatusActive)
			return true
		}
		ent.Slug, ent.DisplayName, ent.Status = SlugCustom, CustomDisplayName, StatusActive
		return false
	default:
		if p, ok := PlanBySlug(sub.PlanSlug); ok {
			fromPlan(ent, p.Slug, p.DisplayName, p, StatusActive)
			return true
		}
		// The catalog dropped a slug a paying org still holds. Keep its name with no
		// allowance and no tiers: no banner can fire, and the billing meter is to
		// report the org rather than guess a split. GetEntitlement logs it.
		ent.Slug, ent.DisplayName, ent.Status = sub.PlanSlug, sub.PlanSlug, StatusActive
		return false
	}
}

func fromPlan(ent *Entitlement, slug, name string, p Plan, status Status) {
	ent.Slug, ent.DisplayName, ent.Status = slug, name, status
	ent.IncludedEvents, ent.RetentionDays = i64(p.FreeEvents), i64(p.RetentionDays)
	// Never nil for a plan: nil is "nothing splits it", and a plan with no bounds is
	// one unbounded tier.
	ent.TierUpTo, ent.TierPlanSlug = append([]int64{}, p.TierUpTo...), p.Slug
}

// contractLapsed reports a deal whose end date has passed; a zero date is
// open-ended. Consulted for free too, because a time-boxed comp is stored on free
// and nothing else would expire it.
func contractLapsed(rec Record, now time.Time) bool {
	return !rec.ContractEndsAt.IsZero() && !now.Before(rec.ContractEndsAt)
}

// ContractEndExclusive converts the last day a deal is meant to run (what an
// operator types) into the instant to store. The comparison above is half-open,
// so storing that day's midnight would lapse the terms at the start of it. The
// date is read in lastDay's own location, so a picker in any zone means the day
// it displayed. The boundary itself is UTC midnight, like every window in this
// subsystem; building it in lastDay's zone would store a different instant per
// operator.
func ContractEndExclusive(lastDay time.Time) time.Time {
	y, m, d := lastDay.Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
}

// termsApply reports whether the org holds what its row negotiated: the allowance,
// the name, the recordings' number and length, and the yes to names on its domains. The
// events' retention override is apart, and applies on its own.
func termsApply(rec Record, sub *Subscription, now time.Time) bool {
	liveDeal := sub != nil && sub.PlanSlug == SlugCustom
	switch {
	// A deal's terms are held only through its own subscription: staged and not yet
	// bought, or beside a different purchase, the org is not on the deal.
	case rec.PlanSlug == SlugCustom && !liveDeal:
		return false
	// The contract cannot expire the custom subscription it covers, or a live deal
	// would lose its allowance the day its agreed term passed. Others are a different
	// purchase, and a lapsed grant's numbers must not ride along on one.
	case contractLapsed(rec, now) && !liveDeal:
		return false
	}
	return true
}

// applyOverrides patches the negotiated allowance and name over the resolved plan,
// last, so the deal's numbers win over the catalog's. Each override is independent.
func applyOverrides(ent *Entitlement, rec Record) {
	if rec.IncludedEventsOverride > 0 {
		v := rec.IncludedEventsOverride
		ent.IncludedEvents = &v
	}
	if rec.DisplayNameOverride != "" {
		ent.DisplayName = rec.DisplayNameOverride
	}
}
