package seed

import (
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/crawler"
	"github.com/pug-sh/pug/internal/crawlerips"
)

var testNow = time.Date(2026, 11, 20, 15, 4, 5, 0, time.UTC)

// crawlersOf is the crawler requests of so many days up to testNow's, at a shop of the demo's size.
func crawlersOf(t *testing.T, days int) (out []event) {
	t.Helper()
	st := &Stream{w: testWorld(t, testScript(1))}
	for day := range days {
		st.day = utcDay(testNow).AddDate(0, 0, day-days+1)
		out = append(out, st.crawlers()...)
	}
	return out
}

func TestDemoCrawlersAreTheDocumentedOnes(t *testing.T) {
	want := []struct {
		name, company string
		category      crawler.Category
	}{
		{"ChatGPT-User", "OpenAI", crawler.CategoryAnswers},
		{"Perplexity-User", "Perplexity", crawler.CategoryAnswers},
		{"Claude-User", "Anthropic", crawler.CategoryAnswers},
		{"meta-externalfetcher", "Meta", crawler.CategoryAnswers},
		{"DuckAssistBot", "DuckDuckGo", crawler.CategoryAnswers},
		{"MistralAI-User", "Mistral", crawler.CategoryAnswers},
		{"Googlebot", "Google", crawler.CategorySearch},
		{"bingbot", "Microsoft", crawler.CategorySearch},
		{"Applebot", "Apple", crawler.CategorySearch},
		{"OAI-SearchBot", "OpenAI", crawler.CategorySearch},
		{"PerplexityBot", "Perplexity", crawler.CategorySearch},
		{"Claude-SearchBot", "Anthropic", crawler.CategorySearch},
		{"PetalBot", "", crawler.CategorySearch},
		{"GPTBot", "OpenAI", crawler.CategoryTraining},
		{"ClaudeBot", "Anthropic", crawler.CategoryTraining},
		{"meta-externalagent", "Meta", crawler.CategoryTraining},
		{"Amazonbot", "Amazon", crawler.CategoryTraining},
		{"Bytespider", "ByteDance", crawler.CategoryTraining},
		{"CCBot", "Common Crawl", crawler.CategoryTraining},
		{"AhrefsBot", "", crawler.CategorySEO},
		{"SemrushBot", "", crawler.CategorySEO},
		{"MJ12bot", "", crawler.CategorySEO},
		{"dotbot", "", crawler.CategorySEO},
		{"DataForSeoBot", "", crawler.CategorySEO},
		{"GoogleOther", "Google", crawler.CategoryOther},
	}
	if len(demoCrawlers) != len(want) {
		t.Fatalf("%d demo crawlers, want %d", len(demoCrawlers), len(want))
	}
	var perDay float64
	for i, c := range demoCrawlers {
		w := want[i]
		if c.agent.Name != w.name || c.agent.Company != w.company || c.agent.Category != w.category {
			t.Errorf("crawler %d matches %s/%q/%s, want %s/%q/%s", i, c.agent.Name, c.agent.Company, c.agent.Category, w.name, w.company, w.category)
		}
		if c.every != 0 && c.agent.Category != crawler.CategoryTraining {
			t.Errorf("%s bursts, but only training crawlers do", c.agent.Name)
		}
		perDay += c.perDay
	}
	if perDay != 3220 {
		t.Errorf("crawlers make %v requests a day without bursts, want 3220", perDay)
	}
}

// TestCrawlerRequestPropsLikeHandler mirrors the events handler's
// TestCrawlerRequestIsStored field for field: same request, same stored
// properties. The demo writes crawler requests straight to ClickHouse, so this
// is what keeps them looking like ingested ones.
func TestCrawlerRequestPropsLikeHandler(t *testing.T) {
	agent, ok := crawler.Match("Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)")
	if !ok {
		t.Fatal("GPTBot's user agent matches no crawler")
	}
	got := crawlerRequestProps(agent, crawlerips.Verified, "https://Example.com/pricing/caf%C3%A9?utm_source=x&token=secret#plans", 404)
	want := map[string]any{
		"$url":              "https://Example.com/pricing/caf%C3%A9",
		"$pathname":         "/pricing/café",
		"$hostname":         "example.com",
		"$bot":              true,
		"$bot_reason":       "GPTBot",
		"$crawler_company":  "OpenAI",
		"$crawler_category": "training",
		"$crawler_verified": "verified",
		"$status_code":      int64(404),
		"$lib":              "sdk-crawlers",
		"$sdkVersion":       "0.1.4",
	}
	if !maps.EqualFunc(got, want, func(a, b any) bool { return a == b }) {
		t.Errorf("props = %v\nwant    %v", got, want)
	}
	if _, ok := crawlerRequestProps(agent, crawlerips.Verified, "https://example.com/", 0)["$status_code"]; ok {
		t.Error("a status outside 100-599 was stored")
	}
}

