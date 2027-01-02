package billing

import (
	"strings"
	"testing"

	"github.com/pug-sh/pug/internal/core/billing/entitlement"
)

func TestSetAndShowTheYesToDomainNames(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	cli, orgID := newBilling(t)
	show := func() string {
		t.Helper()
		var out strings.Builder
		if err := cli.Show(t.Context(), &out, orgID, true); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := line(t, show(), "RESOLVED", "domain names"); got != "no" {
		t.Errorf("without a subscription: %q, want no", got)
	}
	yes := true
	if err := cli.Set(t.Context(), &strings.Builder{}, orgID, actor, entitlement.Change{PlanSlug: entitlement.SlugFree, DomainNames: &yes}); err != nil {
		t.Fatal(err)
	}
	out := show()
	if resolved, stored := line(t, out, "RESOLVED", "domain names"), line(t, out, "STORED", "domain names"); resolved != "yes" || stored != "yes" {
		t.Errorf("after the yes: resolved %q, stored %q, want yes for both", resolved, stored)
	}
	if !strings.Contains(out, "free  domain-names") {
		t.Errorf("the history is missing the yes:\n%s", out)
	}
}

// Who pays needs no yes, so the two lines can differ.
func TestReportTellsAPaidRightToNamesFromAYes(t *testing.T) {
	out := render(t, entitlement.Entitlement{BillingEnabled: true, DomainNames: true}, entitlement.Record{Present: true, PlanSlug: entitlement.SlugFree}, nil)
	if resolved, stored := line(t, out, "RESOLVED", "domain names"), line(t, out, "STORED", "domain names"); resolved != "yes" || stored != none {
		t.Errorf("resolved %q, stored %q, want yes and %s", resolved, stored, none)
	}
}
