package notes

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// longDomain is a valid domain of 128 characters.
var longDomain = strings.Repeat("a", 63) + "." + strings.Repeat("b", 52) + ".example.com"

func sourceDetails(domain string, visitors int64, usual float64) *annotationsv1.TrafficSourceDetails {
	return annotationsv1.TrafficSourceDetails_builder{
		ReferrerDomain:     proto.String(domain),
		VisitorCount:       proto.Int64(visitors),
		UsualDailyVisitors: proto.Float64(usual),
	}.Build()
}

func TestSourceText(t *testing.T) {
	kolkata := mustLoad(t, "Asia/Kolkata")
	for _, c := range []struct {
		name     string
		domain   string
		visitors int64
		usual    float64
		span     coreannotations.Span
		loc      *time.Location
		want     string
	}{
		{
			"one day", "news.example.com", 64, 1.2, coreannotations.Span{Start: at(4, 9, 30), End: at(4, 21, 0)}, time.UTC,
			"64 visitors from news.example.com on Mar 4, usually about 1 a day.",
		},
		{
			"ending at midnight", "news.example.com", 64, 1.2, coreannotations.Span{Start: at(4, 9, 30), End: at(5, 0, 0)}, time.UTC,
			"64 visitors from news.example.com on Mar 4, usually about 1 a day.",
		},
		{
			"days in a month", "social.example.com", 520, 2, coreannotations.Span{Start: at(4, 8, 0), End: at(9, 20, 0)}, time.UTC,
			"520 visitors from social.example.com, Mar 4 to 9, usually about 2 a day.",
		},
		{
			"days across months", "social.example.com", 520, 2,
			coreannotations.Span{Start: at(30, 8, 0), End: time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)}, time.UTC,
			"520 visitors from social.example.com, Mar 30 to Apr 2, usually about 2 a day.",
		},
		{
			"the zone's day", "news.example.com", 20, 0, coreannotations.Span{Start: at(3, 19, 0), End: at(3, 20, 0)}, kolkata,
			"20 visitors from news.example.com on Mar 4, usually none.",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := sourceText(sourceDetails(c.domain, c.visitors, c.usual), c.span, c.loc); got != c.want {
				t.Errorf("sourceText = %q, want %q", got, c.want)
			}
		})
	}
}

func TestUsually(t *testing.T) {
	for _, c := range []struct {
		perDay float64
		want   string
	}{
		{0, "usually none"},
		{0.4, "usually under 1 a day"},
		{0.5, "usually about 1 a day"},
		{1.2, "usually about 1 a day"},
		{2.5, "usually about 3 a day"},
		{10, "usually about 10 a day"},
	} {
		if got := usually(c.perDay); got != c.want {
			t.Errorf("usually(%v) = %q, want %q", c.perDay, got, c.want)
		}
	}
}

func TestSourceTextCutsALongDomain(t *testing.T) {
	text := sourceText(sourceDetails(longDomain, 20, 0), coreannotations.Span{Start: at(4, 8, 0), End: at(4, 9, 0)}, time.UTC)
	if !strings.Contains(text, longDomain[:100]) || strings.Contains(text, longDomain[:101]) {
		t.Errorf("sourceText = %q, want the domain's first 100 characters and not its 101st", text)
	}
}

func gapDetails(usual, first, second, visitors int64, daily float64) *annotationsv1.TrafficGapDetails {
	return annotationsv1.TrafficGapDetails_builder{
		UsualDailyVisitorCount:   proto.Int64(usual),
		FirstWindowVisitorCount:  proto.Int64(first),
		SecondWindowVisitorCount: proto.Int64(second),
		VisitorCount:             proto.Int64(visitors),
		AverageDailyVisitors:     proto.Float64(daily),
	}.Build()
}

