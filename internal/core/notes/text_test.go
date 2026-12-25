package notes

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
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

// after is d with last as the version that went out before it.
func after(last *commonreleasesv1.Release, d *annotationsv1.TrafficGapDetails) *annotationsv1.TrafficGapDetails {
	d.SetLastRelease(last)
	return d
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
			"after a new version", after(lastWeb("example.com", at(4, 11, 20)), gapDetails(170, 6, 1, 7, 3.5)),
			coreannotations.Span{Start: at(4, 12, 0), End: at(6, 12, 0)}, time.UTC,
			"Visitors fell to 6 and 1 in two days from Mar 4, usually about 170 a day. Tracking may have stopped. " +
				"A new version of example.com went out on Mar 4 around 11:20.",
		},
		{
			"extended, after a new version", after(lastPhone("android", "2.4.0", at(4, 11, 20)), gapDetails(170, 6, 1, 12, 2)), sixDays, kolkata,
			"Visitors far below usual from Mar 4 to 10, about 2 a day, usually about 170. Tracking may have stopped. " +
				"Version 2.4.0 on Android went out on Mar 4 around 16:50.",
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

// outcomeOf has n visitors, of whom stepped took a next step, and a usual number of next steps in as much time.
func outcomeOf(n, stepped int64, usual float64) *annotationsv1.TrafficSourceOutcome {
	return annotationsv1.TrafficSourceOutcome_builder{
		VisitorCount:                proto.Int64(n),
		NextStepVisitorCount:        proto.Int64(stepped),
		UsualVisitorCount:           proto.Int64(1000),
		UsualNextStepVisitorCount:   proto.Int64(100),
		UsualNextStepVisitorsInSpan: proto.Float64(usual),
	}.Build()
}

func TestOutcomeSentence(t *testing.T) {
	// open leaves some visitors time to take a step.
	open := func(o *annotationsv1.TrafficSourceOutcome) *annotationsv1.TrafficSourceOutcome {
		o.SetPendingVisitorCount(1)
		return o
	}
	noUsual := func(o *annotationsv1.TrafficSourceOutcome) *annotationsv1.TrafficSourceOutcome {
		o.ClearUsualNextStepVisitorsInSpan()
		return o
	}
	neverAny := func(o *annotationsv1.TrafficSourceOutcome) *annotationsv1.TrafficSourceOutcome {
		o.SetUsualNextStepVisitorCount(0)
		return o
	}
	for _, c := range []struct {
		name string
		o    *annotationsv1.TrafficSourceOutcome
		days int32
		want string
	}{
		{"a day", outcomeOf(60, 12, 5), 1, "12 of them (20%) took a next step within a day, on top of the usual 5 in that time."},
		{"several days", outcomeOf(300, 45, 8), 3, "45 of them (15%) took a next step within a day, on top of the usual 8 over those days."},
		{"fewer than usual", outcomeOf(50, 1, 1.6), 1, "1 of them (2%) took a next step within a day, on top of the usual 2 in that time."},
		{"under one percent", outcomeOf(450, 2, 3), 1, "2 of them (under 1%) took a next step within a day, on top of the usual 3 in that time."},
		{"none of them", outcomeOf(60, 0, 5), 1, "None of them took a next step within a day."},

		{"usual rounded half up", outcomeOf(60, 12, 4.5), 1, "12 of them (20%) took a next step within a day, on top of the usual 5 in that time."},
		{"usually a half", outcomeOf(60, 12, 0.5), 1, "12 of them (20%) took a next step within a day, on top of the usual 1 in that time."},
		{"usually under a half", outcomeOf(60, 12, 0.49), 1, "12 of them (20%) took a next step within a day; usually none do in that time."},
		{"usually a third", outcomeOf(60, 12, 0.3), 1, "12 of them (20%) took a next step within a day; usually none do in that time."},
		{"usually none", neverAny(outcomeOf(60, 12, 0)), 1, "12 of them (20%) took a next step within a day; usually none do in that time."},
		{"usually none, several days", outcomeOf(60, 12, 0), 2, "12 of them (20%) took a next step within a day; usually none do in that time."},
		{"no usual counted", noUsual(outcomeOf(60, 12, 0)), 1, "12 of them (20%) took a next step within a day."},

		{"so far", open(outcomeOf(300, 45, 8)), 3, "45 of them (15%) have taken a next step so far, on top of the usual 8 over those days."},
		{"one so far", open(outcomeOf(40, 1, 2)), 1, "1 of them (3%) has taken a next step so far, on top of the usual 2 in that time."},
		{"none so far", open(outcomeOf(40, 0, 2)), 1, "None of them has taken a next step so far."},
		{"so far, usually none", open(outcomeOf(60, 12, 0)), 1, "12 of them (20%) have taken a next step so far; usually none do in that time."},
		{"so far, no usual counted", noUsual(open(outcomeOf(60, 12, 0))), 1, "12 of them (20%) have taken a next step so far."},

		{"no next step before or during", neverAny(outcomeOf(100, 0, 0)), 1, ""},
		{"no next step before or yet", neverAny(open(outcomeOf(100, 0, 0))), 1, ""},
		{"no visitors counted", outcomeOf(0, 0, 4), 1, ""},
		{"not counted", nil, 1, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := outcomeSentence(c.o, c.days); got != c.want {
				t.Errorf("outcomeSentence = %q, want %q", got, c.want)
			}
		})
	}
}

