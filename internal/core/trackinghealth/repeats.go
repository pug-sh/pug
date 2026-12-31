package trackinghealth

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/autoprop"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/releases"
	commontrackinghealthv1 "github.com/pug-sh/pug/internal/gen/proto/common/trackinghealth/v1"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// firstVersionWithoutRepeats is the browser SDK's first release that sends a page view only when the page changed.
	// versionsWithRepeats holds every release before it.
	firstVersionWithoutRepeats = "0.1.16"

	// repeatWithin is how soon after a page view another one of the same page is a repeat. Later, someone may have
	// loaded the page again.
	repeatWithin = 10 * time.Second

	// siteDays is how many of the project's days a site is judged by, today included. One with too few page views in
	// them is judged by as many more of the window's as it takes.
	siteDays = 7
	// siteMinPageViews and siteMinVisitors are the fewest a site needs to be judged.
	siteMinPageViews = 50
	siteMinVisitors  = 10
	// A site is listed when one in repeatsOneIn of its page views or more are repeats, from siteMinRepeaters visitors or
	// more: fewer can be one team's habit.
	repeatsOneIn     = 10
	siteMinRepeaters = 5

	// latestPageViews is how many of a site's latest page views tell whether it was updated.
	latestPageViews = 20
	// maxJudgedSites is the most sites the check judges, and maxSites the most it lists.
	maxJudgedSites = 100
	maxSites       = 20
)

// versionsWithRepeats are the browser SDK's releases that send a page view whenever a site writes its address again,
// which many routers do right after they changed it.
var versionsWithRepeats = []string{
	"0.0.1", "0.0.2", "0.0.3", "0.0.4",
	"0.1.0", "0.1.1", "0.1.2", "0.1.3", "0.1.4", "0.1.5", "0.1.6", "0.1.7",
	"0.1.8", "0.1.9", "0.1.10", "0.1.11", "0.1.12", "0.1.13", "0.1.14", "0.1.15",
}

// viewedSite is a host that people viewed pages on, and what they did in the days it is judged by, which begin at start.
type viewedSite struct {
	host                string
	start               time.Time
	pageViews, visitors int64
	// repeats are the page views that repeat the one before, and repeaters how many visitors sent them.
	repeats   found
	repeaters int64
	// oldRepeats is how many of the repeats versionsWithRepeats sent. oldVersion sent the most of those, and version the
	// most of the others: "" for anything but a browser SDK.
	oldRepeats          int64
	oldVersion, version string
}

func (s viewedSite) judged() bool {
	return s.pageViews >= siteMinPageViews && s.visitors >= siteMinVisitors
}

func (s viewedSite) listed() bool {
	return s.judged() && repeatsOneIn*s.repeats.events >= s.pageViews && s.repeaters >= siteMinRepeaters
}

func (s viewedSite) share() float64 { return float64(s.repeats.events) / float64(s.pageViews) }