func TestGapText(t *testing.T) {
	kolkata := mustLoad(t, "Asia/Kolkata")
	sixDays := coreannotations.Span{Start: at(4, 12, 0), End: at(10, 12, 0)}
	for _, c := range []struct {
		name    string
		details *annotationsv1.TrafficGapDetails
		span    coreannotations.Span
		loc     *time.Location
		want    string
	}{
		{
			"two days", gapDetails(170, 6, 1, 7, 3.5), coreannotations.Span{Start: at(4, 12, 0), End: at(6, 12, 0)}, time.UTC,
			"Visitors fell to 6 and 1 in two days from Mar 4, usually about 170 a day. Tracking may have stopped.",
		},
		{
			"the zone's day", gapDetails(170, 6, 1, 7, 3.5), coreannotations.Span{Start: at(4, 20, 0), End: at(6, 20, 0)}, kolkata,
			"Visitors fell to 6 and 1 in two days from Mar 5, usually about 170 a day. Tracking may have stopped.",
		},
		{
			"an hour past two days", gapDetails(100, 3, 3, 6, 3), coreannotations.Span{Start: at(12, 12, 0), End: at(14, 13, 0)}, time.UTC,
			"Visitors far below usual from Mar 12 to 14, about 3 a day, usually about 100. Tracking may have stopped.",
		},
		{
			"extended", gapDetails(170, 6, 1, 12, 2), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, about 2 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"extended, in the zone's days", gapDetails(170, 6, 1, 12, 2), coreannotations.Span{Start: at(4, 20, 0), End: at(10, 20, 0)}, kolkata,
			"Visitors far below usual from Mar 5 to 11, about 2 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"rounded half up", gapDetails(170, 6, 1, 15, 2.5), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, about 3 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"no visitors", gapDetails(170, 0, 0, 0, 0), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, no visitors, usually about 170. Tracking may have stopped.",
		},
		{
			"under one a day", gapDetails(170, 1, 1, 3, 0.5), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, under 1 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"the only visitors on an unfinished day", gapDetails(170, 0, 0, 3, 0), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, under 1 a day, usually about 170. Tracking may have stopped.",
		},
		{
			"visitors who come back each day", gapDetails(170, 15, 15, 15, 15), sixDays, time.UTC,
			"Visitors far below usual from Mar 4 to 10, about 15 a day, usually about 170. Tracking may have stopped.",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := gapText(c.details, c.span, c.loc); got != c.want {
				t.Errorf("gapText = %q, want %q", got, c.want)
			}
		})
	}
}

// campaignOf is a campaign with the visitors left out, which the text never
// names.
func campaignOf(name, source, medium string) *annotationsv1.TrafficSourceCampaign {
	return annotationsv1.TrafficSourceCampaign_builder{
		UtmCampaign: proto.String(name),
		UtmSource:   proto.String(source),
		UtmMedium:   proto.String(medium),
	}.Build()
}

func TestSourceTextNamesThePageAndCampaign(t *testing.T) {
	const base = "64 visitors from news.example.com on Mar 4, usually about 1 a day."
	page := annotationsv1.TrafficSourcePage_builder{Path: proto.String("/blog/launch")}.Build()
	for _, c := range []struct {
		name     string
		page     *annotationsv1.TrafficSourcePage
		campaign *annotationsv1.TrafficSourceCampaign
		want     string
	}{
		{"a landing page", page, nil, base + " Top landing page: /blog/launch."},
		{"a campaign", nil, campaignOf("spring", "newsletter", "email"), base + " Campaign: spring (newsletter, email)."},
		{"a campaign with no medium", nil, campaignOf("spring", "newsletter", ""), base + " Campaign: spring (newsletter)."},
		{"a campaign with no source", nil, campaignOf("spring", "", "email"), base + " Campaign: spring (email)."},
		{"a campaign alone", nil, campaignOf("spring", "", ""), base + " Campaign: spring."},
		{
			"both", page, campaignOf("spring", "newsletter", "email"),
			base + " Top landing page: /blog/launch. Campaign: spring (newsletter, email).",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := sourceDetails("news.example.com", 64, 1.2)
			d.SetLandingPage(c.page)
			d.SetCampaign(c.campaign)
			if got := sourceText(d, coreannotations.Span{Start: at(4, 9, 30), End: at(4, 21, 0)}, time.UTC); got != c.want {
				t.Errorf("sourceText = %q, want %q", got, c.want)
			}
		})
	}
}

func outcomeOf(visitors, stepped, usualVisitors, usualStepped int64) *annotationsv1.TrafficSourceOutcome {
	return annotationsv1.TrafficSourceOutcome_builder{
		VisitorCount:              proto.Int64(visitors),
		NextStepVisitorCount:      proto.Int64(stepped),
		UsualVisitorCount:         proto.Int64(usualVisitors),
		UsualNextStepVisitorCount: proto.Int64(usualStepped),
	}.Build()
}

// openOutcome is outcomeOf with visitors who still have time to take a step.
func openOutcome(visitors, stepped, pending, usualVisitors, usualStepped int64) *annotationsv1.TrafficSourceOutcome {
	o := outcomeOf(visitors, stepped, usualVisitors, usualStepped)
	o.SetPendingVisitorCount(pending)
	return o
}