func TestGoalSentences(t *testing.T) {
	goal := func(name string, visitors, pending int64, usual float64) *annotationsv1.GoalOutcome {
		return annotationsv1.GoalOutcome_builder{
			DisplayName: proto.String(name), VisitorCount: proto.Int64(visitors), PendingVisitorCount: proto.Int64(pending),
			UsualVisitorsInSpan: proto.Float64(usual),
		}.Build()
	}
	noUsual := func(g *annotationsv1.GoalOutcome) *annotationsv1.GoalOutcome {
		g.ClearUsualVisitorsInSpan()
		return g
	}
	unseen := annotationsv1.GoalOutcome_builder{DisplayName: proto.String("Signed in"), UsualVisitorsInSpan: proto.Float64(4)}.Build()
	const contact, pricing = "Contact", "Pricing"
	for _, c := range []struct {
		name  string
		goals []*annotationsv1.GoalOutcome
		days  int32
		want  []string
	}{
		{
			"a day", []*annotationsv1.GoalOutcome{goal(contact, 24, 0, 6), goal(pricing, 9, 0, 2.5)}, 1,
			[]string{"Contact: 24 of them (10%) within a day, on top of the usual 6 in that time.", "Pricing: 9 of them (4%), on top of the usual 3."},
		},
		{
			"several days", []*annotationsv1.GoalOutcome{goal(contact, 24, 0, 6), goal(pricing, 9, 0, 2.5)}, 3,
			[]string{"Contact: 24 of them (10%) within a day, on top of the usual 6 over those days.", "Pricing: 9 of them (4%), on top of the usual 3."},
		},
		{
			"none of them", []*annotationsv1.GoalOutcome{goal(contact, 0, 0, 6), goal(pricing, 0, 0, 2.5)}, 1,
			[]string{"Contact: none of them within a day.", "Pricing: none of them."},
		},
		{
			"none reached the first", []*annotationsv1.GoalOutcome{goal(contact, 0, 0, 6), goal(pricing, 9, 0, 2.5), goal("Bought", 1, 0, 2)}, 1,
			[]string{
				"Contact: none of them within a day.", "Pricing: 9 of them (4%), on top of the usual 3 in that time.",
				"Bought: 1 of them (under 1%), on top of the usual 2.",
			},
		},
		{
			"usually under a half", []*annotationsv1.GoalOutcome{goal(contact, 5, 0, 0.49), goal(pricing, 1, 0, 0)}, 2,
			[]string{"Contact: 5 of them (2%) within a day; usually none do in that time.", "Pricing: 1 of them (under 1%); usually none do."},
		},
		{
			"no usual counted", []*annotationsv1.GoalOutcome{noUsual(goal(contact, 5, 0, 0)), noUsual(goal(pricing, 9, 0, 0))}, 1,
			[]string{"Contact: 5 of them (2%) within a day.", "Pricing: 9 of them (4%)."},
		},
		{
			"so far", []*annotationsv1.GoalOutcome{goal(contact, 24, 9, 6), goal(pricing, 0, 9, 2.5), goal("Bought", 9, 9, 0)}, 1,
			[]string{
				"Contact: 24 of them (10%) so far, on top of the usual 6 in that time.", "Pricing: none of them so far.",
				"Bought: 9 of them (4%) so far; usually none do.",
			},
		},
		{
			"one that pug couldn't see", []*annotationsv1.GoalOutcome{unseen, goal(contact, 24, 0, 6)}, 1,
			[]string{"Contact: 24 of them (10%) within a day, on top of the usual 6 in that time."},
		},
		{"none that pug could see", []*annotationsv1.GoalOutcome{unseen}, 1, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := annotationsv1.TrafficSourceOutcome_builder{VisitorCount: proto.Int64(240), Goals: c.goals}.Build()
			if got := goalSentences(o, c.days); !slices.Equal(got, c.want) {
				t.Errorf("goalSentences = %q, want %q", got, c.want)
			}
		})
	}
	none := annotationsv1.TrafficSourceOutcome_builder{VisitorCount: proto.Int64(0), Goals: []*annotationsv1.GoalOutcome{goal(contact, 0, 0, 6)}}.Build()
	if got := goalSentences(none, 1); got != nil {
		t.Errorf("goalSentences with no visitors counted = %q, want none", got)
	}
}

