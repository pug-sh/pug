package billing

import (
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
)

func TestShowReportsTheRecordingsLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	cli, orgID := newBilling(t)

	var before strings.Builder
	if err := cli.Show(t.Context(), &before, orgID, false); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if !strings.Contains(before.String(), "not enabled") {
		t.Errorf("an org with no limit must read as not enabled while billing is on:\n%s", before.String())
	}

	limit := int64(20_000)
	if err := cli.Set(t.Context(), &strings.Builder{}, orgID, actor,
		entitlement.Change{PlanSlug: entitlement.SlugFree, RecordingsLimit: &limit}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	var after strings.Builder
	if err := cli.Show(t.Context(), &after, orgID, true); err != nil {
		t.Fatalf("Show: %v", err)
	}
	for _, want := range []string{"20,000 per usage period", "recordings limit", "recordings=20,000"} {
		if !strings.Contains(after.String(), want) {
			t.Errorf("Show output is missing %q:\n%s", want, after.String())
		}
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
	if !strings.Contains(out.String(), "replay turned off for this org") {
		t.Errorf("Clear must say it turned replay off:\n%s", out.String())
	}
}
