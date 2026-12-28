package entitlement_test

import (
	"errors"
	"testing"
	"time"

	corebilling "github.com/pug-sh/pug/internal/core/billing"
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

// recordingsLimit reads no number as 0, which no org's number is.
func recordingsLimit(t *testing.T, ent entitlement.Entitlement) int64 {
	t.Helper()
	if ent.RecordingsLimit == nil {
		return 0
	}
	if *ent.RecordingsLimit == 0 {
		t.Fatal("the limit is 0 recordings, want none")
	}
	return *ent.RecordingsLimit
}

// An org's own number and length come with its deal or its gift, and go with it.
func TestResolveRecordings(t *testing.T) {
	gift := entitlement.Record{
		Present: true, PlanSlug: entitlement.SlugFree,
		RecordingsLimitOverride: 20_000, RecordingsDaysOverride: 365,
	}
	overGift := gift
	overGift.ContractEndsAt = later
	deal := gift
	deal.PlanSlug, deal.BasePlanSlug, deal.ProviderProductID = entitlement.SlugCustom, entitlement.SlugUsage, "prod_deal"
	overDeal := deal
	overDeal.ContractEndsAt = later
	oldDeal := deal
	oldDeal.BasePlanSlug = "usage-1999-01"

	const free, kept = int64(entitlement.FreeRecordings), int64(entitlement.DefaultRecordingsDays)
	for _, tc := range []struct {
		name        string
		rec         entitlement.Record
		sub         *entitlement.Subscription
		cfg         corebilling.Config
		limit, days int64
	}{
		{"no row", entitlement.Record{}, nil, billingOn, free, kept},
		{"no row, paying", entitlement.Record{}, liveSub(entitlement.SlugUsage), billingOn, free, kept},
		{"a deal", deal, liveSub(entitlement.SlugCustom), billingOn, 20_000, 365},
		{"a deal not bought yet", deal, nil, billingOn, free, kept},
		{"a deal beside another plan", deal, liveSub(entitlement.SlugUsage), billingOn, free, kept},
		{"a deal still paid for past its end", overDeal, liveSub(entitlement.SlugCustom), billingOn, 20_000, 365},
		{"a deal on a plan pug no longer has", oldDeal, liveSub(entitlement.SlugCustom), billingOn, 20_000, 365},
		{"a gift", gift, nil, billingOn, 20_000, 365},
		{"a gift to an org that pays", gift, liveSub(entitlement.SlugUsage), billingOn, 20_000, 365},
		{"a gift that ended", overGift, nil, billingOn, free, kept},
		{"billing off", gift, nil, billingOff, 0, 365},
		{"billing off, past its end", overGift, nil, billingOff, 0, kept},
		{"billing off, no row", entitlement.Record{}, nil, billingOff, 0, kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ent := entitlement.Resolve(created, tc.rec, tc.sub, later, tc.cfg)
			if got := recordingsLimit(t, ent); got != tc.limit || ent.RecordingsDays != tc.days {
				t.Errorf("%d recordings kept %d days, want %d kept %d", got, ent.RecordingsDays, tc.limit, tc.days)
			}
		})
	}
}

// What a later `pug billing set` that names neither term leaves of them.
func TestSetPlanKeepsRecordingTermsWhileTheDealOrGiftRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	limit, days, more, until := int64(20_000), int64(365), int64(500), time.Now().AddDate(0, 2, 0)
	product, none := "prod_acme", ""
	for _, step := range []struct {
		name        string
		change      entitlement.Change
		limit, days int64
	}{
		{"the deal", entitlement.Change{
			PlanSlug: entitlement.SlugCustom, ProviderProductID: &product, RecordingsLimit: &limit, RecordingsDays: &days,
		}, 20_000, 365},
		{"its renewal", entitlement.Change{PlanSlug: entitlement.SlugCustom}, 20_000, 365},
		{"free until a date", entitlement.Change{
			PlanSlug: entitlement.SlugFree, ProviderProductID: &none, ContractEndsAt: &until,
		}, 20_000, 365},
		{"free with a number of its own", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &more}, 500, 0},
		{"free", entitlement.Change{PlanSlug: entitlement.SlugFree}, 0, 0},
	} {
		rec, err := f.svc.SetPlan(t.Context(), f.orgID, "op", step.change)
		if err != nil {
			t.Fatalf("%s: SetPlan: %v", step.name, err)
		}
		if rec.RecordingsLimitOverride != step.limit || rec.RecordingsDaysOverride != step.days {
			t.Errorf("%s: %d recordings kept %d days, want %d kept %d", step.name,
				rec.RecordingsLimitOverride, rec.RecordingsDaysOverride, step.limit, step.days)
		}
	}
}

