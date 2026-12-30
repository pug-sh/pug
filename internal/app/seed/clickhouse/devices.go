package seed

import (
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/pug-sh/pug/internal/botdetect"
	"github.com/pug-sh/pug/internal/crawler"
)

// ---------------------------------------------------------------------------
// Device profiles
// ---------------------------------------------------------------------------

type deviceProfile struct {
	platform        string // $platform: web | ios | android
	os              string
	osVersions      []string
	browser         string // empty = no $browser (native app traffic)
	browserVersions []string
	device          string // empty = no $device (real UA parses yield none for Windows/Linux desktops)
	mobile          bool
	screens         [][2]int
	weight          int
}

var desktopScreens = [][2]int{{1920, 1080}, {1440, 900}, {1366, 768}, {2560, 1440}, {1536, 864}}
var iphoneScreens = [][2]int{{390, 844}, {393, 852}, {430, 932}, {375, 812}}
var androidScreens = [][2]int{{360, 800}, {412, 915}, {384, 854}}
var ipadScreens = [][2]int{{820, 1180}, {1024, 1366}}

var deviceProfiles = []deviceProfile{
	// Desktop web.
	{platform: "web", os: "Windows", osVersions: []string{"10", "11"}, browser: "Chrome", browserVersions: []string{"124", "125", "126"}, screens: desktopScreens, weight: 22},
	{platform: "web", os: "Windows", osVersions: []string{"10", "11"}, browser: "Edge", browserVersions: []string{"124", "125"}, screens: desktopScreens, weight: 6},
	{platform: "web", os: "Windows", osVersions: []string{"10", "11"}, browser: "Firefox", browserVersions: []string{"126", "127"}, screens: desktopScreens, weight: 4},
	{platform: "web", os: "Mac OS X", osVersions: []string{"13.6", "14.4", "14.5"}, browser: "Safari", browserVersions: []string{"17.3", "17.4"}, device: "Mac", screens: desktopScreens, weight: 8},
	{platform: "web", os: "Mac OS X", osVersions: []string{"13.6", "14.4", "14.5"}, browser: "Chrome", browserVersions: []string{"124", "125", "126"}, device: "Mac", screens: desktopScreens, weight: 7},
	{platform: "web", os: "Linux", osVersions: []string{""}, browser: "Chrome", browserVersions: []string{"124", "125"}, screens: desktopScreens, weight: 2},
	{platform: "web", os: "Linux", osVersions: []string{""}, browser: "Firefox", browserVersions: []string{"126", "127"}, screens: desktopScreens, weight: 2},
	{platform: "web", os: "Chrome OS", osVersions: []string{"124"}, browser: "Chrome", browserVersions: []string{"124", "125"}, screens: desktopScreens, weight: 1},
	// Mobile web.
	{platform: "web", os: "iOS", osVersions: []string{"16.7", "17.4", "17.5"}, browser: "Mobile Safari", browserVersions: []string{"16.7", "17.4"}, device: "iPhone", mobile: true, screens: iphoneScreens, weight: 12},
	{platform: "web", os: "Android", osVersions: []string{"13", "14"}, browser: "Chrome Mobile", browserVersions: []string{"124", "125"}, device: "Pixel 8", mobile: true, screens: androidScreens, weight: 5},
	{platform: "web", os: "Android", osVersions: []string{"13", "14"}, browser: "Chrome Mobile", browserVersions: []string{"124", "125"}, device: "Samsung Galaxy S24", mobile: true, screens: androidScreens, weight: 5},
	// Native apps.
	{platform: "ios", os: "iOS", osVersions: []string{"16.7", "17.4", "17.5"}, device: "iPhone 15 Pro", mobile: true, screens: iphoneScreens, weight: 6},
	{platform: "ios", os: "iOS", osVersions: []string{"16.7", "17.4"}, device: "iPhone 14", mobile: true, screens: iphoneScreens, weight: 5},
	{platform: "ios", os: "iOS", osVersions: []string{"15.8", "16.7"}, device: "iPhone 13", mobile: true, screens: iphoneScreens, weight: 3},
	{platform: "ios", os: "iOS", osVersions: []string{"17.4", "17.5"}, device: "iPad Air", mobile: true, screens: ipadScreens, weight: 2},
	{platform: "android", os: "Android", osVersions: []string{"14"}, device: "Pixel 8", mobile: true, screens: androidScreens, weight: 4},
	{platform: "android", os: "Android", osVersions: []string{"13", "14"}, device: "Samsung Galaxy S24", mobile: true, screens: androidScreens, weight: 4},
	{platform: "android", os: "Android", osVersions: []string{"12", "13"}, device: "Samsung Galaxy A54", mobile: true, screens: androidScreens, weight: 3},
	{platform: "android", os: "Android", osVersions: []string{"13", "14"}, device: "OnePlus 12", mobile: true, screens: androidScreens, weight: 2},
}

