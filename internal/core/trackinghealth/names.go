package trackinghealth

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/wellknown"
)

// maxNames is the most events, and the most properties, that the names check
// returns.
const maxNames = 20

// wellKnown are pug's own events, by their names.
var wellKnown = wellknown.Events()

// otherNames are names that other tools give the action of one of pug's own
// events, by that event: what Google Analytics, Segment or PostHog calls it, and
// plain variants of those. A name that can mean something else isn't among them:
// the item of Google's view_item needn't be a product.
var otherNames = map[string][]string{
	"add_to_cart":            {"added_to_cart", "product_added"},
	"app_backgrounded":       {"application_backgrounded"},
	"app_crashed":            {"application_crashed"},
	"app_foregrounded":       {"application_foregrounded"},
	"app_install":            {"app_installed", "application_installed", "first_open"},
	"app_open":               {"app_opened", "application_opened"},
	"app_update":             {"app_updated", "application_updated"},
	"cart_viewed":            {"view_cart"},
	"checkout_started":       {"begin_checkout"},
	"file_downloaded":        {"file_download"},
	"notification_clicked":   {"notification_open", "push_notification_tapped"},
	"notification_dismissed": {"notification_dismiss"},
	"notification_received":  {"notification_receive", "push_notification_received"},
	"order_refunded":         {"refund"},
	"page_view":              {"page_viewed"},
	"purchase":               {"order_completed", "purchased"},
	"remove_from_cart":       {"product_removed", "removed_from_cart"},
	"screen_view":            {"screen_viewed"},
	"search":                 {"searched"},
	"share":                  {"shared"},
	"signin":                 {"logged_in", "login", "signed_in", "user_logged_in", "user_signed_in"},
	"signout":                {"logged_out", "logout", "signed_out", "user_logged_out", "user_signed_out"},
	"signup":                 {"signed_up", "user_signed_up"},
	"subscription_canceled":  {"subscription_cancelled"},
	"video_completed":        {"video_complete", "video_playback_completed"},
	"video_pause":            {"video_playback_paused"},
	"video_started":          {"video_playback_started", "video_start"},
	"wishlist_added":         {"add_to_wishlist", "product_added_to_wishlist"},
	"wishlist_removed":       {"product_removed_from_wishlist"},
}

// sentByBrowser are the events that a site's own may share the letters of and
// mean something else: pug-web sends these for every click, scroll and form, and
// a site's own Click is usually one certain button's.
var sentByBrowser = []string{"click", "rage_click", "dead_click", "scroll", "form_start", "form_submit"}

// ownNames is pug's own name for an event by the letters of each name it goes by.
var ownNames = ownNamesByLetters()

func ownNamesByLetters() map[string]string {
	names := map[string]string{}
	for kind := range wellKnown {
		if !slices.Contains(sentByBrowser, kind) {
			names[letters(kind)] = kind
		}
	}
	for own, others := range otherNames {
		for _, name := range others {
			names[letters(name)] = own
		}
	}
	return names
}

// propertyLetters are the letters of every property of pug's own events, sorted.
var propertyLetters = lettersOfProperties()