func TestCrawlerRequestsLookIngested(t *testing.T) {
	disallowed := []string{"/cart", "/checkout", "/account", "/search", "/signup", "/signin"}
	byName := map[string]*demoCrawler{}
	for i := range demoCrawlers {
		byName[demoCrawlers[i].agent.Name] = &demoCrawlers[i]
	}
	for _, e := range crawlersOf(t, 3) {
		props := e.autoProperties
		name, _ := props["$bot_reason"].(string)
		status, _ := props["$status_code"].(int64)
		category, _ := props["$crawler_category"].(string)
		company, _ := props["$crawler_company"].(string)
		path, _ := props["$pathname"].(string)
		missing := path == retiredProduct || path == llmsTxtPath
		var expected bool
		switch status {
		case 200:
			expected = !missing
		case 304:
			expected = !missing && category == string(crawler.CategorySearch)
		case 404:
			expected = missing
		case 429:
			expected = !missing && category == string(crawler.CategorySEO)
		case 503:
			expected = !missing && byName[name].bursting(e.occurTime)
		}
		if !expected || path == llmsTxtPath && !aiLabs[company] {
			t.Fatalf("%s got a %d for %s", name, status, path)
		}
		if slices.ContainsFunc(disallowed, func(p string) bool { return strings.HasPrefix(path, p) }) {
			t.Fatalf("%s fetched %s, which robots.txt disallows", name, path)
		}
		if e.kind != crawler.EventKind || !strings.HasPrefix(e.distinctID, crawler.DistinctIDPrefix) || e.customProperties != nil {
			t.Fatalf("event = kind %q, distinct_id %q, custom %v", e.kind, e.distinctID, e.customProperties)
		}
		if e.sessionID != crawler.SessionID("proj", name, e.occurTime) {
			t.Fatalf("%s's session %q is not ingest's", name, e.sessionID)
		}
	}
}

func TestCrawlerFailuresFillProblems(t *testing.T) {
	failures := map[string]int{}
	total := 0
	for _, e := range crawlersOf(t, 14) {
		total++
		switch status := e.autoProperties["$status_code"].(int64); status {
		case 404:
			failures[e.autoProperties["$pathname"].(string)]++
		case 429, 503:
			failures[strconv.FormatInt(status, 10)]++
		}
	}
	sum := 0
	for _, kind := range []string{llmsTxtPath, retiredProduct, "429", "503"} {
		if failures[kind] == 0 {
			t.Errorf("no %s failures in two weeks", kind)
		}
		sum += failures[kind]
	}
	if share := float64(sum) / float64(total); share < 0.005 || share > 0.03 {
		t.Errorf("%.1f%% of crawler requests failed, want about 1.5%%", 100*share)
	}
}

func TestCrawlerDayVolume(t *testing.T) {
	// 3,220 without bursts, plus about 400 a day of bursts.
	if perDay := float64(len(crawlersOf(t, 28))) / 28; perDay < 3300 || perDay > 4000 {
		t.Errorf("%.0f crawler requests a day, want about 3,650", perDay)
	}
}

func TestTrainingCrawlersBurst(t *testing.T) {
	var gpt *demoCrawler
	for i := range demoCrawlers {
		if demoCrawlers[i].agent.Name == "GPTBot" {
			gpt = &demoCrawlers[i]
		}
	}
	start := cycleEpoch.Add(gpt.at)
	if gpt.bursting(start.Add(-time.Minute)) || !gpt.bursting(start) || gpt.bursting(start.Add(crawlerBurstLen)) || !gpt.bursting(start.Add(gpt.every)) {
		t.Error("GPTBot's burst doesn't start at its offset, last six hours and recur on its cycle")
	}
	if burst, base := gpt.requests(start, 1), gpt.requests(start.Add(-time.Hour), 1); burst < 20*base {
		t.Errorf("GPTBot makes %.0f requests an hour in a burst against %.0f outside one", burst, base)
	}

	bursts := 0
	from := utcDay(testNow).AddDate(0, 0, -90)
	for h := from; h.Before(utcDay(testNow)); h = h.Add(time.Hour) {
		for i := range demoCrawlers {
			if c := &demoCrawlers[i]; c.bursting(h) && !c.bursting(h.Add(-time.Hour)) {
				bursts++
			}
		}
	}
	if bursts < 26 || bursts > 36 {
		t.Errorf("%d bursts in 90 days, want one about every three days", bursts)
	}
}

func TestAIGrowth(t *testing.T) {
	until := time.Date(2026, 11, 7, 19, 33, 58, 0, time.UTC)
	if aiGrowth(until, until) != 1 || aiGrowth(until.Add(time.Hour), until) != 1 {
		t.Error("AI traffic grows past until")
	}
	if g := aiGrowth(until.Add(-time.Duration(30.44*24*float64(time.Hour))), until); math.Abs(g-1/aiMonthlyGrowth) > 1e-9 {
		t.Errorf("a month before until AI traffic is %.4f of its level, want %.4f", g, 1/aiMonthlyGrowth)
	}
}

