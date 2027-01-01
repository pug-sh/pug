package email

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pug-sh/pug/internal/core/email/templates"
)

// magicLinkText is the plaintext twin of the magic-link email. Keep the raw
// URL on its own line so clients linkify it.
func magicLinkText(t templates.Texts, link string) string {
	return strings.Join([]string{t.SignInHeading, t.SignInPlainBody, link, t.SignInPlainFooter}, "\n\n") + "\n"
}

// inviteText is the plaintext twin of the org-invite email. Must contain the
// org name and the raw link.
func inviteText(t templates.Texts, link string) string {
	return strings.Join([]string{t.InvitePlainBody, t.InvitePlainLink, link, t.InvitePlainFooter}, "\n\n") + "\n"
}

// trafficGapText is the plaintext twin of the traffic gap alert.
func trafficGapText(a TrafficGapAlert) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s\n\n%s\n\n", a.Headline(), a.Summary())
	if days := a.DailyVisitorCounts; len(days) > 0 {
		fmt.Fprintf(&sb, "Visitors a day, last %d days: %s\n\n", len(days), countList(days))
	}
	if last := a.LastVisitor(); last != "" {
		fmt.Fprintf(&sb, "Last visitor: %s\n\n", last)
	}
	if a.ReleaseName != "" {
		fmt.Fprintf(&sb, "Last new version: %s%s\n\n", a.ReleaseName, a.Released())
	}
	sb.WriteString("If you didn't expect this, look at what changed around then:\n\n")
	for _, check := range templates.GapChecks {
		fmt.Fprintf(&sb, "- %s\n", check)
	}
	sb.WriteString("\nIf a campaign or launch just ended, this is normal and there's nothing to do.\n\n")
	sb.WriteString("Open the chart:\n\n")
	sb.WriteString(a.ChartURL)
	sb.WriteString("\n\n")
	fmt.Fprintf(&sb, "Check your setup with the install guide:\n\n%s\n\n", templates.InstallGuideURL)
	fmt.Fprintf(&sb, "%s Unsubscribe:\n\n%s\n", a.Footer(), a.UnsubscribeURL)
	return sb.String()
}

// trafficSourceText is the plaintext twin of the traffic source alert.
func trafficSourceText(a TrafficSourceAlert) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s\n\n%s\n\n", a.Headline(), a.Lead())
	if c := a.Chart; len(c.Visitors) > 0 {
		start, _, end := a.ChartTimes()
		fmt.Fprintf(&sb, "%s, %s to %s:\n\n", c.Title(), start, end)
		fmt.Fprintf(&sb, "- %s: %s\n- everyone else: %s\n\n", a.Domain, countList(c.Visitors), countList(c.Others))
	}
	if rows := a.SoFar(); len(rows) > 0 {
		sb.WriteString("So far:\n\n")
		for _, r := range rows {
			name := r.Name
			if r.Path != "" {
				name += " " + r.Path
			}
			fmt.Fprintf(&sb, "- %s: %s\n", name, r.Number)
		}
		sb.WriteString("\n")
	}
	sb.WriteString("While it lasts:\n\n")
	for _, step := range templates.SourceSteps {
		fmt.Fprintf(&sb, "- %s\n", step)
	}
	fmt.Fprintf(&sb, "\nOpen the chart:\n\n%s\n\n", a.ChartURL)
	fmt.Fprintf(&sb, "%s Unsubscribe:\n\n%s\n", a.Footer(), a.UnsubscribeURL)
	return sb.String()
}

// countList writes a chart's counts in order, as 58, 1064, 71.
func countList(counts []int64) string {
	var sb strings.Builder
	for i, n := range counts {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprint(&sb, n)
	}
	return sb.String()
}

// weekSummaryText is the plaintext twin of the weekly email, with a line a row.
func weekSummaryText(a WeekSummary) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s\n\n%s\n\n", a.Headline, a.Lead)
	if len(a.Days) > 0 {
		fmt.Fprintf(&sb, "Visitors a day, Monday to Sunday: %s", countList(a.Days))
		if a.UsualDay > 0 {
			fmt.Fprintf(&sb, ". Usually %d.", a.UsualDay)
		}
		sb.WriteString("\n\n")
	}
	for _, part := range a.Parts {
		fmt.Fprintf(&sb, "%s:\n\n", part.Title)
		for _, r := range part.Rows {
			sb.WriteString("- ")
			switch {
			case part.Counts:
				fmt.Fprintf(&sb, "%s: %s", r.Name, r.Number)
				if r.Usual != "" {
					sb.WriteString(", usually " + r.Usual)
				}
			case r.Number != "":
				fmt.Fprintf(&sb, "%s, %s. %s", r.Name, r.Number, r.About)
			default: // a person may have ended the name of an incident with a period
				sb.WriteString(strings.TrimSuffix(r.Name, ".") + ". " + r.About)
			}
			sb.WriteString("\n")
		}
		if len(part.Steady) > 0 {
			fmt.Fprintf(&sb, "\n%s stayed about the same.\n", strings.Join(part.Steady, " and "))
		}
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "Open the chart:\n\n%s\n\n", a.ChartURL)
	fmt.Fprintf(&sb, "%s Unsubscribe:\n\n%s\n", a.Footer, a.UnsubscribeURL)
	return sb.String()
}

// endpointNewsText is the plaintext twin of the email about a proxy or a name.
func endpointNewsText(n EndpointNews) string {
	paragraphs := n.Paragraphs
	if n.Record != "" {
		paragraphs = slices.Insert(slices.Clone(paragraphs), 1, n.Record)
	}
	return strings.Join([]string{n.Headline(), strings.Join(paragraphs, "\n\n"), n.Button + ":", n.SettingsURL, n.Footer}, "\n\n") + "\n"
}
