package recordings

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
)

// entitlementTTL is how long an org's entitlement is cached. `pug billing` writes
// Postgres only and can't clear a cache, so an operator's change reaches uploads
// within this long.
const entitlementTTL = time.Minute

type entitlementGetter interface {
	GetEntitlement(ctx context.Context, orgID string, now time.Time) (entitlement.Entitlement, error)
}

// Settings is a project's session replay settings, from its row.
type Settings struct {
	Enabled     bool
	Share       float64
	MinDuration time.Duration
	ProjectCap  int64
	MaskAllText bool
	Triggers    *commonv1.RecordingTriggers
}

// Decision is whether a project's sessions may record now, and what with.
type Decision struct {
	// Allowed: the project's switch is on and its org may record.
	Allowed bool
	// OrgAllowed: the org may record, whatever the project's switch says: always
	// with billing off, and with an operator's recordings limit with it on.
	OrgAllowed bool
	Settings   Settings
	// OrgLimit is the org's limit across its projects; nil for none (billing off).
	OrgLimit *int64
	// Period is the org's usage period, which caps and limits count over.
	Period Period
}

type cachedEntitlement struct {
	ent     entitlement.Entitlement
	fetched time.Time
}

// Eligibility decides whether a project's sessions may record. The project row
// comes with the request (SDK auth caches it); the org's entitlement is cached here.
type Eligibility struct {
	ents entitlementGetter
	now  func() time.Time

	mu    sync.Mutex
	cache map[string]cachedEntitlement
}

func NewEligibility(ents entitlementGetter, now func() time.Time) *Eligibility {
	return &Eligibility{ents: ents, now: now, cache: make(map[string]cachedEntitlement)}
}

// For decides for project p.
func (e *Eligibility) For(ctx context.Context, p dbread.Project) (Decision, error) {
	ent, err := e.entitlement(ctx, p.OrgID)
	if err != nil {
		return Decision{}, err
	}
	triggers, err := DecodeTriggers(p.RecordingTriggers)
	if err != nil {
		// Only EncodeTriggers writes the column, so this is a fault. Sessions still
		// record by share, without triggers, rather than not at all.
		slog.ErrorContext(ctx, "failed to decode a project's recording triggers", slogx.Error(err), slog.String("project_id", p.ID))
		telemetry.RecordError(ctx, err)
		triggers = &commonv1.RecordingTriggers{}
	}
	period, err := NewPeriod(ent.PeriodStart, ent.PeriodEnd)
	if err != nil {
		return Decision{}, err
	}
	orgAllowed := entitlement.RecordingsAllowed(ent)
	d := Decision{
		Allowed:    p.RecordingEnabled && orgAllowed,
		OrgAllowed: orgAllowed,
		Settings: Settings{
			Enabled:     p.RecordingEnabled,
			Share:       p.RecordingShare,
			MinDuration: time.Duration(p.RecordingMinDurationMs) * time.Millisecond,
			ProjectCap:  p.RecordingMonthlyCap,
			MaskAllText: p.RecordingMaskAllText,
			Triggers:    triggers,
		},
		Period: period,
	}
	if ent.BillingEnabled {
		d.OrgLimit = ent.RecordingsLimit
	}
	return d, nil
}

func (e *Eligibility) entitlement(ctx context.Context, orgID string) (entitlement.Entitlement, error) {
	now := e.now()
	e.mu.Lock()
	cached, ok := e.cache[orgID]
	e.mu.Unlock()
	if ok && now.Sub(cached.fetched) < entitlementTTL {
		return cached.ent, nil
	}
	ent, err := e.ents.GetEntitlement(ctx, orgID, now)
	if err != nil {
		return entitlement.Entitlement{}, fmt.Errorf("recordings: entitlement of org %s: %w", orgID, err)
	}
	e.mu.Lock()
	e.cache[orgID] = cachedEntitlement{ent: ent, fetched: now}
	e.mu.Unlock()
	return ent, nil
}
