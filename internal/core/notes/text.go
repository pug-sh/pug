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
)

// sourceText words a traffic source note: how many visitors the domain brought
// over span, on which of the project's days, and how many it usually brings,
// then its top landing page and its campaign, when it has them. A sentence
// that would take the text past maxTextRunes is left out; the details still
// hold its value.
func sourceText(d *annotationsv1.TrafficSourceDetails, span coreannotations.Span, loc *time.Location) string {
	sep := " "
	if first, last := spanDays(span, loc); !first.Equal(last) {
		sep = ", "
	}
	text := fmt.Sprintf("%s from %s%s%s, %s.", visitorsText(d.GetVisitorCount()), cut(d.GetReferrerDomain(), maxDomainRunes),
		sep, dateRange(span, loc), usually(d.GetUsualDailyVisitors()))
	for _, sentence := range []string{pageSentence(d.GetLandingPage()), campaignSentence(d.GetCampaign())} {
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
// blocks at most, it gives the two quiet blocks; after that, the span's visitors
// a day. Both give the usual day, and say what it most often means.
func gapText(d *annotationsv1.TrafficGapDetails, span coreannotations.Span, loc *time.Location) string {
	const stopped = " Tracking may have stopped."
	if span.End.Sub(span.Start) <= 2*blockLen {
		return fmt.Sprintf("Visitors fell to %d and %d in two days from %s, usually about %d a day.%s",
			d.GetFirstWindowVisitorCount(), d.GetSecondWindowVisitorCount(), localDate(loc, span.Start).Format("Jan 2"),
			d.GetUsualDailyVisitorCount(), stopped)
	}
	return fmt.Sprintf("Visitors far below usual from %s, %s, usually about %d.%s",
		dateRange(span, loc), perDay(d.GetVisitorCount(), span), d.GetUsualDailyVisitorCount(), stopped)
}

// perDay phrases visitors over span a day: "no visitors", "under 1 a day",
// "about N a day" (half up).
func perDay(visitors int64, span coreannotations.Span) string {
	n := float64(visitors) / (span.End.Sub(span.Start).Hours() / 24)
	switch {
	case visitors == 0:
		return "no visitors"
	case n < 1:
		return "under 1 a day"
	default:
		return fmt.Sprintf("about %d a day", int64(math.Round(n)))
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