// The goals come before the landing page and the campaign, and those that don't fit are only in the details.
func TestSourceTextWithThreeLongGoals(t *testing.T) {
	span := coreannotations.Span{Start: at(4, 8, 0), End: at(6, 20, 0)}
	d := sourceDetails(longDomain, 1_234_567, 1000)
	d.SetDayCount(3)
	d.SetLandingPage(annotationsv1.TrafficSourcePage_builder{Path: proto.String("/blog/launch")}.Build())
	o := annotationsv1.TrafficSourceOutcome_builder{VisitorCount: proto.Int64(1_234_567)}.Build()
	for _, letter := range []string{"a", "b", "c"} {
		o.SetGoals(append(o.GetGoals(), annotationsv1.GoalOutcome_builder{
			DisplayName: proto.String(strings.Repeat(letter, 40)), VisitorCount: proto.Int64(1_111_111), PendingVisitorCount: proto.Int64(0),
			UsualVisitorsInSpan: proto.Float64(100_000),
		}.Build()))
	}
	d.SetOutcome(o)
	want := "1234567 visitors from " + longDomain[:100] + ", Mar 4 to 6, usually about 1000 a day. " +
		strings.Repeat("a", 40) + ": 1111111 of them (90%) within a day, on top of the usual 100000 over those days. " +
		strings.Repeat("b", 40) + ": 1111111 of them (90%), on top of the usual 100000. " +
		strings.Repeat("c", 40) + ": 1111111 of them (90%), on top of the usual 100000."
	if got := sourceText(d, span, time.UTC); got != want {
		t.Errorf("sourceText = %q, want %q, the landing page left out", got, want)
	}
}

func TestSourceTextPutsTheOutcomeSecond(t *testing.T) {
	d := sourceDetails("news.example.com", 64, 1.2)
	d.SetLandingPage(annotationsv1.TrafficSourcePage_builder{Path: proto.String("/blog/launch")}.Build())
	d.SetCampaign(campaignOf("spring", "newsletter", "email"))
	d.SetOutcome(outcomeOf(64, 6, 2))
	for _, c := range []struct {
		days int32
		end  time.Time
		want string
	}{
		{1, at(4, 21, 0), "64 visitors from news.example.com on Mar 4, usually about 1 a day. " +
			"6 of them (9%) took a next step within a day, on top of the usual 2 in that time. " +
			"Top landing page: /blog/launch. Campaign: spring (newsletter, email)."},
		{2, at(5, 21, 0), "64 visitors from news.example.com, Mar 4 to 5, usually about 1 a day. " +
			"6 of them (9%) took a next step within a day, on top of the usual 2 over those days. " +
			"Top landing page: /blog/launch. Campaign: spring (newsletter, email)."},
	} {
		d.SetDayCount(c.days)
		if got := sourceText(d, coreannotations.Span{Start: at(4, 9, 30), End: c.end}, time.UTC); got != c.want {
			t.Errorf("sourceText over %d days = %q, want %q", c.days, got, c.want)
		}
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
