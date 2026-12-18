package bursts

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// maxTextRunes is the most characters a note's text holds, as the annotations
// table checks.
const maxTextRunes = 500

// noteText words a burst note: how many new visitors came over span, from which
// setup, how many of them with a referrer, and about how many pages each saw.
// Text past maxTextRunes is cut.
func noteText(d *annotationsv1.BurstDetails, span time.Duration) string {
	n := d.GetNewVisitorCount()
	var b strings.Builder
	fmt.Fprintf(&b, "Likely automated: %d new visitors in %s from one setup", n, spanText(span))
	if parts := setupParts(d); len(parts) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
	}
	fmt.Fprintf(&b, ", %s, about %s each", referrerText(d.GetReferredVisitorCount(), n), pagesText(d.GetPageViewCount(), n))
	if host := d.GetHostname(); host != "" {
		fmt.Fprintf(&b, ", on %s", host)
	}
	return cut(b.String(), maxTextRunes)
}

func spanText(span time.Duration) string {
	switch {
	case span < time.Minute:
		return "under a minute"
	case span < 90*time.Minute:
		return count(int64(math.Round(span.Minutes())), "minute")
	default:
		return count(int64(math.Round(span.Hours())), "hour")
	}
}

// setupParts are the OS, the browser with its major version, and the screen
// size, leaving out each one the visitors didn't report.
func setupParts(d *annotationsv1.BurstDetails) []string {
	var parts []string
	if osName := d.GetOs(); osName != "" {
		parts = append(parts, osName)
	}
	if browser := d.GetBrowser(); browser != "" {
		if major, _, _ := strings.Cut(d.GetBrowserVersion(), "."); major != "" {
			browser += " " + major
		}
		parts = append(parts, browser)
	}
	if screen := d.GetScreenSize(); screen != "" {
		parts = append(parts, screen)
	}
	return parts
}

func referrerText(referred, n int64) string {
	switch referred {
	case 0:
		return "none with a referrer"
	case n:
		return "all with a referrer"
	default:
		return fmt.Sprintf("%d with a referrer", referred)
	}
}

// pagesText is page views per new visitor, rounded, and at least one.
func pagesText(views, n int64) string {
	pages := int64(1)
	if n > 0 {
		pages = max(1, int64(math.Round(float64(views)/float64(n))))
	}
	return count(pages, "page")
}

func count(n int64, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

func cut(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}