var sdkVersions = map[string]string{"web": "0.3.2", "ios": "0.2.1", "android": "0.2.0"}

var sdkLibs = map[string]string{"web": "sdk-browser", "ios": "sdk-ios", "android": "sdk-android"}

// isApp reports whether a platform is one of the native mobile apps (as opposed
// to web), which run a different journey mix.
func isApp(platform string) bool {
	return platform == "ios" || platform == "android"
}

// ---------------------------------------------------------------------------
// Bots
// ---------------------------------------------------------------------------

const botIDPool = 300

// botProfile is what ingest would see from one crawler. botTag runs it through
// the same botdetect checks, in the same order, as the SDK events handler.
type botProfile struct {
	browser  string
	verified bool
	ua       string
	asn      uint64
	screen   [2]int64
}

// stealthUA is stock Chrome, so only the network or the screen gives these away.
const stealthUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

var botProfiles = []botProfile{
	{"Googlebot", true, "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", 15169, [2]int64{1920, 1080}},
	{"Bingbot", true, "Mozilla/5.0 (compatible; bingbot/2.0; +http://www.bing.com/bingbot.htm)", 8075, [2]int64{1366, 768}},
	{"AhrefsBot", false, "Mozilla/5.0 (compatible; AhrefsBot/7.0; +http://ahrefs.com/robot/)", 16276, [2]int64{1920, 1080}},
	{"SemrushBot", false, "Mozilla/5.0 (compatible; SemrushBot/7~bl; +http://www.semrush.com/bot.html)", 24940, [2]int64{1920, 1080}},
	{"", false, stealthUA, 16509, [2]int64{1920, 1080}}, // scraper on a cloud network
	{"", false, stealthUA, 7922, [2]int64{800, 600}},    // headless Chrome's default screen, home network
}

func botTag(bp botProfile) (string, bool) {
	if reason, ok := botdetect.MatchUserAgent(bp.ua); ok {
		return reason, true
	}
	if reason, ok := botdetect.MatchASN(bp.asn); ok {
		return reason, true
	}
	return botdetect.MatchScreen(bp.screen[0], bp.screen[1])
}

// botCrawler is the crawler ingest names from bp's user agent, which it does
// only when the user agent is what tagged the bot.
func botCrawler(bp botProfile) (crawler.Agent, bool) {
	if _, ok := botdetect.MatchUserAgent(bp.ua); !ok {
		return crawler.Agent{}, false
	}
	return crawler.Match(bp.ua)
}

// crawl is a robot's short visit to the website, from start on: a few page
// views with a low $bot_score, $verified_bot for known crawlers, and no
// commerce activity. Its events have no ids yet.
func crawl(r *rand.Rand, shop *shelf, start time.Time) []event {
	bp := botProfiles[r.IntN(len(botProfiles))]
	geo := geoPool[weightedIndex(r, geoWeights)]
	distinctID := fmt.Sprintf("bot-%04d", r.IntN(botIDPool))

	props := map[string]any{
		"$platform":  "web",
		"$os":        "Linux",
		"$bot_score": 1 + r.IntN(28),
		"$mobile":    false,
		"$continent": geo.continent,
		"$country":   geo.country,
		"$region":    geo.region,
		"$city":      geo.city,
		"$timezone":  geo.timezone,
		"$latitude":  round5(geo.latitude),
		"$longitude": round5(geo.longitude),
	}
	props["$lib"], props["$sdkVersion"] = sdkLibs["web"], sdkVersions["web"]
	if bp.browser != "" {
		props["$browser"] = bp.browser
	}
	if bp.verified {
		props["$verified_bot"] = true
	}
	props["$screenWidth"], props["$screenHeight"] = bp.screen[0], bp.screen[1]
	if reason, ok := botTag(bp); ok {
		props["$bot"] = true
		props["$bot_reason"] = reason
	}
	if agent, ok := botCrawler(bp); ok {
		props["$crawler_category"] = string(agent.Category)
		if agent.Company != "" {
			props["$crawler_company"] = agent.Company
		}
	}

	occur := start

	n := 2 + r.IntN(4)
	sess := make([]event, 0, n)
	for i := range n {
		if i > 0 {
			occur = occur.Add(time.Duration(1+r.Int64N(8)) * time.Second)
		}
		p := shop.products[r.IntN(len(shop.products))]
		path := "/products/" + p.slug
		auto := copyProps(props)
		auto["$url"] = storeURL + path
		auto["$pageTitle"] = p.pageTitle()
		applyAttribution(auto)
		sess = append(sess, event{
			distinctID:       distinctID,
			kind:             "page_view",
			occurTime:        occur,
			autoProperties:   auto,
			customProperties: map[string]any{"page_type": pageType(path)},
		})
	}
	return sess
}
