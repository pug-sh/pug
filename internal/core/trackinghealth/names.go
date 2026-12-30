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
	commontrackinghealthv1 "github.com/pug-sh/pug/internal/gen/proto/common/trackinghealth/v1"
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
	"mcp_tool_called":        {"mcp_tool_call"},
	"mcp_tools_listed":       {"mcp_tools_list"},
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

// ownProperties are the properties of pug's own events, each by its event's name, a
// space and its letters.
var ownProperties = propertiesByLetters()

func propertiesByLetters() map[string]protoreflect.FieldDescriptor {
	properties := map[string]protoreflect.FieldDescriptor{}
	for kind, md := range wellKnown {
		for i := range md.Fields().Len() {
			f := md.Fields().Get(i)
			properties[kind+" "+letters(f.JSONName())] = f
		}
	}
	return properties
}

// rightSpellings are the spellings of those that are right, each after its event's name
// and a space: the one that pug's SDKs send, and the proto's.
func rightSpellings() []string {
	var names []string
	for property, f := range ownProperties {
		kind, _, _ := strings.Cut(property, " ")
		names = append(names, kind+" "+f.JSONName(), kind+" "+string(f.Name()))
	}
	slices.Sort(names)
	return slices.Compact(names)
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
	return ownProperties[kind+" "+letters(property)]
}

// otherName is an event that came under another name than pug's own.
type otherName struct {
	kind     string
	visitors int64
	last     time.Time
	// events is how many came under it, ownEvents how many under pug's own name, and
	// twins how many of events have one of those from the same visitor on the same day.
	events, ownEvents, twins int64
}

// duplicate reports whether the same visitors sent as much under pug's own name on
// the same days, so that each action probably comes under both. With fewer twins,
// dropping n would lose the rest: a browser's purchase is missing for everyone who
// blocks its tracking, and a server's order_completed is not.
func (n otherName) duplicate() bool { return 10*n.twins >= 9*n.events }

// otherSpelling is a property of one of pug's own events that came spelled another
// way.
type otherSpelling struct {
	kind, property string
	last           time.Time
}

