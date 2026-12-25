package entitlement_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
)

func TestRecordingsAllowed(t *testing.T) {
	limit := int64(1)
	if !entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: false}) {
		t.Fatalf("want true: entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: false})")
	}
	if entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: true}) {
		t.Fatalf("want false: entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: true})")
	}
	if !entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit}) {
		t.Fatalf("want true: entitlement.RecordingsAllowed(entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit})")
	}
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
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, err = f.svc.SetPlan(ctx, f.orgID, "op/INV-2", entitlement.Change{PlanSlug: entitlement.SlugFree})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ent.RecordingsLimit == nil {
		t.Fatal("RecordingsLimit is nil")
	}
	if got, want := *ent.RecordingsLimit, int64(20_000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !entitlement.RecordingsAllowed(ent) {
		t.Fatalf("want true: entitlement.RecordingsAllowed(ent)")
	}
}

func TestRecordingsLimitZeroClearsIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	limit, zero := int64(500), int64(0)

	_, err := f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, err = f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &zero})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ent.RecordingsLimit != nil {
		t.Fatalf("RecordingsLimit = %d, want nil", *ent.RecordingsLimit)
	}
	// billing is on in the fixture
	if entitlement.RecordingsAllowed(ent) {
		t.Fatalf("want false: entitlement.RecordingsAllowed(ent)")
	}
}

func TestClearRemovesRecordingsLimitAndRecordsHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	limit := int64(20_000)

	_, err := f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := f.svc.Clear(ctx, f.orgID, "op"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ent.RecordingsLimit != nil {
		t.Fatalf("RecordingsLimit = %d, want nil", *ent.RecordingsLimit)
	}

	history, err := f.svc.History(ctx, f.orgID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := len(history); got != 2 {
		t.Fatalf("len(history) = %d, want %d", got, 2)
	}
	// the clear, newest first
	if history[0].Record.Present {
		t.Fatalf("want false: history[0].Record.Present")
	}
	if got, want := history[1].Record.RecordingsLimitOverride, int64(20_000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestNegativeRecordingsLimitIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	negative := int64(-1)
	_, err := f.svc.SetPlan(t.Context(), f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &negative})
	if err := err; !errors.Is(err, entitlement.ErrRecordingsLimitNegative) {
		t.Fatalf("error = %v, want %v", err, entitlement.ErrRecordingsLimitNegative)
	}
}
