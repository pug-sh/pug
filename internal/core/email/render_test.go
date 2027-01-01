package email_test

import (
	"context"
	"html"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/templates"
)

func newTestRenderer() *coreemail.Renderer {
	return coreemail.NewRenderer(coreemail.Brand{
		ProductName:  "Pug",
		LogoURL:      "https://cdn.example/logo.png",
		DashboardURL: "https://app.example",
	})
}

func TestRenderMagicLinkHTML(t *testing.T) {
	r := newTestRenderer()
	_, html, text, err := r.MagicLink(context.Background(), "", "https://app.example/magic-link?token=abc")
	if err != nil {
		t.Fatalf("MagicLink: %v", err)
	}
	// premailer must have inlined the button background (brand primary color).
	if !strings.Contains(html, "background-color:"+templates.ColorPrimary) {
		t.Fatalf("button background not inlined; html=%s", html)
	}
	// The action link must be present and intact.
	if !strings.Contains(html, "https://app.example/magic-link?token=abc") {
		t.Fatalf("magic link missing from html")
	}
	// No OKLCH may ever reach the client.
	if strings.Contains(html, "oklch(") {
		t.Fatalf("oklch leaked into rendered html")
	}
	// Logo + wordmark present.
	if !strings.Contains(html, "https://cdn.example/logo.png") || !strings.Contains(html, "Pug") {
		t.Fatalf("header logo/wordmark missing")
	}
	// Plaintext twin carries the link.
	if !strings.Contains(text, "https://app.example/magic-link?token=abc") {
		t.Fatalf("plaintext missing link: %q", text)
	}
}

func TestRenderInviteWithInviter(t *testing.T) {
	r := newTestRenderer()
	_, html, text, err := r.Invite(context.Background(), "", "Acme", coreemail.Inviter{Name: "Alice"}, "https://app.example/magic-link?token=inv")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if !strings.Contains(html, "Acme") || !strings.Contains(html, "Alice") {
		t.Fatalf("invite html missing org/inviter: %s", html)
	}
	if !strings.Contains(html, "https://app.example/magic-link?token=inv") {
		t.Fatalf("invite link missing")
	}
	if !strings.Contains(text, "Acme") || !strings.Contains(text, "https://app.example/magic-link?token=inv") {
		t.Fatalf("invite text missing org/link: %q", text)
	}
}

func TestRenderInviteNamesItsInviter(t *testing.T) {
	for _, tc := range []struct {
		org                    string
		inviter                coreemail.Inviter
		subject, preview, body string
	}{
		{
			"Acme", coreemail.Inviter{Name: "Alice", Email: "alice@example.com"},
			"Alice invited you to join Acme", "Alice (alice@example.com) invited you to join Acme", "Alice (alice@example.com) invited you to join Acme on Pug.",
		},
		{
			"Acme", coreemail.Inviter{Name: "Alice"},
			"Alice invited you to join Acme", "Alice invited you to join Acme", "Alice invited you to join Acme on Pug.",
		},
		{
			"Acme", coreemail.Inviter{Email: "alice@example.com"},
			"Invitation to join Acme", "alice@example.com invited you to join Acme", "alice@example.com invited you to join Acme on Pug.",
		},
		{
			"Acme", coreemail.Inviter{},
			"Invitation to join Acme", "You've been invited to join Acme on Pug", "You've been invited to join Acme on Pug.",
		},
		// A name that looks like a placeholder stays as it is.
		{
			"{inviter}", coreemail.Inviter{Name: "{sender}"},
			"{sender} invited you to join {inviter}", "{sender} invited you to join {inviter}", "{sender} invited you to join {inviter} on Pug.",
		},
	} {
		subject, body, text, err := newTestRenderer().Invite(t.Context(), "", tc.org, tc.inviter, "https://app.example/x")
		if err != nil {
			t.Fatalf("Invite: %v", err)
		}
		if subject != tc.subject {
			t.Errorf("subject = %q, want %q", subject, tc.subject)
		}
		body = html.UnescapeString(body)
		for _, want := range []string{
			"<title>" + tc.subject + "</title>",
			`opacity:0;">` + tc.preview + "</span>",
			">" + tc.body + " Accept the invitation to get started.</p>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("HTML body lacks %q: %s", want, body)
			}
		}
		if !strings.HasPrefix(text, tc.body+"\n\n") {
			t.Errorf("text body doesn't start with %q: %s", tc.body, text)
		}
	}
}

