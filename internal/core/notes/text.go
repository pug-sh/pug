package notes

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

const (
	// maxDomainRunes is the most of a referrer domain a note's text names: a
	// longer one is cut there, though its details keep it whole.
	maxDomainRunes = 100
	// maxValueRunes is the most of a path or UTM value a note keeps.
	maxValueRunes = 100
	// maxTextRunes is the most characters an annotation's text holds, by
	// annotations.proto and its column's check.
	maxTextRunes = 500
	// minUsualVisitors is the fewest of a project's visitors over the 28 days
	// before a traffic source note whose next-step share the note compares with.
	minUsualVisitors = 30
	// underOnePercent is percent's word for a share too small for its digits.
	underOnePercent = "under 1%"
	// wilsonZ is the normal quantile of a two-sided 95% interval.
	wilsonZ = 1.96
)

// sourceText words a traffic source note: how many visitors the domain brought
// over span, on which of the project's days, and how many it usually brings,
// then what its visitors did, its top landing page and its campaign, when it
// has them. What they did comes first, since an app shows a note's first
// characters where it lists notes and the outcome is what a reader skims for.
// A sentence that would take the text past maxTextRunes is left out; the
// details still hold its value.
func sourceText(d *annotationsv1.TrafficSourceDetails, span coreannotations.Span, loc *time.Location) string {
	sep := " "
	if first, last := spanDays(span, loc); !first.Equal(last) {
		sep = ", "
	}
	text := fmt.Sprintf("%s from %s%s%s, %s.", visitorsText(d.GetVisitorCount()), cut(d.GetReferrerDomain(), maxDomainRunes),
		sep, dateRange(span, loc), usually(d.GetUsualDailyVisitors()))
	for _, sentence := range []string{
		outcomeSentence(d.GetOutcome()), pageSentence(d.GetLandingPage()), campaignSentence(d.GetCampaign()),
	} {
		if sentence != "" && utf8.RuneCountInString(text)+1+utf8.RuneCountInString(sentence) <= maxTextRunes {
			text += " " + sentence
		}
	}
	return text
}

// pageSentence names a landing page, or is "" for none.
func pageSentence(p *annotationsv1.TrafficSourcePage) string {
	if p.GetPath() == "" {
		return ""
	}
	return "Top landing page: " + p.GetPath() + "."
}

// campaignSentence names a campaign and, in parentheses, its source and
// medium, leaving out either that is empty; it is "" for none.
func campaignSentence(c *annotationsv1.TrafficSourceCampaign) string {
	if c.GetUtmCampaign() == "" {
		return ""
	}
	var from []string
	for _, v := range []string{c.GetUtmSource(), c.GetUtmMedium()} {
		if v != "" {
			from = append(from, v)
		}
	}
	if len(from) == 0 {
		return "Campaign: " + c.GetUtmCampaign() + "."
	}
	return "Campaign: " + c.GetUtmCampaign() + " (" + strings.Join(from, ", ") + ")."
}

// outcomeSentence words what a traffic source's visitors did after arriving:
// how many took a next step, against the share of the project's visitors that
// usually do. While some still have time to take one it says "so far", and
// compares the two shares only when those visitors can't change the answer. It
// compares with no share of fewer than minUsualVisitors. It is "" when nothing
// was counted, and when neither the note's visitors nor the project's usual ones
// took any.
func outcomeSentence(o *annotationsv1.TrafficSourceOutcome) string {
	n, k, pending := o.GetVisitorCount(), o.GetNextStepVisitorCount(), o.GetPendingVisitorCount()
	un, uk := o.GetUsualVisitorCount(), o.GetUsualNextStepVisitorCount()
	if n == 0 || (k == 0 && uk == 0) {
		return ""
	}
	took := "took a next step within a day"
	switch {
	case pending > 0 && k > 1:
		took = "have taken a next step so far"
	case pending > 0:
		took = "has taken a next step so far"
	}
	did := fmt.Sprintf("%d of them (%s) %s", k, percent(k, n), took)
	if k == 0 {
		did = "None of them " + took
	}
	comparison := usualComparison(o)
	switch {
	case comparison == annotationsv1.UsualComparison_USUAL_COMPARISON_TOO_FEW_VISITORS:
		return did + "."
	case uk == 0:
		return did + "; usually none do."
	}
	usual := percent(uk, un)
	if comparison == annotationsv1.UsualComparison_USUAL_COMPARISON_PENDING {
		return did + "; usually " + usual + " do within a day."
	}
	if usual == underOnePercent {
		usual = "share of " + usual
	}
	return did + ", " + against[comparison] + " usual " + usual + "."
}

