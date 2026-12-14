package email_test

import (
	"context"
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
	html, text, err := r.MagicLink(context.Background(), "https://app.example/magic-link?token=abc")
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
	html, text, err := r.Invite(context.Background(), "Acme", "Alice", "https://app.example/magic-link?token=inv")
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

func TestRenderInviteWithoutInviter(t *testing.T) {
	r := newTestRenderer()
	html, _, err := r.Invite(context.Background(), "Acme", "", "https://app.example/magic-link?token=inv")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if !strings.Contains(html, "Acme") {
		t.Fatalf("invite html missing org")
	}
}

func TestRenderProviderTest(t *testing.T) {
	r := newTestRenderer()
	html, text, err := r.ProviderTest(context.Background())
	if err != nil {
		t.Fatalf("ProviderTest: %v", err)
	}
	if !strings.Contains(html, "configured correctly") {
		t.Fatalf("provider-test html missing confirmation copy: %s", html)
	}
	if !strings.Contains(text, "configured correctly") {
		t.Fatalf("provider-test text missing confirmation copy: %q", text)
	}
}

// TestRenderInviteEscapesHTMLInjection locks the feature's core safety
// contract: attacker-controlled org/inviter names must be HTML-escaped by
// templ, never emitted as live markup.
func TestRenderInviteEscapesHTMLInjection(t *testing.T) {
	r := newTestRenderer()
	const payload = `<script>alert(1)</script>`
	html, _, err := r.Invite(context.Background(), payload, payload, "https://app.example/x")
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
	_, mlText, err := r.MagicLink(context.Background(), "https://app.example/x")
	if err != nil {
		t.Fatalf("MagicLink: %v", err)
	}
	if !strings.Contains(mlText, "expires shortly") {
		t.Fatalf("magic-link plaintext missing expiry hint: %q", mlText)
	}
	_, invText, err := r.Invite(context.Background(), "Acme", "Alice", "https://app.example/x")
	if err != nil {
		t.Fatalf("Invite: %v", err)
	}
	if !strings.Contains(invText, "expires in 7 days") {
		t.Fatalf("invite plaintext missing expiry: %q", invText)
	}
}

// erasureRows are two requests, the second's times given in another zone than UTC.
func erasureRows() []coreemail.ErasureNoticeRow {
	at := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	ist := time.FixedZone("IST", 5*3600+1800)
	return []coreemail.ErasureNoticeRow{
		{RequestID: "d4v0n1r1request00001", ProjectName: "Web shop", RequestedAt: at, CompletedAt: at.Add(20 * time.Minute)},
		{RequestID: "d4v0n1r1request00002", ProjectName: "iOS app", RequestedAt: at.Add(time.Hour).In(ist), CompletedAt: at.Add(80 * time.Minute).In(ist)},
	}
}

func TestRenderErasureNotice(t *testing.T) {
	r := newTestRenderer()
	html, text, err := r.ErasureNotice(context.Background(), "Acme", erasureRows(), 3)
	if err != nil {
		t.Fatalf("ErasureNotice: %v", err)
	}
	for _, want := range []string{
		"Acme", "d4v0n1r1request00001", "d4v0n1r1request00002", "Web shop", "iOS app", "And 3 more.",
		// Both requests' times in UTC, to the minute.
		"2026-12-14 09:30", "2026-12-14 09:50", "2026-12-14 10:30", "2026-12-14 10:50",
		"These data erasure requests in Acme have finished. The person each one named has been erased from Pug.",
		"You get this because you're an admin of Acme. Each request id is the one Delete or DeleteDataSubject returned.",
	} {
		if !strings.Contains(html, strings.ReplaceAll(want, "'", "&#39;")) {
			t.Errorf("html is missing %q", want)
		}
		if !strings.Contains(text, want) {
			t.Errorf("text is missing %q", want)
		}
	}
	for _, want := range []string{"Erasure finished", "Requested (UTC)", "Completed (UTC)"} {
		if !strings.Contains(html, want) {
			t.Errorf("html is missing %q", want)
		}
	}
	if strings.Contains(html, "oklch(") {
		t.Errorf("oklch leaked into rendered html")
	}
}

func TestRenderErasureNoticeWithNoMore(t *testing.T) {
	r := newTestRenderer()
	html, text, err := r.ErasureNotice(context.Background(), "Acme", erasureRows()[:1], 0)
	if err != nil {
		t.Fatalf("ErasureNotice: %v", err)
	}
	if !strings.Contains(text, "d4v0n1r1request00001") {
		t.Fatalf("text is missing the request: %q", text)
	}
	if strings.Contains(html, "more.") || strings.Contains(text, "more.") {
		t.Errorf("a notice with no more requests says there are more")
	}
}

// The requests are a data table, so a screen reader must keep its rows and header cells. Only the
// layout's own tables are presentation.
func TestRenderErasureNoticeKeepsTheRequestTable(t *testing.T) {
	html, _, err := newTestRenderer().ErasureNotice(context.Background(), "Acme", erasureRows(), 0)
	if err != nil {
		t.Fatalf("ErasureNotice: %v", err)
	}
	before, _, ok := strings.Cut(html, "<th ")
	if !ok {
		t.Fatalf("html has no header cell: %s", html)
	}
	open := strings.LastIndex(before, "<table")
	if open < 0 {
		t.Fatalf("html has no table before its header cells: %s", html)
	}
	tag, _, _ := strings.Cut(before[open:], ">")
	if strings.Contains(tag, `role="presentation"`) {
		t.Errorf("the request table is %s>, want a data table", tag)
	}
}

// Org and project names are set by people, so templ must escape them.
func TestRenderErasureNoticeEscapesNames(t *testing.T) {
	r := newTestRenderer()
	const payload = `<script>alert(1)</script>`
	rows := erasureRows()
	rows[0].ProjectName = payload
	html, _, err := r.ErasureNotice(context.Background(), payload, rows, 0)
	if err != nil {
		t.Fatalf("ErasureNotice: %v", err)
	}
	if strings.Contains(html, payload) {
		t.Fatalf("raw script payload reached html output (XSS): %s", html)
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Fatalf("expected escaped payload in html, got: %s", html)
	}
}
