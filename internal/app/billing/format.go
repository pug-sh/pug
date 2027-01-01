package billing

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// none is what an absent value prints as. Never a zero: absent means no allowance
// and no bound on history, and "0 days of history" is the worst of all.
const none = "(none)"

func writeReport(out io.Writer, org dbread.Org, ent entitlement.Entitlement, rec entitlement.Record, subs []dbread.BillingSubscription, history []entitlement.HistoryEntry) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)

	row(w, "org", fmt.Sprintf("%s  %q", org.ID, org.DisplayName))
	row(w, "created", instant(org.CreateTime.Time))
	if ent.BillingEnabled {
		row(w, "billing", "enabled")
	} else {
		// Said in full because every field below it but retention is the disabled
		// answer, not this org's: with the switch off every org resolves free with no
		// allowance at all.
		row(w, "billing", "DISABLED (PUG_BILLING_ENABLED): every org resolves with no allowance")
	}

	section(w, "RESOLVED", "")
	row(w, "  plan", fmt.Sprintf("%s (%s)", ent.DisplayName, ent.Slug))
	row(w, "  status", string(ent.Status))
	row(w, "  included events", quota(ent.IncludedEvents))
	row(w, "  tiers", tiers(ent.IncludedEvents, ent.TierUpTo))
	row(w, "  retention", retention(ent.RetentionDays))
	row(w, "  recordings", recordings(ent, rec))
	row(w, "  recordings kept", recordingsKept(ent))
	row(w, "  domain names", yesOr(ent.DomainNames, "no"))
	row(w, "  usage period", fmt.Sprintf("%s → %s", instant(ent.PeriodStart), instant(ent.PeriodEnd)))
	row(w, "  contract ends", contractEnd(ent.ContractEndsAt))
	row(w, "  subscription", subscription(ent))

	if !rec.Present {
		section(w, "STORED", "(no row: free, unless a subscription says otherwise)")
	} else {
		section(w, "STORED", "")
		row(w, "  plan slug", rec.PlanSlug)
		row(w, "  included events", override(rec.IncludedEventsOverride))
		row(w, "  retention days", override(rec.RetentionDaysOverride))
		row(w, "  recordings limit", override(rec.RecordingsLimitOverride))
		row(w, "  recordings days", override(rec.RecordingsDaysOverride))
		row(w, "  domain names", yesOr(rec.DomainNames, none))
		row(w, "  display name", text(rec.DisplayNameOverride))
		row(w, "  anchor day", override(int64(rec.AnchorDay)))
		row(w, "  contract ends", contractEnd(rec.ContractEndsAt))
		row(w, "  provider product", text(rec.ProviderProductID))
		row(w, "  base plan", text(rec.BasePlanSlug))
		row(w, "  note", text(rec.Note))
	}

	if len(subs) == 0 {
		section(w, "SUBSCRIPTIONS", "(none stored)")
	} else {
		section(w, "SUBSCRIPTIONS", "")
		for _, sub := range subs {
			row(w, "  "+sub.Status, storedSubscription(sub))
		}
	}

	// nil is "--history was not asked for"; empty is "asked for, and nothing is
	// recorded", which has to say so rather than print no section at all.
	if history != nil {
		if len(history) == 0 {
			section(w, "HISTORY", "(no recorded changes)")
		} else {
			section(w, "HISTORY", "(newest first)")
			for _, h := range history {
				fmt.Fprintf(w, "  %s\t%s\t%s\n", instant(h.ChangedAt), h.Actor, historyLine(h))
			}
		}
	}

	return w.Flush()
}

func row(w io.Writer, label, value string) {
	fmt.Fprintf(w, "%s\t%s\n", label, value)
}

// section starts a block. It carries no tab, which keeps the header free of a
// tabwriter's padding and closes the preceding block so each aligns alone.
func section(w io.Writer, name, note string) {
	fmt.Fprintln(w)
	if note == "" {
		fmt.Fprintln(w, name)
		return
	}
	fmt.Fprintln(w, name+"  "+note)
}

// historyLine is one recorded snapshot on a single line, carrying only the fields
// that have a value, so a renewal reads as the two things that changed.
func historyLine(h entitlement.HistoryEntry) string {
	rec := h.Record
	if !rec.Present {
		return "cleared"
	}
	parts := []string{rec.PlanSlug}
	if rec.IncludedEventsOverride > 0 {
		parts = append(parts, "events="+comma(rec.IncludedEventsOverride))
	}
	if rec.RetentionDaysOverride > 0 {
		parts = append(parts, "retention="+comma(rec.RetentionDaysOverride)+"d")
	}
	if rec.RecordingsLimitOverride > 0 {
		parts = append(parts, "recordings="+comma(rec.RecordingsLimitOverride))
	}
	if rec.RecordingsDaysOverride > 0 {
		parts = append(parts, "recordings-kept="+comma(rec.RecordingsDaysOverride)+"d")
	}
	if rec.DomainNames {
		parts = append(parts, "domain-names")
	}
	if rec.DisplayNameOverride != "" {
		parts = append(parts, fmt.Sprintf("name=%q", rec.DisplayNameOverride))
	}
	if rec.AnchorDay > 0 {
		parts = append(parts, "anchor-day="+strconv.Itoa(rec.AnchorDay))
	}
	if !rec.ContractEndsAt.IsZero() {
		parts = append(parts, "until="+instant(rec.ContractEndsAt))
	}
	if rec.ProviderProductID != "" {
		parts = append(parts, "product="+rec.ProviderProductID)
	}
	if rec.BasePlanSlug != "" {
		parts = append(parts, "base="+rec.BasePlanSlug)
	}
	if !h.TrialEndsAt.IsZero() {
		parts = append(parts, "trial-ends="+instant(h.TrialEndsAt))
	}
	if rec.Note != "" {
		parts = append(parts, fmt.Sprintf("note=%q", rec.Note))
	}
	return strings.Join(parts, "  ")
}