// against joins a next-step share to the usual one, by how the two compare.
var against = map[annotationsv1.UsualComparison]string{
	annotationsv1.UsualComparison_USUAL_COMPARISON_WELL_UNDER:          "well under the",
	annotationsv1.UsualComparison_USUAL_COMPARISON_WELL_OVER:           "well over the",
	annotationsv1.UsualComparison_USUAL_COMPARISON_NO_CLEAR_DIFFERENCE: "against a",
}

// usualComparison is how the next-step share of o's visitors compares with the
// usual one, or unspecified when it has none. The note's text and its details both
// take it from here, so an app that words the note itself says the same.
func usualComparison(o *annotationsv1.TrafficSourceOutcome) annotationsv1.UsualComparison {
	n, k := o.GetVisitorCount(), o.GetNextStepVisitorCount()
	un, uk := o.GetUsualVisitorCount(), o.GetUsualNextStepVisitorCount()
	switch {
	case n == 0:
		return annotationsv1.UsualComparison_USUAL_COMPARISON_UNSPECIFIED
	case un < minUsualVisitors:
		return annotationsv1.UsualComparison_USUAL_COMPARISON_TOO_FEW_VISITORS
	}
	comparison := compareShares(k, n, uk, un)
	if comparison != compareShares(k+o.GetPendingVisitorCount(), n, uk, un) {
		return annotationsv1.UsualComparison_USUAL_COMPARISON_PENDING
	}
	return comparison
}

// compareShares is how the share k of n stands against the usual one, uk of un,
// for n and un > 0: well under it, well over it, or not clearly either. For a
// "well" the two shares' 95% Wilson intervals can't overlap, so few visitors claim
// no difference their counts can't show; one share must be at least 1.5 times the
// other, since many visitors show even a slight difference; and the two can't read
// the same once rounded.
func compareShares(k, n, uk, un int64) annotationsv1.UsualComparison {
	lo, hi := wilson(k, n)
	usualLo, usualHi := wilson(uk, un)
	switch {
	case percent(k, n) == percent(uk, un):
	case hi < usualLo && 3*k*un <= 2*uk*n:
		return annotationsv1.UsualComparison_USUAL_COMPARISON_WELL_UNDER
	case lo > usualHi && 2*k*un >= 3*uk*n:
		return annotationsv1.UsualComparison_USUAL_COMPARISON_WELL_OVER
	}
	return annotationsv1.UsualComparison_USUAL_COMPARISON_NO_CLEAR_DIFFERENCE
}

// percent phrases k of n, n > 0, as a whole percent rounded half up, or as
// underOnePercent for a share above zero that rounds to none.
func percent(k, n int64) string {
	p := 100 * float64(k) / float64(n)
	if k > 0 && p < 0.5 {
		return underOnePercent
	}
	return fmt.Sprintf("%d%%", int64(math.Round(p)))
}

// wilson returns the 95% Wilson score interval of the share k of n, n > 0.
func wilson(k, n int64) (lo, hi float64) {
	p, nf := float64(k)/float64(n), float64(n)
	z2 := wilsonZ * wilsonZ
	center := (p + z2/(2*nf)) / (1 + z2/nf)
	margin := wilsonZ * math.Sqrt(p*(1-p)/nf+z2/(4*nf*nf)) / (1 + z2/nf)
	return center - margin, center + margin
}