// TestRenderInviteEscapesHTMLInjection locks the feature's core safety
// contract: attacker-controlled org/inviter names must be HTML-escaped by
// templ, never emitted as live markup.
func TestRenderInviteEscapesHTMLInjection(t *testing.T) {
	r := newTestRenderer()
	const payload = `<script>alert(1)</script>`
	_, html, _, err := r.Invite(context.Background(), "", payload, coreemail.Inviter{Name: payload}, "https://app.example/x")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if strings.Contains(html, payload) {
		t.Fatalf("raw script payload reached html output (XSS): %s", html)
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Fatalf("expected escaped payload in html, got: %s", html)
	}
}

// TestPlaintextTwinsCarryExpiryFacts guards the hand-written plaintext twins
// against drifting away from the expiry facts their HTML counterparts state.
func TestPlaintextTwinsCarryExpiryFacts(t *testing.T) {
	r := newTestRenderer()
	_, _, mlText, err := r.MagicLink(context.Background(), "", "https://app.example/x")
	if err != nil {
		t.Fatalf("MagicLink: %v", err)
	}
	if !strings.Contains(mlText, "expires shortly") {
		t.Fatalf("magic-link plaintext missing expiry hint: %q", mlText)
	}
	_, _, invText, err := r.Invite(context.Background(), "", "Acme", coreemail.Inviter{Name: "Alice"}, "https://app.example/x")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if !strings.Contains(invText, "expires in 7 days") {
		t.Fatalf("invite plaintext missing expiry: %q", invText)
	}
}

func TestRenderTrafficGapChart(t *testing.T) {
	html, text, err := newTestRenderer().TrafficGap(t.Context(), gapAlert)
	if err != nil {
		t.Fatalf("TrafficGap: %v", err)
	}
	for _, want := range []string{"Visitors a day, last 14 days", ">usual<", ">60<", ">Mar 2<", ">last two days<"} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML body lacks %q: %s", want, html)
		}
	}
	// Seven of the twelve days before the gap were above the usual 60.
	for color, want := range map[string]int{templates.ColorChart: 12 + 7, templates.ColorFall: 2} {
		if got := strings.Count(html, "background-color:"+color); got != want {
			t.Errorf("%d columns in %s, want %d: %s", got, color, want, html)
		}
	}
	if want := "\n\nVisitors a day, last 14 days: 58, 64, 71, 66, 49, 41, 60, 63, 69, 74, 67, 52, 3, 0\n\n"; !strings.Contains(text, want) {
		t.Errorf("text body lacks %q: %s", want, text)
	}
}

// A note from before pug kept its days has none to draw.
func TestRenderTrafficGapWithoutDays(t *testing.T) {
	a := gapAlert
	a.DailyVisitorCounts = nil
	html, text, err := newTestRenderer().TrafficGap(t.Context(), a)
	if err != nil {
		t.Fatalf("TrafficGap: %v", err)
	}
	for part, body := range map[string]string{"HTML": html, "text": text} {
		if strings.Contains(body, "Visitors a day") {
			t.Errorf("%s body has a chart: %s", part, body)
		}
	}
}

