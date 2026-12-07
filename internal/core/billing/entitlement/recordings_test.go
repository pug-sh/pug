package entitlement_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
)

func TestRecordingsAllowed(t *testing.T) {
	limit := int64(1)
	require.True(t, entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: false}))
	require.False(t, entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: true}))
	require.True(t, entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit}))
}

// A deal ending on free drops the overrides its contract gated, but the recordings
// limit is an operator's call on its own, like the retention override.
func TestRecordingsLimitStandsAloneOnFreeWithoutUntil(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	limit := int64(20_000)
	product := "prod_acme"
	until := time.Now().AddDate(0, 2, 0)

	_, err := f.svc.SetPlan(ctx, f.orgID, "op/INV-1", entitlement.Change{
		PlanSlug:          entitlement.SlugCustom,
		ProviderProductID: &product,
		ContractEndsAt:    &until,
		RecordingsLimit:   &limit,
	})
	require.NoError(t, err)
	_, err = f.svc.SetPlan(ctx, f.orgID, "op/INV-2", entitlement.Change{PlanSlug: entitlement.SlugFree})
	require.NoError(t, err)

	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, ent.RecordingsLimit)
	require.Equal(t, int64(20_000), *ent.RecordingsLimit)
	require.True(t, entitlement.RecordingsAllowed(ent))
}

func TestRecordingsLimitZeroClearsIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	limit, zero := int64(500), int64(0)

	_, err := f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit})
	require.NoError(t, err)
	_, err = f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &zero})
	require.NoError(t, err)

	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	require.NoError(t, err)
	require.Nil(t, ent.RecordingsLimit)
	require.False(t, entitlement.RecordingsAllowed(ent)) // billing is on in the fixture
}

func TestClearRemovesRecordingsLimitAndRecordsHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	limit := int64(20_000)

	_, err := f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit})
	require.NoError(t, err)
	require.NoError(t, f.svc.Clear(ctx, f.orgID, "op"))

	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	require.NoError(t, err)
	require.Nil(t, ent.RecordingsLimit)

	history, err := f.svc.History(ctx, f.orgID)
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.False(t, history[0].Record.Present) // the clear, newest first
	require.Equal(t, int64(20_000), history[1].Record.RecordingsLimitOverride)
}

func TestNegativeRecordingsLimitIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	negative := int64(-1)
	_, err := f.svc.SetPlan(t.Context(), f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &negative})
	require.ErrorIs(t, err, entitlement.ErrRecordingsLimitNegative)
}
