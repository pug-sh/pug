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