func TestEveryDayShowsEveryPurpose(t *testing.T) {
	purposes, failed := map[int]map[string]bool{}, map[int]int{}
	for _, e := range crawlersOf(t, 7) {
		day := dayOf(e.occurTime)
		if purposes[day] == nil {
			purposes[day] = map[string]bool{}
		}
		purposes[day][e.autoProperties["$crawler_category"].(string)] = true
		if e.autoProperties["$crawler_verified"] == string(crawlerips.Failed) {
			failed[day]++
		}
	}
	for ago := range 7 {
		day := dayOf(testNow) - ago
		for _, p := range []crawler.Category{crawler.CategoryAnswers, crawler.CategorySearch, crawler.CategoryTraining, crawler.CategorySEO} {
			if !purposes[day][string(p)] {
				t.Errorf("no %s requests %d days ago", p, ago)
			}
		}
		if failed[day] == 0 {
			t.Errorf("no request failed its IP check %d days ago", ago)
		}
	}
}

// TestAIVisitorsLandOnFeaturedPages checks that the pages which AI products fetch most are the ones where most of their visitors land.
func TestAIVisitorsLandOnFeaturedPages(t *testing.T) {
	featured := map[string]bool{}
	for _, s := range aiFeaturedPages {
		featured[stepPath(s)] = true
	}
	seen := map[string]bool{}
	var visits, onFeatured int
	for _, e := range shopEvents(t).Events {
		if seen[e.SessionID] || e.AutoProperties["$channel"] != "AI Assistants" {
			continue
		}
		seen[e.SessionID] = true // by its first event, on the page it lands on
		visits++
		if path, _ := e.AutoProperties["$pathname"].(string); featured[path] {
			onFeatured++
		}
	}
	if visits < 30 || float64(onFeatured) < 0.6*float64(visits) {
		t.Errorf("%d of %d AI visits land on the featured pages, want about three in four", onFeatured, visits)
	}
}

func TestAIVisitsBookToAIAssistants(t *testing.T) {
	want := map[string]string{
		"https://chatgpt.com/":           "chatgpt.com",
		"https://www.perplexity.ai/":     "perplexity.ai",
		"https://gemini.google.com/":     "gemini.google.com",
		"https://claude.ai/":             "claude.ai",
		"https://copilot.microsoft.com/": "copilot.microsoft.com",
	}
	if len(aiReferrals) != len(want) {
		t.Fatalf("%d AI referrers, want %d", len(aiReferrals), len(want))
	}
	for _, a := range aiReferrals {
		props := map[string]any{"$url": storeURL + "/help/harness-sizing", "$referrer": a.referrer}
		if a.utmSource != "" {
			props["$utmSource"] = a.utmSource
		}
		applyAttribution(props)
		if props["$channel"] != "AI Assistants" || props["$referrerDomain"] != want[a.referrer] {
			t.Errorf("%s books to %v from %v, want AI Assistants from %s", a.referrer, props["$channel"], props["$referrerDomain"], want[a.referrer])
		}
	}
}

func TestAIFeaturedPagesExist(t *testing.T) {
	shop := newShelf(catalog)
	for _, s := range aiFeaturedPages {
		switch s.kind {
		case "product_viewed":
			if _, ok := shop.bySlug[s.arg]; !ok {
				t.Errorf("no product %q", s.arg)
			}
		case "help_article_viewed":
			if !slices.ContainsFunc(helpArticles, func(a struct{ id, title, category string }) bool { return a.id == s.arg }) {
				t.Errorf("no help article %q", s.arg)
			}
		default:
			t.Errorf("featured page step %q", s.kind)
		}
	}
}

func TestBotSessionsCarryIngestCrawlerTags(t *testing.T) {
	for _, bp := range botProfiles {
		if agent, ok := botCrawler(bp); ok && slices.Contains([]string{"OpenAI", "Anthropic", "Perplexity"}, agent.Company) {
			t.Errorf("%s sends page views, but AI crawlers never run JavaScript", agent.Name)
		}
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		for _, e := range crawl(r, newShelf(catalog), testNow) {
			category, _ := e.autoProperties["$crawler_category"].(string)
			company, _ := e.autoProperties["$crawler_company"].(string)
			var want [2]string
			switch e.autoProperties["$bot_reason"] {
			case "Googlebot":
				want = [2]string{"search", "Google"}
			case "bingbot":
				want = [2]string{"search", "Microsoft"}
			case "AhrefsBot", "SemrushBot":
				want = [2]string{"seo", ""}
			}
			if [2]string{category, company} != want {
				t.Fatalf("%v page view tagged %q/%q, want %q/%q", e.autoProperties["$bot_reason"], category, company, want[0], want[1])
			}
		}
	}
}