// repeatedPageViewsCheck judges sites. People sent pageViews page views from any site in the window.
func repeatedPageViewsCheck(pageViews int64, sites []viewedSite) *healthv1.TrackingCheck {
	var judged int64
	var listed []viewedSite
	for _, s := range sites {
		if s.judged() {
			judged++
		}
		if s.listed() {
			listed = append(listed, s)
		}
	}
	slices.SortFunc(listed, func(a, b viewedSite) int {
		return cmp.Or(cmp.Compare(b.share(), a.share()), cmp.Compare(b.pageViews, a.pageViews), cmp.Compare(a.host, b.host))
	})
	details := commontrackinghealthv1.RepeatedPageViewDetails_builder{
		JudgedSiteCount:   proto.Int64(judged),
		PageViewCount:     proto.Int64(pageViews),
		FirstFixedVersion: proto.String(firstVersionWithoutRepeats),
	}.Build()
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	if len(listed) > 0 {
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	var all found
	for _, s := range listed[:min(len(listed), maxSites)] {
		all.add(s.repeats)
		// During an update both kinds of release send repeats, and the update is still what helps the most.
		old, version := 2*s.oldRepeats >= s.repeats.events, s.version
		if old {
			state, version = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN, s.oldVersion
		}
		details.SetSites(append(details.GetSites(), commontrackinghealthv1.RepeatedPageViewSite_builder{
			Hostname:           proto.String(s.host),
			PageViewCount:      proto.Int64(s.pageViews),
			RepeatCount:        proto.Int64(s.repeats.events),
			StartTime:          timestamppb.New(s.start),
			BrowserSdkVersion:  proto.String(cleanName(version)),
			BeforeFixedVersion: proto.Bool(old),
		}.Build()))
	}
	c := healthv1.TrackingCheck_builder{State: state.Enum(), RepeatedPageViews: details}.Build()
	all.set(c)
	return c
}

// repeatedPageViews checks the project's sites for page views that repeat the one before.
func (r reader) repeatedPageViews(ctx context.Context) (*healthv1.TrackingCheck, error) {
	pageViews, sites, err := r.sitesToJudge(ctx)
	if err != nil {
		return nil, err
	}
	if len(sites) > 0 {
		if err := r.countRepeats(ctx, sites); err != nil {
			return nil, err
		}
	}
	return repeatedPageViewsCheck(pageViews, sites), nil
}

// siteHost is the host that a page view belongs to. A DNS name may end in a dot, and is the same name without it.
const siteHost = "trimRight(lower(hostname), '.')"

// sitesToJudge returns how many page views people sent from any site in the window, and the sites that had enough of
// them, each with the start of the days it is judged by: maxJudgedSites at most, those with the most page views. It
// leaves the rest to countRepeats, since a page view's release costs more to read than all this for the whole window.
func (r reader) sitesToJudge(ctx context.Context) (int64, []viewedSite, error) {
	loc, err := tzx.Load(r.project.Timezone)
	if err != nil {
		return 0, nil, fmt.Errorf("load the project's timezone: %w", err)
	}
	days := chq.NewQuery().
		Select(siteHost+" AS host").
		SelectExpr("toStartOfDay(occur_time, ?) AS day", loc.String()).
		// countRepeats leaves out the copies that haven't merged away yet, so they can't make up a site's minimum here either.
		Select("count() AS page_views", fmt.Sprintf("uniqUpTo(%d)(event_id) AS own_views", siteMinPageViews), "uniqState(distinct_id) AS visitors").
		From("events").
		Where(r.inWindow(chq.Eq("kind", "page_view"), chq.Neq("hostname", ""), chq.BotFilter(false, ""))...).
		GroupBy("host", "day")
	// What a site had from each day on.
	const since = " OVER (PARTITION BY host ORDER BY day DESC)"
	sums := chq.NewQuery().
		Select("host", "day", "page_views",
			fmt.Sprintf("sum(own_views)%s >= %d AND uniqMerge(visitors)%s >= %d AS enough", since, siteMinPageViews, since, siteMinVisitors)).
		From("days")
	query, args, err := chq.NewQuery().
		With("days", days).
		With("sums", sums).
		Select("host", "maxOrNullIf(day, enough) AS start", "sum(sum(page_views)) OVER ()").
		From("sums").
		GroupBy("host").
		OrderBy("sum(page_views) DESC", "host").
		// Each site that had enough, however many aren't on the public web, and one row for all others, which has the total too.
		LimitBy(1, "if(start IS NULL, '', host)").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return 0, nil, fmt.Errorf("build the query of the sites' page views: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return 0, nil, fmt.Errorf("read the sites' page views: %w", err)
	}
	defer rows.Close()
	y, m, d := r.to.In(loc).Date()
	week := tzx.DayStart(loc, y, m, d-(siteDays-1))
	var pageViews uint64
	var sites []viewedSite
	for rows.Next() {
		var host string
		var start *time.Time
		if err := rows.Scan(&host, &start, &pageViews); err != nil {
			return 0, nil, fmt.Errorf("scan a site's page views: %w", err)
		}
		if start == nil || len(sites) == maxJudgedSites || !releases.OnPublicWeb(host) {
			continue
		}
		s := viewedSite{host: host, start: week}
		if start.Before(week) {
			s.start = *start
		}
		if s.start.Before(r.from) { // The window holds only the end of its first day.
			s.start = r.from
		}
		sites = append(sites, s)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("read the sites' page views: %w", err)
	}
	return int64(pageViews), sites, nil
}

// hashRoute matches the route in a URL's fragment, as /about in #/about?tab=2 or #!/about. The browser SDK takes the
// same for a page. Any other fragment is a place on the page.
const hashRoute = `^!?(/[^?#]*)`

// countRepeats adds to each of sites what people did in the days it is judged by. Once most of a site's latest page views
// come from a release that counts each page once, it leaves out those of versionsWithRepeats, so that an update shows
// within days.
func (r reader) countRepeats(ctx context.Context, sites []viewedSite) error {
	hosts, starts, first := make([]string, len(sites)), make([]int64, len(sites)), r.to
	for i, s := range sites {
		hosts[i], starts[i] = s.host, s.start.UnixMilli()
		if s.start.Before(first) {
			first = s.start
		}
	}
	views := chq.NewQuery().
		Select(siteHost+" AS host", "occur_time", "event_id", "distinct_id", "cityHash64(distinct_id, session_id) AS visit").
		// The query is part of a page here, though the SDK never counts a change of it: a site can load a page for each. A
		// hash, since whole URLs in the window function take over a kilobyte for each page view.
		SelectExpr("cityHash64(trimRight(pathname, '/'), queryString(cutFragment(url)), trimRight(extract(fragment(url), ?), '/')) AS page", hashRoute).
		// The browser SDK sends $lib since 0.1.10. No other SDK without it sends a page's whole URL, which a host comes from.
		Select(fmt.Sprintf("if(%s IN ('', 'sdk-browser'), %s, '') AS version", chq.PropertyExpr(autoprop.PropLib), chq.PropertyExpr(autoprop.PropSDKVersion))).
		SelectExpr("version IN ? AS is_old", versionsWithRepeats).
		From("events").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Gte("occur_time", first),
			chq.Lt("occur_time", r.to),
			chq.Eq("kind", "page_view"),
			chq.BotFilter(false, ""),
			chq.In(siteHost, hosts),
			chq.RawCond("toUnixTimestamp64Milli(occur_time) >= transform("+siteHost+", ?, ?, 0)", hosts, starts),
		)
	// The page view before, in the same visit to the same site. A copy of an event that hasn't merged away yet comes right
	// after it, and is no page view of its own.
	const before = " OVER (PARTITION BY host, visit ORDER BY occur_time, event_id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW)"
	steps := chq.NewQuery().
		Select("*",
			"lagInFrame(event_id)"+before+" = event_id AS is_copy",
			fmt.Sprintf("lagInFrame(page)%s = page AND occur_time < lagInFrame(occur_time)%s + toIntervalSecond(%d) AS is_repeat",
				before, before, int64(repeatWithin/time.Second))).
		From("views")
	versions := chq.NewQuery().
		Select("host", "version", "is_old",
			"count() AS page_views",
			"uniqState(distinct_id) AS visitors",
			"countIf(is_repeat) AS repeats",
			"uniqStateIf(distinct_id, is_repeat) AS repeaters",
			"minOrNullIf(occur_time, is_repeat) AS first_repeat",
			"maxOrNullIf(occur_time, is_repeat) AS last_repeat",
			fmt.Sprintf("groupArraySortedState(%d)((-toUnixTimestamp64Milli(occur_time), version != '' AND NOT is_old)) AS latest", latestPageViews)).
		From("steps").
		Where(chq.RawCond("NOT is_copy")).
		GroupBy("host", "version", "is_old")
	updates := chq.NewQuery().
		Select("*", fmt.Sprintf("arrayCount(v -> v.2, groupArraySortedMerge(%d)(latest) OVER (PARTITION BY host)) > %d AS is_updated",
			latestPageViews, latestPageViews/2)).
		From("versions")
	query, args, err := chq.NewQuery().
		With("views", views).
		With("steps", steps).
		With("versions", versions).
		With("updates", updates).
		Select("host", "sum(page_views)", "uniqMerge(visitors)", "sum(repeats)", "uniqMerge(repeaters)", "min(first_repeat)", "max(last_repeat)",
			"sumIf(repeats, is_old)", "argMaxIf(version, (repeats, version), is_old)", "argMaxIf(version, (repeats, version), NOT is_old)").
		From("updates").
		Where(chq.RawCond("NOT (is_old AND is_updated)")).
		GroupBy("host").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return fmt.Errorf("build the query of repeated page views: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read the repeated page views: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s viewedSite
		var pageViews, visitors, repeats, repeaters, oldRepeats uint64
		var firstRepeat, lastRepeat *time.Time
		if err := rows.Scan(&s.host, &pageViews, &visitors, &repeats, &repeaters, &firstRepeat, &lastRepeat, &oldRepeats, &s.oldVersion, &s.version); err != nil {
			return fmt.Errorf("scan a site's repeated page views: %w", err)
		}
		s.pageViews, s.visitors, s.repeaters, s.oldRepeats = int64(pageViews), int64(visitors), int64(repeaters), int64(oldRepeats)
		if repeats > 0 {
			s.repeats = found{events: int64(repeats), first: *firstRepeat, last: *lastRepeat}
		}
		i := slices.Index(hosts, s.host)
		s.start = sites[i].start
		sites[i] = s
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the repeated page views: %w", err)
	}
	return nil
}
