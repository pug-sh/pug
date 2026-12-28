// Package eligibility decides who may record. It is apart from recordings because it reads the
// org's entitlement, and the packages that take events in import recordings, never billing.
package eligibility

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/recordings"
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

// uncappedProject bounds a project where nobody set a number, for it or its org.
const uncappedProject int64 = 5000

// Settings is a project's session replay settings, from its row.
type Settings struct {
	Share       float64
	MinDuration time.Duration
	// ProjectCap is how many sessions the project may record per usage period; nil
	// when only its org's limit holds it back.
	ProjectCap  *int64
	MaskAllText bool
	Triggers    *commonv1.RecordingTriggers
}

// Decision is whether a project's sessions may record now, and what with.
type Decision struct {
	// Allowed: the project's switch is on and its org may record.
	Allowed bool
	// OrgAllowed: the org may record, whatever the project's switch says: always
	// with billing off, and with a recordings limit with it on.
	OrgAllowed bool
	Settings   Settings
	// OrgLimit is the org's limit across its projects; nil for none (billing off).
	OrgLimit *int64
	// Period is the org's usage period, which caps and limits count over.
	Period recordings.Period
	// Bytes is what the project may upload today, for itself or with its org's others.
	Bytes recordings.ByteBudget
	// KeptDays is how long the org's recordings are kept.
	KeptDays int64
}

type cachedEntitlement struct {
	ent     entitlement.Entitlement
	fetched time.Time
}

// Checker decides whether a project's sessions may record. The project row
// comes with the request (SDK auth caches it); the org's entitlement is cached here.
type Checker struct {
	ents entitlementGetter
	now  func() time.Time

	mu    sync.Mutex
	cache map[string]cachedEntitlement
}

func New(ents entitlementGetter, now func() time.Time) *Checker {
	return &Checker{ents: ents, now: now, cache: make(map[string]cachedEntitlement)}
}

// For decides for project p.
func (c *Checker) For(ctx context.Context, p dbread.Project) (Decision, error) {
	ent, err := c.entitlement(ctx, p.OrgID)
	if err != nil {
		return Decision{}, err
	}
	triggers, err := recordings.DecodeTriggers(p.RecordingTriggers)
	if err != nil {
		// Only EncodeTriggers writes the column, so this is a fault. Sessions still
		// record by share, without triggers, rather than not at all.
		slog.ErrorContext(ctx, "failed to decode a project's recording triggers", slogx.Error(err), slog.String("project_id", p.ID))
		telemetry.RecordError(ctx, err)
		triggers = &commonv1.RecordingTriggers{}
	}
	period, err := recordings.NewPeriod(ent.PeriodStart, ent.PeriodEnd)
	if err != nil {
		return Decision{}, err
	}
	orgAllowed := entitlement.RecordingsAllowed(ent)
	limit := projectCap(p, ent.RecordingsLimit)
	return Decision{
		Allowed:    p.RecordingEnabled && orgAllowed,
		OrgAllowed: orgAllowed,
		Settings: Settings{
			Share:       p.RecordingShare,
			MinDuration: time.Duration(p.RecordingMinDurationMs) * time.Millisecond,
			ProjectCap:  limit,
			MaskAllText: p.RecordingMaskAllText,
			Triggers:    triggers,
		},
		OrgLimit: ent.RecordingsLimit,
		Period:   period,
		Bytes:    byteBudget(p, limit, ent.RecordingsLimit),
		KeptDays: ent.RecordingsDays,
	}, nil
}

// projectCap is the cap an admin set. Without one the org's limit decides alone, and
// where the org has none either (billing off), uncappedProject does.
func projectCap(p dbread.Project, orgLimit *int64) *int64 {
	switch {
	case p.RecordingCapped:
		return new(p.RecordingMonthlyCap)
	case orgLimit != nil:
		return nil
	}
	return new(uncappedProject)
}

// byteBudget is the org's where it has a limit, which its projects then share, or
// else each project could store as much as the whole org may.
func byteBudget(p dbread.Project, projectCap, orgLimit *int64) recordings.ByteBudget {
	if orgLimit != nil {
		return recordings.OrgByteBudget(p.OrgID, *orgLimit)
	}
	return recordings.ProjectByteBudget(p.ID, *projectCap)
}

func (c *Checker) entitlement(ctx context.Context, orgID string) (entitlement.Entitlement, error) {
	now := c.now()
	c.mu.Lock()
	cached, ok := c.cache[orgID]
	c.mu.Unlock()
	if ok && now.Sub(cached.fetched) < entitlementTTL && now.Before(cached.ent.PeriodEnd) {
		return cached.ent, nil
	}
	ent, err := c.ents.GetEntitlement(ctx, orgID, now)
	if err != nil {
		return entitlement.Entitlement{}, fmt.Errorf("recordings: entitlement of org %s: %w", orgID, err)
	}
	c.mu.Lock()
	c.cache[orgID] = cachedEntitlement{ent: ent, fetched: now}
	c.mu.Unlock()
	return ent, nil
}