func TestZeroClearsRecordingTerms(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	limit, days, zero, until := int64(500), int64(90), int64(0), time.Now().AddDate(0, 2, 0)
	for _, change := range []entitlement.Change{
		{PlanSlug: entitlement.SlugFree, ContractEndsAt: &until, RecordingsLimit: &limit, RecordingsDays: &days},
		{PlanSlug: entitlement.SlugFree, ContractEndsAt: &until, RecordingsLimit: &zero, RecordingsDays: &zero},
	} {
		if _, err := f.svc.SetPlan(t.Context(), f.orgID, "op", change); err != nil {
			t.Fatalf("SetPlan: %v", err)
		}
	}

	rec, err := f.svc.StoredRecord(t.Context(), f.orgID)
	if err != nil {
		t.Fatalf("StoredRecord: %v", err)
	}
	if rec.RecordingsLimitOverride != 0 || rec.RecordingsDaysOverride != 0 {
		t.Errorf("stored %d recordings kept %d days, want neither", rec.RecordingsLimitOverride, rec.RecordingsDaysOverride)
	}
}

func TestClearRemovesRecordingTermsAndRecordsHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	ctx := t.Context()
	limit, days := int64(20_000), int64(365)

	_, err := f.svc.SetPlan(ctx, f.orgID, "op", entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit, RecordingsDays: &days})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ent, err := f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := recordingsLimit(t, ent); got != limit || ent.RecordingsDays != days {
		t.Fatalf("%d recordings kept %d days, want %d kept %d", got, ent.RecordingsDays, limit, days)
	}
	if err := f.svc.Clear(ctx, f.orgID, "op"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ent, err = f.svc.GetEntitlement(ctx, f.orgID, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := recordingsLimit(t, ent); got != entitlement.FreeRecordings || ent.RecordingsDays != entitlement.DefaultRecordingsDays {
		t.Fatalf("after the clear: %d recordings kept %d days, want what every org gets", got, ent.RecordingsDays)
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
	if rec := history[1].Record; rec.RecordingsLimitOverride != limit || rec.RecordingsDaysOverride != days {
		t.Fatalf("history has %d recordings kept %d days, want %d kept %d", rec.RecordingsLimitOverride, rec.RecordingsDaysOverride, limit, days)
	}
}

func TestSetPlanRefusesBadRecordingTerms(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	f := newFixture(t)
	negative, short := int64(-1), int64(entitlement.DefaultRecordingsDays-1)
	for _, tc := range []struct {
		name   string
		change entitlement.Change
		want   error
	}{
		{"a negative number", entitlement.Change{RecordingsLimit: &negative}, entitlement.ErrRecordingsLimitNegative},
		{"a negative length", entitlement.Change{RecordingsDays: &negative}, entitlement.ErrRecordingsDaysShort},
		{"a length under the least", entitlement.Change{RecordingsDays: &short}, entitlement.ErrRecordingsDaysShort},
	} {
		tc.change.PlanSlug = entitlement.SlugFree
		if _, err := f.svc.SetPlan(t.Context(), f.orgID, "op", tc.change); !errors.Is(err, tc.want) {
			t.Errorf("%s: error = %v, want %v", tc.name, err, tc.want)
		}
	}
}