// cleanValue readies a path or UTM value, which a client sent, for a note: it
// replaces bytes that aren't UTF-8, which the details' encoding refuses, removes
// control characters (NUL among them, which Postgres refuses) and line and
// paragraph separators, and keeps the first maxValueRunes characters. A value
// holding "://" cleans to "", so the note leaves it out. The app draws a note's
// text as Markdown, where an address is a link and a line break can start a
// heading or a list, and anyone holding a project's public key can make up the
// 15 visitors a value needs. The rule fits that renderer, which links only
// http:// and https:// addresses. CommonMark and GFM also link //host,
// https:/host and www.host, so a note's text shown anywhere else, such as in
// MCP output or an email, must be escaped or shown as plain text.
func cleanValue(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, string(utf8.RuneError)))
	if strings.Contains(s, "://") {
		return ""
	}
	return cut(s, maxValueRunes)
}

func visitorsText(n int64) string {
	if n == 1 {
		return "1 visitor"
	}
	return fmt.Sprintf("%d visitors", n)
}

// usually phrases a usual day: "usually none", "usually under 1 a day",
// "usually about N a day" (half up).
func usually(perDay float64) string {
	switch n := math.Round(perDay); {
	case perDay <= 0:
		return "usually none"
	case n < 1:
		return "usually under 1 a day"
	default:
		return fmt.Sprintf("usually about %d a day", int64(n))
	}
}

// gapText words a traffic gap note, its dates in loc. While its span is two
// blocks at most, it gives the two quiet blocks; after that, the average of its
// days' visitors. Both give the usual day, and say what it most often means.
func gapText(d *annotationsv1.TrafficGapDetails, span coreannotations.Span, loc *time.Location) string {
	const stopped = " Tracking may have stopped."
	if span.End.Sub(span.Start) <= 2*blockLen {
		return fmt.Sprintf("Visitors fell to %d and %d in two days from %s, usually about %d a day.%s",
			d.GetFirstWindowVisitorCount(), d.GetSecondWindowVisitorCount(), localDate(loc, span.Start).Format("Jan 2"),
			d.GetUsualDailyVisitorCount(), stopped)
	}
	return fmt.Sprintf("Visitors far below usual from %s, %s, usually about %d.%s",
		dateRange(span, loc), perDay(d.GetVisitorCount(), d.GetAverageDailyVisitors()), d.GetUsualDailyVisitorCount(), stopped)
}

// perDay phrases the average day of a span with visitors in all: "no visitors",
// "under 1 a day", "about N a day" (half up).
func perDay(visitors int64, daily float64) string {
	switch {
	case visitors == 0:
		return "no visitors"
	case daily < 1:
		return "under 1 a day"
	default:
		return fmt.Sprintf("about %d a day", int64(math.Round(daily)))
	}
}

// dateRange gives a span's local dates: "on Mar 4", "Mar 4 to 9", "Mar 30 to
// Apr 2". Its last day holds End - 1ns.
func dateRange(span coreannotations.Span, loc *time.Location) string {
	first, last := spanDays(span, loc)
	switch {
	case first.Equal(last):
		return "on " + first.Format("Jan 2")
	case first.Year() == last.Year() && first.Month() == last.Month():
		return first.Format("Jan 2") + " to " + last.Format("2")
	default:
		return first.Format("Jan 2") + " to " + last.Format("Jan 2")
	}
}

// spanDays returns the dates of the local days holding span's start and its
// last instant, as UTC midnights.
func spanDays(span coreannotations.Span, loc *time.Location) (first, last time.Time) {
	return localDate(loc, span.Start), localDate(loc, span.End.Add(-time.Nanosecond))
}

// localDate returns the date of the local day holding t, as a UTC midnight.
func localDate(loc *time.Location, t time.Time) time.Time {
	y, m, d := dayOf(loc, t)
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// cut keeps the first limit characters of s.
func cut(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}
