package trackinghealth

import (
	"context"
	"fmt"
	"time"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
)

const (
	// wholeAddress matches a value that is an email address and nothing else.
	wholeAddress = `^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`
	// urlAddress matches an email address in a URL, its @ raw or encoded.
	urlAddress = `[A-Za-z0-9._%+-]+(?:@|%40)[A-Za-z0-9.-]+\.[A-Za-z]{2,}`
	// clickTextKinds are the kinds whose text property is a clicked element's
	// text, as pug-web sends it.
	clickTextKinds = "('click', 'dead_click')"
)

// reader runs the checks' reads, each under readMaxMemory. They read events
// without FINAL, so a copy of an event that hasn't merged away yet counts
// twice, as it does in every count of raw events.
type reader struct {
	ch *chdb.Conn
}

// milli binds t as the epoch milliseconds ClickHouse compares occur_time with.
const milli = "fromUnixTimestamp64Milli(toInt64(?), 'UTC')"

// dated holds every read of the project's events dated over [from, to).
func dated(projectID string, from, to time.Time, more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("project_id", projectID),
		chq.Gte("occur_time", from.UTC()),
		chq.Lt("occur_time", to.UTC()),
	}, more...)
}

// oldBrowserSDK returns the versions of the web events without $platform over
// [from, to), the most events first, at most maxRows, and the events of every
// version. A crawler request isn't a browser's, and carries no $platform.
func (r reader) oldBrowserSDK(ctx context.Context, projectID string, from, to time.Time) ([]versionCount, found, error) {
	versions := chq.NewQuery().
		Select(
			"ifNull(CAST(auto_properties['$sdkVersion'] AS Nullable(String)), '') AS version",
			"count() AS events",
			"min(occur_time) AS first",
			"max(occur_time) AS last",
		).
		From("events").
		Where(dated(projectID, from, to,
			chq.Eq("platform", ""),
			chq.RawCond("startsWith(url, 'http')"),
			chq.Neq("kind", "crawler_request"),
		)...).
		GroupBy("version")
	query, args, err := chq.NewQuery().
		With("versions", versions).
		Select("version", "events", "first", "last",
			"sum(events) OVER ()", "min(first) OVER ()", "max(last) OVER ()").
		From("versions").
		OrderBy("events DESC", "version").
		Limit(maxRows).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, found{}, fmt.Errorf("build the old browser SDK query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, found{}, fmt.Errorf("read the web events without $platform: %w", err)
	}
	defer rows.Close()
	var out []versionCount
	var total found
	for rows.Next() {
		var v versionCount
		var events, all uint64
		if err := rows.Scan(&v.version, &events, &v.first, &v.last, &all, &total.first, &total.last); err != nil {
			return nil, found{}, fmt.Errorf("scan a version's web events: %w", err)
		}
		v.events, total.events = int64(events), int64(all)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, found{}, fmt.Errorf("read the web events without $platform: %w", err)
	}
	return out, total, nil
}