func lettersOfProperties() []string {
	var all []string
	for _, md := range wellKnown {
		for i := range md.Fields().Len() {
			all = append(all, letters(md.Fields().Get(i).JSONName()))
		}
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// separators matches what can stand between the words of a name.
const separators = `[_. -]`

var separator = regexp.MustCompile(separators)

// letters is name in lower case and without separators, which all spellings of a
// name have in common: page_view, PageView and page-view.
func letters(name string) string {
	return strings.ToLower(separator.ReplaceAllString(name, ""))
}

// lettersOf is the SQL of an expression's letters. It leaves the case of what
// isn't ASCII, which no name of pug's own holds.
func lettersOf(expr string) string {
	return "replaceRegexpAll(lower(" + expr + "), '" + separators + "', '')"
}

// ownName is pug's own name for an event that came as kind. It is "" when pug has
// none, and when kind is that name already.
func ownName(kind string) string {
	if _, found := wellKnown[kind]; found {
		return ""
	}
	return ownNames[letters(kind)]
}

// ownProperty is the property of pug's own event kind that property spells, right
// or not, and nil for none.
func ownProperty(kind, property string) protoreflect.FieldDescriptor {
	md, found := wellKnown[kind]
	if !found {
		return nil
	}
	for i := range md.Fields().Len() {
		if f := md.Fields().Get(i); letters(f.JSONName()) == letters(property) {
			return f
		}
	}
	return nil
}

// otherName is an event that came under another name than pug's own.
type otherName struct {
	kind             string
	events, visitors int64
	// ownEvents is how many came under pug's own name, and twins how many of
	// events have one of those from the same visitor on the same day.
	ownEvents, twins int64
	last, ownLast    time.Time
}

// duplicate reports whether the same actions come under both names. With fewer
// twins, dropping n would lose the rest: a browser's purchase is missing for
// everyone who blocks its tracking, and a server's order_completed is not.
func (n otherName) duplicate() bool { return 10*n.twins >= 9*n.events }

// otherSpelling is a property of one of pug's own events that came spelled
// another way than own, which is how pug's SDKs send it.
type otherSpelling struct {
	kind, property, own string
	last, ownLast       time.Time
}

// replaced reports whether pug's own name went on after another one that last
// came at last.
func replaced(last, ownLast time.Time) bool { return ownLast.Sub(last) >= minSilence }

// nonstandardNamesCheck reports names and spellings in their order, maxNames of
// each at most, less those that pug's own name replaced.
func nonstandardNamesCheck(names []otherName, spellings []otherSpelling) *healthv1.TrackingCheck {
	names = slices.DeleteFunc(names, func(n otherName) bool { return replaced(n.last, n.ownLast) })
	spellings = slices.DeleteFunc(spellings, func(s otherSpelling) bool { return replaced(s.last, s.ownLast) })
	details := &healthv1.NonstandardNameDetails{}
	for _, n := range names[:min(len(names), maxNames)] {
		details.SetEvents(append(details.GetEvents(), healthv1.NonstandardEventName_builder{
			EventKind:           proto.String(n.kind),
			WellKnownEventKind:  proto.String(ownName(n.kind)),
			EventCount:          proto.Int64(n.events),
			VisitorCount:        proto.Int64(n.visitors),
			WellKnownEventCount: proto.Int64(n.ownEvents),
			Duplicate:           proto.Bool(n.duplicate()),
			LastEventTime:       timestamppb.New(n.last),
		}.Build()))
	}
	for _, s := range spellings[:min(len(spellings), maxNames)] {
		details.SetProperties(append(details.GetProperties(), healthv1.NonstandardPropertyName_builder{
			EventKind:     proto.String(s.kind),
			Name:          proto.String(cleanName(s.property)),
			WellKnownName: proto.String(s.own),
			LastEventTime: timestamppb.New(s.last),
		}.Build()))
	}
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	if len(names)+len(spellings) > 0 {
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	return healthv1.TrackingCheck_builder{State: state.Enum(), NonstandardNames: details}.Build()
}

// nonstandardNames checks the window for events that came under another name than
// pug's own, and for properties of pug's own events that came spelled another
// way. It reads events only once a project has sent one under another name.
func (r reader) nonstandardNames(ctx context.Context) (*healthv1.TrackingCheck, error) {
	kinds, err := r.otherKinds(ctx)
	if err != nil {
		return nil, err
	}
	var names []otherName
	if len(kinds) > 0 {
		if names, err = r.countNames(ctx, kinds); err != nil {
			return nil, err
		}
	}
	spellings, err := r.otherSpellings(ctx)
	if err != nil {
		return nil, err
	}
	return nonstandardNamesCheck(names, spellings), nil
}

// otherKinds lists the events that came since the window's start under another
// name than pug's own, the most sent first. It goes by the project's event names,
// which hold bots' events and those dated after r.to as well. It lists twice as
// many as the check returns, since some may have been replaced.
func (r reader) otherKinds(ctx context.Context) ([]string, error) {
	names := chq.NewQuery().
		Select("kind", "countMerge(event_count) AS events", "maxMerge(last_seen) AS last").
		From("event_names").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.In(lettersOf("kind"), slices.Sorted(maps.Keys(ownNames))),
			chq.RawCond("NOT has(?, kind)", slices.Sorted(maps.Keys(wellKnown))),
		).
		GroupBy("kind")
	query, args, err := chq.NewQuery().
		With("names", names).
		Select("kind").
		From("names").
		Where(chq.Gte("last", r.from)).
		OrderBy("events DESC", "kind").
		Limit(2 * maxNames).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of events under another name: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the events under another name: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return nil, fmt.Errorf("scan an event under another name: %w", err)
		}
		out = append(out, kind)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the events under another name: %w", err)
	}
	return out, nil
}

// eachName reads sentUnder's rows with one for each of their names.
const eachName = "sent ARRAY JOIN names AS name, counts AS n, own_counts AS own_n, lasts AS last, own_lasts AS own_last"