// The name links to the chart, since a mail app would link a bare domain to the site, and a stranger can choose the name.
func TestRenderTrafficGapRelease(t *testing.T) {
	const line = "Last new version: example.com, Sat, Mar 14, around 1:50 PM UTC"
	html, text, err := newTestRenderer().TrafficGap(t.Context(), gapAlert)
	if err != nil {
		t.Fatalf("TrafficGap: %v", err)
	}
	link := regexp.MustCompile(`Last new version: <a [^>]*href="https://app\.example/p/p1/overview"[^>]*>example\.com</a>, Sat, Mar 14, around 1:50 PM UTC`)
	if !link.MatchString(html) {
		t.Errorf("HTML body doesn't match %s: %s", link, html)
	}
	if want := "\n\nLast visitor: Sat, Mar 14, around 2:00 PM UTC\n\n" + line + "\n\n"; !strings.Contains(text, want) {
		t.Errorf("text body lacks %q: %s", want, text)
	}

	a := gapAlert
	a.ReleaseName, a.ReleaseTime = "", time.Time{}
	if html, text, err = newTestRenderer().TrafficGap(t.Context(), a); err != nil {
		t.Fatalf("TrafficGap: %v", err)
	}
	for part, body := range map[string]string{"HTML": html, "text": text} {
		if strings.Contains(body, "Last new version") {
			t.Errorf("%s body names a version when pug saw none: %s", part, body)
		}
	}
}

func TestRenderTrafficSourceChart(t *testing.T) {
	html, _, err := newTestRenderer().TrafficSource(t.Context(), sourceAlert)
	if err != nil {
		t.Fatalf("TrafficSource: %v", err)
	}
	for _, want := range []string{"Visitors every half hour", "everyone else", ">10:05 AM<", ">1:05 PM<", ">4:05 PM<"} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML body lacks %q: %s", want, html)
		}
	}
	// Five columns have visitors from the source and eleven have others, one has nobody, and the key has a mark of each color.
	for color, want := range map[string]int{templates.ColorChart: 5 + 1, templates.ColorOthers: 11 + 1 + 1} {
		if got := strings.Count(html, "background-color:"+color); got != want {
			t.Errorf("%d marks in %s, want %d: %s", got, color, want, html)
		}
	}
	// A line of one pixel parts the two in each of the five.
	if got := strings.Count(html, `height="1"`); got != 5 {
		t.Errorf("%d lines between a column's parts, want 5: %s", got, html)
	}
}

func TestRenderTrafficGapChecks(t *testing.T) {
	html, _, err := newTestRenderer().TrafficGap(t.Context(), gapAlert)
	if err != nil {
		t.Fatalf("TrafficGap: %v", err)
	}
	var items []string
	for _, m := range regexp.MustCompile(`(?s)<li[^>]*>\s*(.*?)\s*</li>`).FindAllStringSubmatch(html, -1) {
		items = append(items, m[1])
	}
	if !slices.Equal(items, templates.GapChecks) {
		t.Errorf("the list holds %q, want %q", items, templates.GapChecks)
	}
}

// A color written by hand in a template would miss the palette's next change.
func TestEmailsUseOnlyThePalette(t *testing.T) {
	palette := []string{
		templates.ColorPrimary, templates.ColorPrimaryForeground, templates.ColorHeading,
		templates.ColorForeground, templates.ColorMutedForeground, templates.ColorBackground,
		templates.ColorCard, templates.ColorBorder, templates.ColorMutedBackground,
		templates.ColorChart, templates.ColorOthers, templates.ColorFall, templates.ColorFallBackground,
	}
	hex := regexp.MustCompile(`#[0-9a-fA-F]{6}\b`)
	for name, html := range renderAll(t) {
		found := hex.FindAllString(html, -1)
		if len(found) == 0 {
			t.Errorf("%s has no colors", name)
		}
		slices.Sort(found)
		for _, c := range slices.Compact(found) {
			if !slices.Contains(palette, c) {
				t.Errorf("%s uses %s, which isn't in the palette", name, c)
			}
		}
	}
}

// premailer can't inline a media query, so it has to leave the rule in place.
func TestEmailsKeepThePhoneRule(t *testing.T) {
	for name, html := range renderAll(t) {
		if !regexp.MustCompile(`(?s)<style.*@media \(max-width:.*\.card \{.*!important.*</style>`).MatchString(html) {
			t.Errorf("%s has no rule for phones: %s", name, html)
		}
	}
}

