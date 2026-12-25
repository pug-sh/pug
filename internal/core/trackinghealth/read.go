package trackinghealth

import (
	"context"
	"fmt"
	"time"

	"github.com/pug-sh/pug/internal/autoprop"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// wholeAddress matches a value that is an email address and nothing else.
	wholeAddress = `^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`
	// urlAddress matches each email address in a decoded, lowercased URL. An
	// address can hold a %, which it leaves out: in a URL encoded twice, what comes
	// before the address is still encoded, and one address behind two paths would
	// read as two.
	urlAddress = `[a-z0-9._+-]+@[a-z0-9.-]+\.[a-z]{2,}`
)

// reader runs the checks' reads of the project's events, each under
// readMaxMemory; [from, to) is the window. They read events without FINAL, so a
// copy of an event that hasn't merged away yet counts twice, as it does in every
// count of raw events. Distinct counts use uniq, whose memory has a limit: it is
// exact for the few that a check's thresholds ask about.
type reader struct {
	ch       *chdb.Conn
	releases releaseReader // nil on a server that names no new versions
	project  Project
	from, to time.Time
}

// inWindow holds a read to the project's events dated in the window.
func (r reader) inWindow(more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("project_id", r.project.ID),
		chq.Gte("occur_time", r.from),
		chq.Lt("occur_time", r.to),
	}, more...)
}

// oldBrowserSDK checks the window for web events of the pug-web releases that
// send no $platform. A server's SDK can report a page at the same version, but
// names itself in $lib, which those releases don't send.
func (r reader) oldBrowserSDK(ctx context.Context) (*healthv1.TrackingCheck, error) {
	version := chq.PropertyExpr(autoprop.PropSDKVersion)
	query, args, err := chq.NewQuery().
		Select(version+" AS version", "count() AS events", "min(occur_time)", "max(occur_time)").
		From("events").
		Where(r.inWindow(
			chq.Eq("platform", ""),
			chq.RawCond("startsWith(url, 'http')"),
			chq.In(version, browserVersionsWithoutPlatform),
			chq.Eq(chq.PropertyExpr(autoprop.PropLib), ""),
		)...).
		GroupBy("version").
		OrderBy("events DESC", "version").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of web events without $platform: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the web events without $platform: %w", err)
	}
	defer rows.Close()
	var versions []versionCount
	for rows.Next() {
		var v versionCount
		var events uint64
		if err := rows.Scan(&v.version, &events, &v.first, &v.last); err != nil {
			return nil, fmt.Errorf("scan a version's web events: %w", err)
		}
		v.events = int64(events)
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the web events without $platform: %w", err)
	}
	return oldBrowserSDKCheck(versions), nil
}

// emailAddresses checks the window for places that held an email address: a
// custom property's value, a click's text, or a page's URL. It compares the
// addresses in ClickHouse, lowercased, and reads none of them.
func (r reader) emailAddresses(ctx context.Context) (*healthv1.TrackingCheck, error) {
	// What each event with an @ holds, as (place, name, addresses), and the
	// registrable domain of its page. A dead_click repeats its click's text, cut
	// shorter, so it would turn one address into two.
	texts := chq.NewQuery().
		Select("occur_time", "cutToFirstSignificantSubdomain(lower(url)) AS site").
		SelectExpr("arrayPushBack("+
			"arrayMap(kv -> tuple(if(kind = 'click' AND kv.1 = 'text', 'click_text', 'property'), kv.1, [lower(kv.2)]), "+
			"arrayFilter(kv -> match(kv.2, ?) AND NOT (kind = 'dead_click' AND kv.1 = 'text'), "+
			"arrayZip(mapKeys(custom_properties), arrayMap(v -> ifNull(v, ''), custom_properties.values.String)))), "+
			"tuple('url', '', extractAll(lower(decodeURLComponent(url)), ?))) AS places",
			wholeAddress, urlAddress).
		From("events").
		Where(r.inWindow(chq.RawCond("(arrayExists(v -> position(ifNull(v, ''), '@') > 0, custom_properties.values.String) " +
			"OR position(url, '@') > 0 OR position(url, '%40') > 0)"))...)
	// The places that hold an address, numbered within their event: (place, name,
	// addresses, number). An address at the registrable domain of its event's page
	// is the site's own, and any other is external.
	hits := chq.NewQuery().
		Select(
			"occur_time",
			"arrayFilter(p -> notEmpty(p.3), places) AS held",
			"arrayJoin(arrayMap((p, n) -> tuple(p.1, p.2, p.3, n), held, arrayEnumerate(held))) AS hit",
			"arrayFilter(a -> cutToFirstSignificantSubdomain(concat('https://', splitByChar('@', a)[2])) != site, hit.3) AS external",
		).
		From("texts")
	places := chq.NewQuery().
		Select(
			"hit.1 AS place",
			"hit.2 AS name",
			"count() AS events",
			"countIf(hit.4 = 1) AS first_hits",
			"uniqArray(hit.3) AS addresses",
			"uniqArray(external) AS external_addresses",
			"maxIf(occur_time, notEmpty(external)) AS last_external",
			"min(occur_time) AS first",
			"max(occur_time) AS last",
		).
		From("hits").
		GroupBy("place", "name")
	// The totals are over every place, so an event with addresses in two counts
	// once, at its first.
	query, args, err := chq.NewQuery().
		With("texts", texts).
		With("hits", hits).
		With("places", places).
		Select("place", "name", "events", "addresses", "external_addresses", "last_external",
			"sum(first_hits) OVER ()", "min(first) OVER ()", "max(last) OVER ()").
		From("places").
		OrderBy(fmt.Sprintf("external_addresses >= %d DESC", peopleAddresses), "events DESC", "place", "name").
		Limit(maxPlaces).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the email address query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the email addresses in events: %w", err)
	}
	defer rows.Close()
	var out []addressPlace
	var all found
	for rows.Next() {
		var p addressPlace
		var place string
		var events, addresses, external, total uint64
		if err := rows.Scan(&place, &p.propertyName, &events, &addresses, &external, &p.lastExternal, &total, &all.first, &all.last); err != nil {
			return nil, fmt.Errorf("scan a place's email addresses: %w", err)
		}
		p.kind, p.events, p.addresses, p.external = placeKind(place), int64(events), int64(addresses), int64(external)
		all.events = int64(total)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the email addresses in events: %w", err)
	}
	return emailAddressCheck(out, all), nil
}

