package eligibility_test

import (
	"context"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/core/recordings/eligibility"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// fakeEntitlements answers GetEntitlement from a value a test changes, and counts
// how often it was asked.
type fakeEntitlements struct {
	mu    sync.Mutex
	ent   entitlement.Entitlement
	calls int
}

func (f *fakeEntitlements) set(ent entitlement.Entitlement) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ent = ent
}

func (f *fakeEntitlements) GetEntitlement(context.Context, string, time.Time) (entitlement.Entitlement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	ent := f.ent
	if ent.PeriodStart.IsZero() {
		// The resolver always sets a period, whatever billing says.
		ent.PeriodStart = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		ent.PeriodEnd = ent.PeriodStart.AddDate(0, 1, 0)
	}
	return ent, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func recordingProject(enabled bool) dbread.Project {
	return dbread.Project{
		ID:                     "proj1",
		OrgID:                  "org1",
		RecordingEnabled:       enabled,
		RecordingShare:         0.25,
		RecordingMinDurationMs: 10000,
		RecordingMonthlyCap:    5000,
		RecordingTriggers:      []byte(`{"rage_clicks":true,"dead_clicks":false,"event_names":[]}`),
	}
}

func TestEligibilityAllowsOnlyAnEnabledProjectInAnOrgThatMayRecord(t *testing.T) {
	limit := int64(10)
	for name, tc := range map[string]struct {
		project dbread.Project
		ent     entitlement.Entitlement
		allowed bool
	}{
		"billing off, project on":          {recordingProject(true), entitlement.Entitlement{}, true},
		"billing off, project off":         {recordingProject(false), entitlement.Entitlement{}, false},
		"billing on, org enabled":          {recordingProject(true), entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit}, true},
		"billing on, org not enabled":      {recordingProject(true), entitlement.Entitlement{BillingEnabled: true}, false},
		"billing on, enabled, project off": {recordingProject(false), entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ents := &fakeEntitlements{ent: tc.ent}
			c := &clock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
			got, err := eligibility.New(ents, c.Now).For(context.Background(), tc.project)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got, want := got.Allowed, tc.allowed; !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}

// An admin's cap holds a project back, and its org's limit does. Where neither is set,
// one of pug's own does.
func TestEligibilityCapsAProjectAndItsBytes(t *testing.T) {
	uncapped, capped := recordingProject(true), recordingProject(true)
	capped.RecordingCapped, capped.RecordingMonthlyCap = true, 300
	billed := entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: new(int64(20_000))}
	for name, tc := range map[string]struct {
		project    dbread.Project
		ent        entitlement.Entitlement
		projectCap *int64
		bytes      recordings.ByteBudget
	}{
		"an org with a limit":                 {uncapped, billed, nil, recordings.OrgByteBudget("org1", 20_000)},
		"an org with a limit, project capped": {capped, billed, new(int64(300)), recordings.OrgByteBudget("org1", 20_000)},
		"billing off":                         {uncapped, entitlement.Entitlement{}, new(int64(5000)), recordings.ProjectByteBudget("proj1", 5000)},
		"billing off, project capped":         {capped, entitlement.Entitlement{}, new(int64(300)), recordings.ProjectByteBudget("proj1", 300)},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := eligibility.New(&fakeEntitlements{ent: tc.ent}, time.Now).For(context.Background(), tc.project)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got.Settings.ProjectCap, tc.projectCap) {
				t.Errorf("project cap = %v, want %v", got.Settings.ProjectCap, tc.projectCap)
			}
			if got.Bytes != tc.bytes {
				t.Errorf("byte budget = %+v, want %+v", got.Bytes, tc.bytes)
			}
		})
	}
}

func TestEligibilityCarriesTheSettingsAndTheOrgsTerms(t *testing.T) {
	limit := int64(20_000)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ents := &fakeEntitlements{ent: entitlement.Entitlement{
		BillingEnabled: true, RecordingsLimit: &limit, RecordingsDays: 365,
		PeriodStart: start, PeriodEnd: start.AddDate(0, 1, 0),
	}}
	c := &clock{t: start.Add(48 * time.Hour)}

	got, err := eligibility.New(ents, c.Now).For(context.Background(), recordingProject(true))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := float64(got.Settings.Share), float64(0.25); math.Abs(got-want) > 1e-9 {
		t.Fatalf("got %v, want %v within 1e-9", got, want)
	}
	if got, want := got.Settings.MinDuration, 10*time.Second; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !got.Settings.Triggers.GetRageClicked() {
		t.Fatalf("want true: got.Settings.Triggers.GetRageClicked()")
	}
	if got, want := *got.OrgLimit, int64(20_000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got.KeptDays != 365 {
		t.Fatalf("kept for %d days, want 365", got.KeptDays)
	}
	if got, want := got.Period.Start(), start; !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestEligibilityCachesTheEntitlementForAMinute(t *testing.T) {
	limit := int64(10)
	ents := &fakeEntitlements{ent: entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &limit}}
	c := &clock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	e := eligibility.New(ents, c.Now)
	ctx := context.Background()

	got, err := e.For(ctx, recordingProject(true))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.Allowed {
		t.Fatalf("want true: got.Allowed")
	}

	ents.set(entitlement.Entitlement{BillingEnabled: true}) // an operator ran `pug billing clear`
	c.advance(59 * time.Second)
	got, err = e.For(ctx, recordingProject(true))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// still cached
	if !got.Allowed {
		t.Fatalf("want true: got.Allowed")
	}

	c.advance(2 * time.Second)
	got, err = e.For(ctx, recordingProject(true))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Allowed {
		t.Fatalf("want false: got.Allowed")
	}
	if got, want := ents.calls, 2; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// A cached entitlement isn't used once its period is over, so no session counts
// toward the old one or is refused by its spent cap.
func TestEligibilityReadsTheEntitlementAgainWhenItsPeriodEnds(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	ents := &fakeEntitlements{ent: entitlement.Entitlement{PeriodStart: start, PeriodEnd: end}}
	c := &clock{t: end.Add(-20 * time.Second)}
	e := eligibility.New(ents, c.Now)
	ctx := context.Background()
	if _, err := e.For(ctx, recordingProject(true)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ents.set(entitlement.Entitlement{PeriodStart: end, PeriodEnd: end.AddDate(0, 1, 0)})
	c.advance(20 * time.Second)
	got, err := e.For(ctx, recordingProject(true))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got.Period.Start().Equal(end) {
		t.Fatalf("the period starts %v, want %v", got.Period.Start(), end)
	}
}