// renderAll renders each email's HTML, by its name in `pug email preview`.
func renderAll(t *testing.T) map[string]string {
	t.Helper()
	r := newTestRenderer()
	_, magicLink, _, err := r.MagicLink(t.Context(), "", "https://app.example/x")
	if err != nil {
		t.Fatalf("MagicLink: %v", err)
	}
	_, invite, _, err := r.Invite(t.Context(), "", "Acme", coreemail.Inviter{Name: "Alice"}, "https://app.example/x")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	trafficGap, _, err := r.TrafficGap(t.Context(), gapAlert)
	if err != nil {
		t.Fatalf("TrafficGap: %v", err)
	}
	trafficSource, _, err := r.TrafficSource(t.Context(), sourceAlert)
	if err != nil {
		t.Fatalf("TrafficSource: %v", err)
	}
	week, _, err := r.WeekSummary(t.Context(), newWeek(goodWeek()))
	if err != nil {
		t.Fatalf("WeekSummary: %v", err)
	}
	fewer, _, err := r.WeekSummary(t.Context(), newWeek(fewerWeek()))
	if err != nil {
		t.Fatalf("WeekSummary: %v", err)
	}
	proxy, _, err := r.EndpointNews(t.Context(), coreemail.NewEndpointNews(stoppedBy("unreachable"), time.UTC, "https://app.example/x"))
	if err != nil {
		t.Fatalf("EndpointNews: %v", err)
	}
	return map[string]string{
		"magic_link": magicLink, "invite": invite, "traffic_gap": trafficGap, "traffic_source": trafficSource,
		"week_summary": week, "week_summary_fewer": fewer, "proxy_stopped": proxy,
	}
}

// sourceAlert is an alert with every part an email can show.
var sourceAlert = coreemail.TrafficSourceAlert{
	ProjectName:         "Acme Web",
	Domain:              "news.ycombinator.com",
	VisitorCount:        27,
	Since:               time.Date(2026, time.December, 24, 14, 0, 0, 0, time.UTC),
	AsOf:                time.Date(2026, time.December, 24, 16, 5, 0, 0, time.UTC),
	DayCount:            1,
	LandingPath:         "/launch",
	LandingVisitorCount: 20,
	Goals:               []coreemail.GoalCount{{Name: "Sign up", VisitorCount: 3}, {Name: "Buy"}},
	Chart: coreemail.SourceChart{
		ColumnLength: 30 * time.Minute,
		Visitors:     []int64{0, 0, 0, 0, 0, 0, 0, 1, 5, 6, 8, 9},
		Others:       []int64{1, 2, 1, 2, 3, 0, 2, 2, 1, 2, 3, 2},
	},
	ChartURL:       "https://dashboard.example/p/p1/overview?gr=2&note=n1",
	UnsubscribeURL: "https://api.example/alerts/unsubscribe?token=tok",
}

// gapAlert is an alert with every part an email can show.
var gapAlert = coreemail.TrafficGapAlert{
	ProjectName:             "Acme Web",
	UsualDailyVisitorCount:  60,
	FirstWindowVisitorCount: 3,
	DailyVisitorCounts:      []int64{58, 64, 71, 66, 49, 41, 60, 63, 69, 74, 67, 52, 3, 0},
	FirstDay:                time.Date(2026, time.March, 2, 10, 0, 0, 0, time.UTC),
	LastVisitorTime:         time.Date(2026, time.March, 14, 14, 0, 0, 0, time.UTC),
	ReleaseName:             "example.com",
	ReleaseTime:             time.Date(2026, time.March, 14, 13, 50, 0, 0, time.UTC),
	ChartURL:                "https://app.example/p/p1/overview",
	UnsubscribeURL:          "https://api.example/alerts/unsubscribe?token=tok",
}
