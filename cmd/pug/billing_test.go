package main

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func billingSetCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd, _, err := newBillingCmd().Find([]string{"set"})
	if err != nil {
		t.Fatalf("find set: %v", err)
	}
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return cmd
}

// The most expensive bug this CLI could have: a renewal that quietly reverts a
// customer's negotiated quota to the catalog number.
func TestBillingChangeOmittedFlagsKeepStoredValues(t *testing.T) {
	change, err := billingChange(billingSetCmd(t, "--plan", "custom"))
	if err != nil {
		t.Fatalf("billingChange: %v", err)
	}
	if change.PlanSlug != "custom" {
		t.Fatalf("plan = %q, want custom", change.PlanSlug)
	}
	if change.ContractEndsAt != nil {
		t.Fatalf("until = %v, want nil (keep stored)", *change.ContractEndsAt)
	}
	if change.IncludedEvents != nil {
		t.Fatalf("events = %v, want nil (keep stored)", *change.IncludedEvents)
	}
	if change.RetentionDays != nil {
		t.Fatalf("retention days = %v, want nil (keep stored)", *change.RetentionDays)
	}
	if change.RecordingsLimit != nil || change.RecordingsDays != nil {
		t.Fatalf("recordings = %v kept %v days, want nil for both (keep stored)", change.RecordingsLimit, change.RecordingsDays)
	}
	if change.DomainNames != nil {
		t.Fatalf("domain names = %t, want nil (keep stored)", *change.DomainNames)
	}
	if change.DisplayName != nil {
		t.Fatalf("name = %q, want nil (keep stored)", *change.DisplayName)
	}
	if change.AnchorDay != nil {
		t.Fatalf("anchor day = %v, want nil (keep stored)", *change.AnchorDay)
	}
	if change.Note != nil {
		t.Fatalf("note = %q, want nil (keep stored)", *change.Note)
	}
	if change.ProviderProductID != nil {
		t.Fatalf("provider product = %q, want nil (keep stored)", *change.ProviderProductID)
	}
}

func TestBillingChangeEmptyValuesClear(t *testing.T) {
	cmd := billingSetCmd(t, "--plan", "free", "--events", "0", "--retention-days", "0",
		"--recordings", "0", "--recordings-days", "0", "--domain-names=false", "--name", "", "--anchor-day", "0", "--until", "", "--note", "", "--provider-product", "")
	change, err := billingChange(cmd)
	if err != nil {
		t.Fatalf("billingChange: %v", err)
	}
	if change.IncludedEvents == nil || *change.IncludedEvents != 0 {
		t.Fatalf("events = %v, want a pointer to 0 (clear)", change.IncludedEvents)
	}
	if change.RetentionDays == nil || *change.RetentionDays != 0 {
		t.Fatalf("retention days = %v, want a pointer to 0 (clear)", change.RetentionDays)
	}
	if change.RecordingsLimit == nil || *change.RecordingsLimit != 0 {
		t.Fatalf("recordings = %v, want a pointer to 0 (clear)", change.RecordingsLimit)
	}
	if change.RecordingsDays == nil || *change.RecordingsDays != 0 {
		t.Fatalf("recordings days = %v, want a pointer to 0 (clear)", change.RecordingsDays)
	}
	if change.DomainNames == nil || *change.DomainNames {
		t.Fatalf("domain names = %v, want a pointer to false (clear)", change.DomainNames)
	}
	if change.DisplayName == nil || *change.DisplayName != "" {
		t.Fatalf("name = %v, want a pointer to \"\" (clear)", change.DisplayName)
	}
	if change.AnchorDay == nil || *change.AnchorDay != 0 {
		t.Fatalf("anchor day = %v, want a pointer to 0 (clear)", change.AnchorDay)
	}
	if change.ContractEndsAt == nil || !change.ContractEndsAt.IsZero() {
		t.Fatalf("contract end = %v, want a pointer to the zero time (clear)", change.ContractEndsAt)
	}
	if change.Note == nil || *change.Note != "" {
		t.Fatalf("note = %v, want a pointer to \"\" (clear)", change.Note)
	}
	if change.ProviderProductID == nil || *change.ProviderProductID != "" {
		t.Fatalf("provider product = %v, want a pointer to \"\" (clear)", change.ProviderProductID)
	}
}

// --name and --domain-names are apart, so that neither can be taken for the other.
func TestBillingChangeAllowsDomainNames(t *testing.T) {
	change, err := billingChange(billingSetCmd(t, "--plan", "free", "--domain-names"))
	if err != nil || change.DomainNames == nil || !*change.DomainNames || change.DisplayName != nil {
		t.Errorf("--domain-names: names %v, display name %v, %v; want a yes alone", change.DomainNames, change.DisplayName, err)
	}
}

// --until names the last day the deal runs; the resolver compares half-open, so
// the stored instant is the following midnight.
func TestBillingChangeUntilIsInclusive(t *testing.T) {
	change, err := billingChange(billingSetCmd(t, "--plan", "custom", "--until", "2026-12-31"))
	if err != nil {
		t.Fatalf("billingChange: %v", err)
	}
	want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if change.ContractEndsAt == nil || !change.ContractEndsAt.Equal(want) {
		t.Fatalf("contract end = %v, want %v", change.ContractEndsAt, want)
	}
}

func TestBillingChangeRejectsBadValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"negative events", []string{"--plan", "custom", "--events", "-1"}, "--events"},
		{"negative retention", []string{"--plan", "custom", "--retention-days", "-1"}, "--retention-days"},
		{"negative recordings", []string{"--plan", "custom", "--recordings", "-1"}, "--recordings"},
		{"recordings kept under 30 days", []string{"--plan", "custom", "--recordings-days", "29"}, "--recordings-days"},
		{"anchor day too high", []string{"--plan", "free", "--anchor-day", "32"}, "--anchor-day"},
		{"anchor day negative", []string{"--plan", "free", "--anchor-day", "-1"}, "--anchor-day"},
		{"until is not a date", []string{"--plan", "custom", "--until", "31/12/2026"}, "--until"},
		{"until carries a time", []string{"--plan", "custom", "--until", "2026-12-31T00:00:00Z"}, "--until"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := billingChange(billingSetCmd(t, tc.args...))
			if err == nil {
				t.Fatalf("expected an error for %v", tc.args)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to name %s", err, tc.want)
			}
		})
	}
}

// Every write is attributed, so none of them may run without an actor.
func TestBillingWritesRequireAnActor(t *testing.T) {
	for _, name := range []string{"set", "clear"} {
		cmd, _, err := newBillingCmd().Find([]string{name})
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		flag := cmd.Flags().Lookup("actor")
		if flag == nil {
			t.Fatalf("%s has no --actor flag", name)
		}
		if flag.Annotations[cobra.BashCompOneRequiredFlag] == nil {
			t.Fatalf("%s --actor is not required", name)
		}
	}
}