// sentUnder reads what each of the project's visitors sent from from to r.to under
// each of kinds and under pug's own name for it, on each day of the zone: names
// are kinds, and the other arrays are in their order. A bot is no visitor.
func (r reader) sentUnder(kinds []string, zone string, from time.Time) *chq.Query {
	own := make([]string, len(kinds))
	for i, kind := range kinds {
		own[i] = ownName(kind)
	}
	const (
		counts = "sumForEach(arrayMap(name -> kind = name, ?))"
		lasts  = "maxForEach(arrayMap(name -> if(kind = name, occur_time, toDateTime64(0, 3)), ?))"
	)
	return chq.NewQuery().
		Select("distinct_id").
		SelectExpr("toInt32(toDate(occur_time, ?)) AS day", zone).
		SelectExpr("? AS names", kinds).
		SelectExpr(counts+" AS counts", kinds).
		SelectExpr(counts+" AS own_counts", own).
		SelectExpr(lasts+" AS lasts", kinds).
		SelectExpr(lasts+" AS own_lasts", own).
		From("events").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Gte("occur_time", from),
			chq.Lt("occur_time", r.to),
			chq.BotFilter(false, ""),
			chq.In("kind", slices.Concat(kinds, own)),
		).
		GroupBy("distinct_id", "day")
}

// countNames counts what people sent in the window under each of kinds and under
// pug's own name for it, those that the most visitors sent first.
func (r reader) countNames(ctx context.Context, kinds []string) ([]otherName, error) {
	query, args, err := chq.NewQuery().
		With("sent", r.sentUnder(kinds, "UTC", r.from)).
		Select(
			"name", "sum(n) AS events", "uniqIf(distinct_id, n > 0) AS visitors",
			"sum(own_n)", "sum(least(n, own_n))", "max(last)", "max(own_last)",
		).
		From(eachName).
		GroupBy("name").
		Having("events > 0").
		OrderBy("visitors DESC", "name").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of what came under each name: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read what came under each name: %w", err)
	}
	defer rows.Close()
	var out []otherName
	for rows.Next() {
		var n otherName
		var events, visitors, ownEvents, twins uint64
		if err := rows.Scan(&n.kind, &events, &visitors, &ownEvents, &twins, &n.last, &n.ownLast); err != nil {
			return nil, fmt.Errorf("scan what came under a name: %w", err)
		}
		n.events, n.visitors, n.ownEvents, n.twins = int64(events), int64(visitors), int64(ownEvents), int64(twins)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read what came under each name: %w", err)
	}
	return out, nil
}

// otherSpellings lists the properties of pug's own events that came in the window
// spelled another way, those on the most events first. It goes by the project's
// property names, which are kept by month and hold bots' events as well.
func (r reader) otherSpellings(ctx context.Context) ([]otherSpelling, error) {
	query, args, err := chq.NewQuery().
		Select("kind", "key", "max(last_seen)").
		From("property_keys_event_monthly").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Eq("map_type", "custom"),
			chq.In("kind", slices.Sorted(maps.Keys(wellKnown))),
			// A clock that runs months ahead would keep a name here for as long.
			chq.RawCond("month BETWEEN toYYYYMM(?, 'UTC') AND toYYYYMM(?, 'UTC')", r.from.UTC(), r.to.UTC()),
			chq.Gte("last_seen", r.from),
			chq.In(lettersOf("key"), propertyLetters),
		).
		GroupBy("kind", "key").
		OrderBy("sum(event_count) DESC", "kind", "key").
		Limit(1000).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of the well-known events' properties: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the well-known events' properties: %w", err)
	}
	defer rows.Close()
	var out []otherSpelling
	ownLast := map[[2]string]time.Time{} // by event and property
	for rows.Next() {
		var kind, key string
		var last time.Time
		if err := rows.Scan(&kind, &key, &last); err != nil {
			return nil, fmt.Errorf("scan a well-known event's property: %w", err)
		}
		if last.After(r.to) {
			last = r.to
		}
		f := ownProperty(kind, key)
		if f == nil { // it has the letters of another event's property
			continue
		}
		own := f.JSONName()
		if key != own && key != string(f.Name()) {
			out = append(out, otherSpelling{kind: kind, property: key, own: own, last: last})
		} else if last.After(ownLast[[2]string{kind, own}]) {
			ownLast[[2]string{kind, own}] = last
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the well-known events' properties: %w", err)
	}
	for i, s := range out {
		out[i].ownLast = ownLast[[2]string{s.kind, s.own}]
	}
	return out, nil
}