func TestOutcomeSentence(t *testing.T) {
	const (
		tooFew  = annotationsv1.UsualComparison_USUAL_COMPARISON_TOO_FEW_VISITORS
		pending = annotationsv1.UsualComparison_USUAL_COMPARISON_PENDING
		under   = annotationsv1.UsualComparison_USUAL_COMPARISON_WELL_UNDER
		over    = annotationsv1.UsualComparison_USUAL_COMPARISON_WELL_OVER
		unclear = annotationsv1.UsualComparison_USUAL_COMPARISON_NO_CLEAR_DIFFERENCE
	)
	for _, c := range []struct {
		name       string
		o          *annotationsv1.TrafficSourceOutcome
		comparison annotationsv1.UsualComparison
		want       string
	}{
		// By their 95% intervals, 11 of 220 is at most 8.7%, 12 of 220 at most 9.3%, and 12 of 80 at least 8.8%.
		{"just clearly fewer", outcomeOf(220, 11, 80, 12), under, "11 of them (5%) took a next step within a day, well under the usual 15%."},
		{"one more and not clearly", outcomeOf(220, 12, 80, 12), unclear, "12 of them (5%) took a next step within a day, against a usual 15%."},
		{"clearly more", outcomeOf(100, 40, 200, 10), over, "40 of them (40%) took a next step within a day, well over the usual 5%."},
		{"no clear difference", outcomeOf(90, 15, 700, 98), unclear, "15 of them (17%) took a next step within a day, against a usual 14%."},
		{"none of them", outcomeOf(75, 0, 200, 26), under, "None of them took a next step within a day, well under the usual 13%."},
		{"under one percent", outcomeOf(450, 2, 320, 16), under, "2 of them (under 1%) took a next step within a day, well under the usual 5%."},
		{"too few usual visitors to compare", outcomeOf(50, 5, 29, 3), tooFew, "5 of them (10%) took a next step within a day."},
		{"just enough usual visitors", outcomeOf(50, 5, 30, 3), unclear, "5 of them (10%) took a next step within a day, against a usual 10%."},
		{"usually none", outcomeOf(140, 7, 90, 0), unclear, "7 of them (5%) took a next step within a day; usually none do."},
		{"no next step before or during", outcomeOf(100, 0, 150, 0), unclear, ""},
		{"no visitors counted", outcomeOf(0, 0, 150, 4), 0, ""},
		{"not counted", nil, 0, ""},

		// The more visitors, the smaller the difference their intervals show, and a small one isn't "well" anything.
		{"half again as many", outcomeOf(20000, 3000, 100000, 10000), over, "3000 of them (15%) took a next step within a day, well over the usual 10%."},
		{"just short of half again", outcomeOf(20000, 2999, 100000, 10000), unclear, "2999 of them (15%) took a next step within a day, against a usual 10%."},
		{"a third fewer", outcomeOf(20000, 2000, 100000, 15000), under, "2000 of them (10%) took a next step within a day, well under the usual 15%."},
		{"just short of a third fewer", outcomeOf(20000, 2001, 100000, 15000), unclear, "2001 of them (10%) took a next step within a day, against a usual 15%."},
		// 2.4% against 1.6%.
		{"the same percent once rounded", outcomeOf(5000, 120, 50000, 800), unclear, "120 of them (2%) took a next step within a day, against a usual 2%."},

		{"usually under one percent, clearly more", outcomeOf(50, 5, 1000, 3), over, "5 of them (10%) took a next step within a day, well over the usual share of under 1%."},
		{"usually under one percent, not clearly", outcomeOf(50, 1, 1000, 3), unclear, "1 of them (2%) took a next step within a day, against a usual share of under 1%."},

		// Some visitors still have time to take a step, so the sentence compares only what they can't change.
		{"none yet", openOutcome(40, 0, 40, 1000, 150), pending, "None of them has taken a next step so far; usually 15% do within a day."},
		{"one so far", openOutcome(40, 1, 39, 1000, 150), pending, "1 of them (3%) has taken a next step so far; usually 15% do within a day."},
		{"clearly more already", openOutcome(20, 8, 12, 128, 10), over, "8 of them (40%) have taken a next step so far, well over the usual 8%."},
		{"clearly fewer even if the rest do", openOutcome(220, 5, 6, 80, 12), under, "5 of them (2%) have taken a next step so far, well under the usual 15%."},
		{"not clearly fewer if the rest do", openOutcome(220, 5, 7, 80, 12), pending, "5 of them (2%) have taken a next step so far; usually 15% do within a day."},
		{"no clear difference either way", openOutcome(90, 15, 2, 700, 98), unclear, "15 of them (17%) have taken a next step so far, against a usual 14%."},
		{"usually under one percent, still open", openOutcome(50, 1, 49, 1000, 3), pending, "1 of them (2%) has taken a next step so far; usually under 1% do within a day."},
		{"too few usual visitors, still open", openOutcome(50, 5, 45, 29, 3), tooFew, "5 of them (10%) have taken a next step so far."},
		{"usually none, still open", openOutcome(140, 7, 100, 90, 0), pending, "7 of them (5%) have taken a next step so far; usually none do."},
		{"no next step before or yet", openOutcome(100, 0, 100, 150, 0), pending, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := outcomeSentence(c.o); got != c.want {
				t.Errorf("outcomeSentence = %q, want %q", got, c.want)
			}
			if got := usualComparison(c.o); got != c.comparison {
				t.Errorf("usualComparison = %v, want %v", got, c.comparison)
			}
		})
	}
}

