package notes

import (
	"fmt"
	"math"
	"slices"
	"strconv"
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
	return withSentences(text, slices.Concat(
		[]string{outcomeSentence(d.GetOutcome(), d.GetDayCount())},
		goalSentences(d.GetOutcome().GetVisitorCount(), d.GetOutcome().GetGoals(), d.GetDayCount(), digits),
		[]string{pageSentence(d.GetLandingPage()), campaignSentence(d.GetCampaign())},
	)...)
}

// withSentences adds to text each of sentences that isn't "" and doesn't take it
// past maxTextRunes.
func withSentences(text string, sentences ...string) string {
	for _, sentence := range sentences {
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

// outcomeSentence words what the visitors of a traffic source note of so many days
// did after arriving: how many took a next step, on top of how many usually do in
// as much time. While some still have time to take one it says "so far". It is ""
// when nothing was counted, and when neither the note's visitors nor the project's
// over the 28 days before took any.
func outcomeSentence(o *annotationsv1.TrafficSourceOutcome, days int32) string {
	n, k, pending := o.GetVisitorCount(), o.GetNextStepVisitorCount(), o.GetPendingVisitorCount()
	if n == 0 || (k == 0 && o.GetUsualNextStepVisitorCount() == 0) {
		return ""
	}
	took := "took a next step within a day"
	switch {
	case pending > 0 && k > 1:
		took = "have taken a next step so far"
	case pending > 0:
		took = "has taken a next step so far"
	}
	if k == 0 {
		return "None of them " + took + "."
	}
	did := fmt.Sprintf("%d of them (%s) %s", k, percent(k, n), took)
	if !o.HasUsualNextStepVisitorsInSpan() {
		return did + "."
	}
	return did + onTopOf(o.GetUsualNextStepVisitorsInSpan(), days, false)
}

// onTopOf ends a sentence on how many visitors of a note of so many days did
// something: how many usually do in as much time, naming that time unless short.
func onTopOf(usual float64, days int32, short bool) string {
	n, over := int64(math.Round(usual)), " in that time"
	switch {
	case short:
		over = ""
	case days > 1 && n > 0:
		over = " over those days"
	}
	if n == 0 {
		// An average under a half: on most of the days it was counted on, nobody did.
		return "; usually none do" + over + "."
	}
	return fmt.Sprintf(", on top of the usual %d%s.", n, over)
}

// goalSentences words what a note's visitors, over so many days, did about each
// of the project's goals, as outcomeSentence does about a next step. Only the
// first says "within a day", and only the first with a usual number in how much
// time that is. A goal without a visitor count has none. number writes how many
// of them reached one, as the rest of the note writes its numbers.
func goalSentences(visitors int64, goals []*annotationsv1.GoalOutcome, days int32, number func(int64) string) []string {
	if visitors == 0 {
		return nil
	}
	var sentences []string
	timed := false
	for _, g := range goals {
		if !g.HasVisitorCount() {
			continue
		}
		k, did := g.GetVisitorCount(), "none of them"
		if k > 0 {
			did = fmt.Sprintf("%s of them (%s)", number(k), percent(k, visitors))
		}
		switch {
		case g.GetPendingVisitorCount() > 0:
			did += " so far"
		case len(sentences) == 0:
			did += " within a day"
		}
		if k > 0 && g.HasUsualVisitorsInSpan() {
			did += onTopOf(g.GetUsualVisitorsInSpan(), days, timed)
			timed = true
		} else {
			did += "."
		}
		sentences = append(sentences, g.GetDisplayName()+": "+did)
	}
	return sentences
}

// digits writes n without separators.
func digits(n int64) string { return strconv.FormatInt(n, 10) }

// percent phrases k of n, n > 0, as a whole percent rounded half up, or as
// "under 1%" for a share above zero that rounds to none.
func percent(k, n int64) string {
	p := 100 * float64(k) / float64(n)
	if k > 0 && p < 0.5 {
		return "under 1%"
	}
	return fmt.Sprintf("%d%%", int64(math.Round(p)))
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
