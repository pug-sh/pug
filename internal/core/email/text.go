package email

import (
	"fmt"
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
		fmt.Fprintf(&sb, "Visitors a day, last %d days: ", len(days))
		for i, n := range days {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprint(&sb, n)
		}
		sb.WriteString("\n\n")
	}
	if last := a.LastVisitor(); last != "" {
		fmt.Fprintf(&sb, "Last visitor: %s\n\n", last)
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
	fmt.Fprintf(&sb, "You get alerts for %s. Unsubscribe:\n\n", a.ProjectName)
	sb.WriteString(a.UnsubscribeURL)
	sb.WriteString("\n")
	return sb.String()
}