func TestSourceTextPutsTheOutcomeSecond(t *testing.T) {
	d := sourceDetails("news.example.com", 64, 1.2)
	d.SetLandingPage(annotationsv1.TrafficSourcePage_builder{Path: proto.String("/blog/launch")}.Build())
	d.SetCampaign(campaignOf("spring", "newsletter", "email"))
	d.SetOutcome(outcomeOf(64, 6, 900, 90))
	want := "64 visitors from news.example.com on Mar 4, usually about 1 a day. " +
		"6 of them (9%) took a next step within a day, against a usual 10%. " +
		"Top landing page: /blog/launch. Campaign: spring (newsletter, email)."
	if got := sourceText(d, coreannotations.Span{Start: at(4, 9, 30), End: at(4, 21, 0)}, time.UTC); got != want {
		t.Errorf("sourceText = %q, want %q", got, want)
	}
}

func TestSourceTextLeavesOutASentencePastFiveHundred(t *testing.T) {
	long, path := strings.Repeat("c", 100), "/"+strings.Repeat("p", 99)
	d := sourceDetails(longDomain, 20, 0)
	d.SetLandingPage(annotationsv1.TrafficSourcePage_builder{Path: proto.String(path)}.Build())
	d.SetCampaign(campaignOf(long, long, long))
	text := sourceText(d, coreannotations.Span{Start: at(4, 8, 0), End: at(4, 9, 0)}, time.UTC)
	if n := utf8.RuneCountInString(text); n > 500 {
		t.Errorf("sourceText is %d characters, want at most 500: %q", n, text)
	}
	if !strings.HasSuffix(text, " Top landing page: "+path+".") {
		t.Errorf("sourceText = %q, want it to end with the landing page, the campaign left out", text)
	}
}

func TestCleanValue(t *testing.T) {
	eAcute := string(rune(0xe9))
	for _, c := range []struct{ name, in, want string }{
		{"kept", "/blog/launch", "/blog/launch"},
		{"NUL removed", "/blog\x00/launch", "/blog/launch"},
		{"cut at 100", strings.Repeat("a", 101), strings.Repeat("a", 100)},
		{"cut by characters", strings.Repeat(eAcute, 101), strings.Repeat(eAcute, 100)},
		{"NUL removed before the cut", "\x00" + strings.Repeat("a", 100), strings.Repeat("a", 100)},
		{"invalid UTF-8 replaced", "/a\xffb", "/a" + string(utf8.RuneError) + "b"},
		// The app draws a note's text as Markdown, where a line break starts a
		// heading, a list or a quote, and an address is a link.
		{"a line break removed", "spring\n# sale", "spring# sale"},
		{"a tab removed", "spring\tsale", "springsale"},
		{"a line separator removed", "spring" + string(rune(0x2028)) + "sale", "springsale"},
		{"a paragraph separator removed", "spring" + string(rune(0x2029)) + "sale", "springsale"},
		{"an address left out", "/go/https://evil.example", ""},
		{"a link left out", "[Update your billing](https://evil.example)", ""},
		{"an address past the cut left out", strings.Repeat("a", 100) + "https://evil.example", ""},
	} {
		if got := cleanValue(c.in); got != c.want {
			t.Errorf("%s: cleanValue(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}
