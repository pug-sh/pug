package billing

import (
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
)

// An org's own terms end with its deal, so show says which ones those are.
func TestReportSaysWhoseRecordingTermsApply(t *testing.T) {
	own, free := int64(20_000), int64(100)
	stored := entitlement.Record{Present: true, PlanSlug: "custom", RecordingsLimitOverride: own, RecordingsDaysOverride: 365}
	for _, tc := range []struct {
		name          string
		ent           entitlement.Entitlement
		number, keeps string
	}{
		{"its own", entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &own, RecordingsDays: 365},
			"20,000 per usage period  (its own)", "365 days  (1 year)  (its own)"},
		{"a deal not live", entitlement.Entitlement{BillingEnabled: true, RecordingsLimit: &free, RecordingsDays: 30},
			"100 per usage period  (what every org gets)", "30 days  (what every org gets)"},
		{"no free tier", entitlement.Entitlement{BillingEnabled: true, RecordingsDays: 30},
			"not enabled", "30 days  (what every org gets)"},
		{"billing off", entitlement.Entitlement{RecordingsDays: 365},
			"no org limit (billing off)", "365 days  (1 year)  (its own)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := render(t, tc.ent, stored, nil)
			if got := line(t, out, "RESOLVED", "recordings"); got != tc.number {
				t.Errorf("recordings = %q, want %q", got, tc.number)
			}
			if got := line(t, out, "RESOLVED", "recordings kept"); got != tc.keeps {
				t.Errorf("recordings kept = %q, want %q", got, tc.keeps)
			}
		})
	}
}

func TestSetAndShowRecordingTerms(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	cli, orgID := newBilling(t)
	limit, days := int64(20_000), int64(365)
	if err := cli.Set(t.Context(), &strings.Builder{}, orgID, actor,
		entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit, RecordingsDays: &days}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	var out strings.Builder
	if err := cli.Show(t.Context(), &out, orgID, true); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if got := line(t, out.String(), "RESOLVED", "recordings"); got != "20,000 per usage period  (its own)" {
		t.Errorf("resolved recordings = %q", got)
	}
	if got := line(t, out.String(), "STORED", "recordings limit"); got != "20,000" {
		t.Errorf("stored recordings limit = %q, want 20,000", got)
	}
	if got := line(t, out.String(), "STORED", "recordings days"); got != "365" {
		t.Errorf("stored recordings days = %q, want 365", got)
	}
	if !strings.Contains(out.String(), "recordings=20,000  recordings-kept=365d") {
		t.Errorf("the history is missing the recordings:\n%s", out.String())
	}
}

func TestClearSaysReplayTurnedOff(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	cli, orgID := newBilling(t)
	limit := int64(20_000)
	if err := cli.Set(t.Context(), &strings.Builder{}, orgID, actor,
		entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	var out strings.Builder
	if err := cli.Clear(t.Context(), &out, orgID, actor); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	// With a free tier the org can still record.
	if got, want := strings.Contains(out.String(), "replay turned off for this org"), entitlement.FreeRecordings == 0; got != want {
		t.Errorf("Clear says it turned replay off: %t, want %t:\n%s", got, want, out.String())
	}
}