// placeKind maps the email read's name for a place to its kind.
func placeKind(place string) healthv1.EmailAddressPlaceKind {
	switch place {
	case "property":
		return healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_PROPERTY
	case "click_text":
		return healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_CLICK_TEXT
	case "url":
		return healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_URL
	}
	return healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_UNSPECIFIED
}

// clocksAhead checks the events dated from the window's start on, later than its
// end included, for those dated aheadBy or more after they arrived. It counts
// them by the project's days.
func (r reader) clocksAhead(ctx context.Context) (*healthv1.TrackingCheck, error) {
	loc, err := tzx.Load(r.project.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load the project's timezone: %w", err)
	}
	beforeEnd := chq.Lt("occur_time", r.to)
	dated := chq.NewQuery().
		Select("distinct_id", "occur_time",
			fmt.Sprintf("occur_time >= insert_time + toIntervalSecond(%d) AS is_ahead", int64(aheadBy/time.Second))).
		SelectExpr(beforeEnd.SQL()+" AS in_window", beforeEnd.Args()...).
		From("events").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Gte("occur_time", r.from),
		)
	query, args, err := chq.NewQuery().
		With("dated", dated).
		SelectExpr("toStartOfDay(occur_time, ?) AS day", loc.String()).
		Select(
			"countIf(in_window)",
			"countIf(in_window AND is_ahead)",
			"uniqIf(distinct_id, in_window AND is_ahead)",
			"countIf(is_ahead AND NOT in_window)",
			"minIf(occur_time, is_ahead)",
			"maxIf(occur_time, is_ahead)",
		).
		From("dated").
		GroupBy("day").
		OrderBy("day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of events ahead of their arrival: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the events ahead of their arrival: %w", err)
	}
	defer rows.Close()
	var out aheadReads
	for rows.Next() {
		var d day
		var events, ahead, visitors, future uint64
		var f found
		if err := rows.Scan(&d.start, &events, &ahead, &visitors, &future, &f.first, &f.last); err != nil {
			return nil, fmt.Errorf("scan a day's events ahead: %w", err)
		}
		d.events, d.ahead, d.visitorsAhead = int64(events), int64(ahead), int64(visitors)
		out.days = append(out.days, d)
		out.future += int64(future)
		f.events = int64(ahead + future)
		out.ahead.add(f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the events ahead of their arrival: %w", err)
	}
	return clocksAheadCheck(out, r.from), nil
}

// beforeProject checks for events dated before the project was created, over
// all time.
func (r reader) beforeProject(ctx context.Context) (*healthv1.TrackingCheck, error) {
	query, args, err := chq.NewQuery().
		Select("count()", "min(occur_time)", "max(occur_time)").
		From("events").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Lt("occur_time", r.project.CreateTime),
		).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of events before the project: %w", err)
	}
	var events uint64
	var before found
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&events, &before.first, &before.last); err != nil {
		return nil, fmt.Errorf("read the events dated before the project: %w", err)
	}
	before.events = int64(events)
	return beforeProjectCheck(before, r.project.CreateTime), nil
}