// nonstandardNamesCheck reports names and spellings, in their order.
func nonstandardNamesCheck(names []otherName, spellings []otherSpelling) *healthv1.TrackingCheck {
	details := &commontrackinghealthv1.NonstandardNameDetails{}
	for _, n := range names {
		details.SetEvents(append(details.GetEvents(), commontrackinghealthv1.NonstandardEventName_builder{
			EventKind:           proto.String(n.kind),
			WellKnownEventKind:  proto.String(ownName(n.kind)),
			EventCount:          proto.Int64(n.events),
			VisitorCount:        proto.Int64(n.visitors),
			WellKnownEventCount: proto.Int64(n.ownEvents),
			Duplicate:           proto.Bool(n.duplicate()),
			LastEventTime:       timestamppb.New(n.last),
		}.Build()))
	}
	for _, s := range spellings {
		details.SetProperties(append(details.GetProperties(), commontrackinghealthv1.NonstandardPropertyName_builder{
			EventKind:     proto.String(s.kind),
			Name:          proto.String(cleanName(s.property)),
			WellKnownName: proto.String(ownProperty(s.kind, s.property).JSONName()),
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
// way.
func (r reader) nonstandardNames(ctx context.Context) (*healthv1.TrackingCheck, error) {
	names, err := r.otherKinds(ctx)
	if err != nil {
		return nil, err
	}
	if len(names) > 0 {
		if err := r.countNames(ctx, names); err != nil {
			return nil, err
		}
	}
	spellings, err := r.otherSpellings(ctx)
	if err != nil {
		return nil, err
	}
	return nonstandardNamesCheck(names, spellings), nil
}

// notReplaced leaves out a name that pug's own replaced: that last came at own_last,
// minSilence or more after the name's last. It goes into the statement with the limit,
// or what was replaced would use that up.
func notReplaced() chq.Condition {
	return chq.RawCond("own_last < last + toIntervalSecond(?)", int64(minSilence/time.Second))
}

// otherKinds lists the events that people sent in the window under another name than
// pug's own, less those that its own replaced: maxNames at most, those that the most
// visitors sent first. It leaves their counts to countNames. It reads the events, since
// event_names can't tell a bot's from people's.
func (r reader) otherKinds(ctx context.Context) ([]otherName, error) {
	spellings := slices.Sorted(maps.Keys(ownNames))
	own := make([]string, len(spellings))
	for i, name := range spellings {
		own[i] = ownNames[name]
	}
	sent := chq.NewQuery().
		Select("kind", "uniq(distinct_id) AS visitors", "max(occur_time) AS last").
		SelectExpr("transform("+lettersOf("kind")+", ?, ?, '') AS own", spellings, own).
		From("events").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Gte("occur_time", r.from),
			chq.Lt("occur_time", r.to),
			chq.BotFilter(false, ""),
			chq.In(lettersOf("kind"), spellings),
		).
		GroupBy("kind")
	names := chq.NewQuery().
		Select("*", "maxIf(last, kind = own) OVER (PARTITION BY own) AS own_last").
		From("sent")
	query, args, err := chq.NewQuery().
		With("sent", sent).
		With("names", names).
		Select("kind", "visitors", "last").
		From("names").
		Where(chq.RawCond("kind != own"), notReplaced()).
		OrderBy("visitors DESC", "kind").
		Limit(maxNames).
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
	var out []otherName
	for rows.Next() {
		var n otherName
		var visitors uint64
		if err := rows.Scan(&n.kind, &visitors, &n.last); err != nil {
			return nil, fmt.Errorf("scan an event under another name: %w", err)
		}
		n.visitors = int64(visitors)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the events under another name: %w", err)
	}
	return out, nil
}

// eachName reads sentUnder's rows with one for each of their names.
const eachName = "sent ARRAY JOIN names AS name, counts AS n, own_counts AS own_n"

// sentUnder reads what each of the project's visitors sent from from to r.to under
// each of kinds and under pug's own name for it, on each day of the zone: names
// are kinds, and the other arrays are in their order. A bot is no visitor.
func (r reader) sentUnder(kinds []string, zone string, from time.Time) *chq.Query {
	own := make([]string, len(kinds))
	for i, kind := range kinds {
		own[i] = ownName(kind)
	}
	const counts = "sumForEach(arrayMap(name -> kind = name, ?))"
	return chq.NewQuery().
		Select("distinct_id").
		SelectExpr("toInt32(toDate(occur_time, ?)) AS day", zone).
		SelectExpr("? AS names", kinds).
		SelectExpr(counts+" AS counts", kinds).
		SelectExpr(counts+" AS own_counts", own).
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

// countNames adds to each of names what people sent in the window under it and under
// pug's own name for it.
func (r reader) countNames(ctx context.Context, names []otherName) error {
	kinds := make([]string, len(names))
	for i, n := range names {
		kinds[i] = n.kind
	}
	query, args, err := chq.NewQuery().
		With("sent", r.sentUnder(kinds, "UTC", r.from)).
		Select("name", "sum(n)", "sum(own_n)", "sum(least(n, own_n))").
		From(eachName).
		GroupBy("name").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return fmt.Errorf("build the query of what came under each name: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read what came under each name: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var events, ownEvents, twins uint64
		if err := rows.Scan(&kind, &events, &ownEvents, &twins); err != nil {
			return fmt.Errorf("scan what came under a name: %w", err)
		}
		n := &names[slices.Index(kinds, kind)]
		n.events, n.ownEvents, n.twins = int64(events), int64(ownEvents), int64(twins)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read what came under each name: %w", err)
	}
	return nil
}

// otherSpellings lists the properties of pug's own events that came in the window
// spelled another way, less those that a right spelling replaced: maxNames at most, the
// latest first. It goes by the project's property names. They are kept by month, so a
// count of them would hold what came before the window, and they hold bots' as well.
func (r reader) otherSpellings(ctx context.Context) ([]otherSpelling, error) {
	sent := chq.NewQuery().
		Select("kind", "key").
		SelectExpr("concat(kind, ' ', key) IN ? AS is_right", rightSpellings()).
		// A clock that runs ahead would make its name the latest, and a right one the
		// replacement of what still comes.
		SelectExpr("least(max(last_seen), ?) AS last", r.to).
		From("property_keys_event_monthly").
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Eq("map_type", "custom"),
			chq.In("kind", slices.Sorted(maps.Keys(wellKnown))),
			// A clock that runs months ahead would keep a name here for as long.
			chq.RawCond("month BETWEEN toYYYYMM(?, 'UTC') AND toYYYYMM(?, 'UTC')", r.from.UTC(), r.to.UTC()),
			chq.Gte("last_seen", r.from),
			chq.In("concat(kind, ' ', "+lettersOf("key")+")", slices.Sorted(maps.Keys(ownProperties))),
		).
		GroupBy("kind", "key")
	names := chq.NewQuery().
		Select("*", "maxIf(last, is_right) OVER (PARTITION BY kind, "+lettersOf("key")+") AS own_last").
		From("sent")
	query, args, err := chq.NewQuery().
		With("sent", sent).
		With("names", names).
		Select("kind", "key", "last").
		From("names").
		Where(chq.RawCond("NOT is_right"), notReplaced()).
		OrderBy("last DESC", "kind", "key").
		Limit(maxNames).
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
	for rows.Next() {
		var s otherSpelling
		if err := rows.Scan(&s.kind, &s.property, &s.last); err != nil {
			return nil, fmt.Errorf("scan a well-known event's property: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the well-known events' properties: %w", err)
	}
	return out, nil
}