// emailAddresses returns the places in the events dated over [from, to) that
// held an email address: a custom property's value, a click's text, or a page's
// URL. It counts the addresses in ClickHouse, lowercased and with an encoded @
// decoded, and returns none of them. Only a String value can be an address, so
// it reads no other variant, and it reads property names only of events with
// an @ in a value or the URL.
func (r reader) emailAddresses(ctx context.Context, projectID string, from, to time.Time) (addressReads, error) {
	isClickText := "kind IN " + clickTextKinds + " AND kv.1 = 'text'"
	hits := chq.NewQuery().
		Select("event_id", "occur_time").
		SelectExpr("arrayJoin(arrayConcat("+
			"arrayMap(kv -> tuple(if("+isClickText+", 'click_text', 'property'), if("+isClickText+", '', kv.1), lower(kv.2)), "+
			"arrayFilter(kv -> position(kv.2, '@') > 0 AND match(kv.2, ?), "+
			"arrayMap(kv -> tuple(kv.1, ifNull(variantElement(kv.2, 'String'), '')), "+
			"arrayZip(mapKeys(custom_properties), mapValues(custom_properties))))), "+
			"if(match(url, ?), [tuple('url', '', lower(replaceAll(extract(url, ?), '%40', '@')))], []))) AS hit",
			wholeAddress, urlAddress, urlAddress).
		From("events").
		Where(dated(projectID, from, to,
			chq.RawCond("(arrayExists(v -> position(ifNull(variantElement(v, 'String'), ''), '@') > 0, mapValues(custom_properties)) "+
				"OR position(url, '@') > 0 OR position(url, '%40') > 0)"),
		)...)
	// The grand total is the grouping set (), whose place is ''.
	places := chq.NewQuery().
		Select(
			"tupleElement(hit, 1) AS place",
			"tupleElement(hit, 2) AS name",
			"uniqExact(event_id) AS events",
			"uniqExact(tupleElement(hit, 3)) AS addresses",
			"min(occur_time) AS first",
			"max(occur_time) AS last",
		).
		From("hits").
		GroupBy("GROUPING SETS ((place, name), ())")
	query, args, err := chq.NewQuery().
		With("hits", hits).
		With("places", places).
		Select("place", "name", "events", "addresses", "first", "last",
			"max(if(place = '', 0, addresses)) OVER ()").
		From("places").
		OrderBy("place = '' DESC", "events DESC", "place", "name").
		Limit(maxRows + 1).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return addressReads{}, fmt.Errorf("build the email address query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return addressReads{}, fmt.Errorf("read the email addresses in events: %w", err)
	}
	defer rows.Close()
	var out addressReads
	for rows.Next() {
		var place, name string
		var events, addresses, most uint64
		var f found
		if err := rows.Scan(&place, &name, &events, &addresses, &f.first, &f.last, &most); err != nil {
			return addressReads{}, fmt.Errorf("scan a place's email addresses: %w", err)
		}
		f.events, out.most = int64(events), int64(most)
		if place == "" {
			out.all = f
			continue
		}
		out.places = append(out.places, addressPlace{
			kind:         placeKind(place),
			propertyName: name,
			addresses:    int64(addresses),
			found:        f,
		})
	}
	if err := rows.Err(); err != nil {
		return addressReads{}, fmt.Errorf("read the email addresses in events: %w", err)
	}
	return out, nil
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

// clocksAhead returns the project's days in loc of the events dated over
// [from, to), each with its events ahead, and every event dated from from on,
// later than to included, that is ahead: dated aheadBy or more after it
// arrived.
func (r reader) clocksAhead(ctx context.Context, projectID string, from, to time.Time, loc *time.Location) (aheadReads, error) {
	ahead := fmt.Sprintf("occur_time >= insert_time + toIntervalSecond(%d)", int64(aheadBy/time.Second))
	query, args, err := chq.NewQuery().
		SelectExpr("toStartOfDay(occur_time, ?) AS day", loc.String()).
		SelectExpr("countIf(occur_time < "+milli+") AS events", to.UnixMilli()).
		SelectExpr("countIf(occur_time < "+milli+" AND "+ahead+") AS ahead", to.UnixMilli()).
		SelectExpr("countIf(occur_time >= "+milli+" AND "+ahead+") AS future", to.UnixMilli()).
		Select("minIf(occur_time, "+ahead+")", "maxIf(occur_time, "+ahead+")").
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Gte("occur_time", from.UTC()),
		).
		GroupBy("day").
		OrderBy("day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return aheadReads{}, fmt.Errorf("build the clocks ahead query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return aheadReads{}, fmt.Errorf("read the events ahead of their arrival: %w", err)
	}
	defer rows.Close()
	var out aheadReads
	for rows.Next() {
		var d day
		var events, inWindow, future uint64
		var first, last time.Time
		if err := rows.Scan(&d.start, &events, &inWindow, &future, &first, &last); err != nil {
			return aheadReads{}, fmt.Errorf("scan a day's events ahead: %w", err)
		}
		d.events, d.ahead = int64(events), int64(inWindow)
		if d.events > 0 {
			out.days = append(out.days, d)
		}
		out.future += int64(future)
		if n := int64(inWindow + future); n > 0 {
			if out.ahead.events == 0 || first.Before(out.ahead.first) {
				out.ahead.first = first
			}
			if last.After(out.ahead.last) {
				out.ahead.last = last
			}
			out.ahead.events += n
		}
	}
	if err := rows.Err(); err != nil {
		return aheadReads{}, fmt.Errorf("read the events ahead of their arrival: %w", err)
	}
	return out, nil
}

// beforeProject returns the project's events dated before created, over all
// time.
func (r reader) beforeProject(ctx context.Context, projectID string, created time.Time) (found, error) {
	query, args, err := chq.NewQuery().
		Select("count()", "min(occur_time)", "max(occur_time)").
		From("events").
		Where(
			chq.Eq("project_id", projectID),
			chq.Lt("occur_time", created.UTC()),
		).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return found{}, fmt.Errorf("build the events before project query: %w", err)
	}
	var events uint64
	var f found
	if err := r.ch.QueryRow(ctx, query, args...).Scan(&events, &f.first, &f.last); err != nil {
		return found{}, fmt.Errorf("read the events dated before the project: %w", err)
	}
	if events == 0 {
		return found{}, nil
	}
	f.events = int64(events)
	return f, nil
}