func subscription(ent entitlement.Entitlement) string {
	if ent.SubStatus == "" {
		return none
	}
	out := string(ent.SubStatus)
	if !ent.SubPeriodEnd.IsZero() {
		out += "  bills next " + instant(ent.SubPeriodEnd)
	}
	if !ent.SubGracePeriodEndsAt.IsZero() {
		out += "  grace ends " + instant(ent.SubGracePeriodEndsAt)
	}
	if ent.ProviderCustomerID != "" {
		out += "  customer " + ent.ProviderCustomerID
	}
	return out
}

// storedSubscription is one row as stored. The provider's own status beside pug's
// tells a provider past_due from an on_hold, which pug maps alike.
func storedSubscription(sub dbread.BillingSubscription) string {
	out := fmt.Sprintf("%s  %s  %s  %s  ends %s  provider status %s",
		sub.PlanSlug, price(&sub.PriceCents, sub.Currency), sub.Provider,
		sub.ProviderSubID, instant(sub.CurrentPeriodEnd.Time), text(sub.ProviderStatus))
	if sub.GracePeriodEndsAt.Valid {
		out += "  grace ends " + instant(sub.GracePeriodEndsAt.Time)
	}
	return out
}

// contractEnd prints the stored instant with the last day it covers beside it. The
// resolver's comparison is half-open, so the stored value is --until's day plus one.
func contractEnd(t time.Time) string {
	if t.IsZero() {
		return none
	}
	return fmt.Sprintf("%s  (runs through %s)", instant(t), t.UTC().AddDate(0, 0, -1).Format(time.DateOnly))
}

func instant(t time.Time) string {
	if t.IsZero() {
		return none
	}
	return t.UTC().Format(time.RFC3339)
}

func text(v string) string {
	if v == "" {
		return none
	}
	return v
}

func yesOr(yes bool, otherwise string) string {
	if yes {
		return "yes"
	}
	return otherwise
}

// override renders a stored override column, where 0 is the absence of one.
func override(v int64) string {
	if v == 0 {
		return none
	}
	return comma(v)
}

// retention renders a day count with its years beside it when they divide
// evenly, since "2,555 days" is read as a typo more readily than as seven years.
func retention(v *int64) string {
	if v == nil {
		return none
	}
	out := comma(*v) + " days"
	if years := *v / entitlement.RetentionYearDays; years > 0 && *v%entitlement.RetentionYearDays == 0 {
		if years == 1 {
			return out + "  (1 year)"
		}
		return fmt.Sprintf("%s  (%d years)", out, years)
	}
	return out
}

// tiers renders how an org's usage is split: where its allowance ends and each
// tier's upper bound, by the meter's rule: a tier starts where the allowance ends,
// so one whose bound the allowance passes bills nothing and is not listed.
// Quantities only: the rates live on the provider's product.
func tiers(allowance *int64, upTo []int64) string {
	// No layout is nothing splitting the usage: free, which nothing bills, an unknown
	// plan, or billing off.
	if allowance == nil || upTo == nil {
		return none
	}
	parts := []string{comma(*allowance) + " free"}
	for _, bound := range upTo {
		if bound > *allowance {
			parts = append(parts, "≤ "+comma(bound))
		}
	}
	return strings.Join(append(parts, "beyond"), " · ")
}

func quota(v *int64) string {
	if v == nil {
		return none
	}
	return comma(*v)
}

// price renders minor units. Minor units are not always hundredths (JPY has
// none), so only the currency pug sells in gets a decimal point.
func price(cents *int64, currency string) string {
	if cents == nil {
		return none
	}
	if currency != corebilling.Currency {
		return fmt.Sprintf("%s %s (minor units)", comma(*cents), currency)
	}
	return fmt.Sprintf("$%s.%02d %s", comma(*cents/100), *cents%100, currency)
}

func comma(v int64) string {
	s := strconv.FormatInt(v, 10)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	return sign + b.String()
}

// recordings is how many session replay recordings the org may make. With billing
// off every org may record, bounded only by its projects' caps.
func recordings(ent entitlement.Entitlement, rec entitlement.Record) string {
	switch {
	case !ent.BillingEnabled:
		return "no org limit (billing off)"
	case ent.RecordingsLimit == nil:
		return "not enabled"
	}
	return comma(*ent.RecordingsLimit) + " per usage period  " + whose(*ent.RecordingsLimit == rec.RecordingsLimitOverride)
}

func recordingsKept(ent entitlement.Entitlement) string {
	return retention(&ent.RecordingsDays) + "  " + whose(ent.RecordingsDays > entitlement.DefaultRecordingsDays)
}

// whose tells an org's own term from the one it falls back to when that lapses.
func whose(own bool) string {
	if own {
		return "(its own)"
	}
	return "(what every org gets)"
}
