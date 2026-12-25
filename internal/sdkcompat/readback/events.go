package readback

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/crawler"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkname"
	"github.com/pug-sh/pug/internal/useragent"
)

// EventRow is one stored event, as ReadEvents reads it.
type EventRow struct {
	EventID, Kind, DistinctID, SessionID string
	OccurTime                            time.Time
	// Cookieless reports a distinct ID the server derived for a visitor who refused consent. The
	// events table has no column for it: the ID's prefix is the one record of it.
	Cookieless bool
	Custom     map[string]chcol.Variant
	Auto       map[string]any // promoted columns merged back, as the read API shows them
}

const eventColumns = `event_id, kind, distinct_id, session_id, occur_time, custom_properties, auto_properties, ` +
	chq.EventsInsertPromotedColumns

// ReadEvents reads the project's stored events with the given IDs, keyed by each ID as given:
// ClickHouse answers a UUID in lowercase, whatever case the SDK sent it in, so an event asked for
// in two spellings is under both. An event not stored is missing from the map.
func ReadEvents(ctx context.Context, s Stores, ids []string) (map[string]EventRow, error) {
	out := make(map[string]EventRow, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	asked := make(map[string][]string, len(ids))
	for _, id := range ids {
		lower := strings.ToLower(id)
		if !slices.Contains(asked[lower], id) {
			asked[lower] = append(asked[lower], id)
		}
	}
	rows, err := s.CH.Query(ctx, `select `+eventColumns+` from events final where project_id = ? and event_id in ?`, s.ProjectID, ids)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var e EventRow
		var auto map[string]chcol.Variant
		var promoted chq.PromotedAutoRow
		dest := append([]any{&e.EventID, &e.Kind, &e.DistinctID, &e.SessionID, &e.OccurTime, &e.Custom, &auto}, promoted.ScanDest()...)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("read events: %w", err)
		}
		e.Cookieless = strings.HasPrefix(e.DistinctID, cookieless.IDPrefix)
		values := make(map[string]any, len(auto))
		for k, v := range auto {
			values[k] = v.Any()
		}
		e.Auto = promoted.MergeIntoAutoProperties(values)
		keys := asked[e.EventID]
		if len(keys) == 0 {
			keys = []string{e.EventID}
		}
		for _, k := range keys {
			out[k] = e
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	return out, nil
}

// serverOwned are the auto-properties the server sets whatever an SDK sent: geo from the client
// address, the bot tags a client may not set, and the two attribution deletes before deriving
// them again (attribution.StripServerOnly). The crawler properties, under
// autoprop.PropCrawlerPrefix, are the server's too.
var serverOwned = map[string]bool{
	geo.PropIP: true, geo.PropContinent: true, geo.PropCountry: true, geo.PropRegion: true, geo.PropCity: true,
	geo.PropPostalCode: true, geo.PropMetroCode: true, geo.PropLatitude: true, geo.PropLongitude: true,
	geo.PropTimezone: true,
	autoprop.PropBot: true, autoprop.PropBotReason: true, autoprop.PropBotScore: true, autoprop.PropVerifiedBot: true,
	attribution.PropReferrerDomain: true, attribution.PropChannel: true,
}

// ServerOwned reports whether the server sets auto-property k whatever the SDK sent, on an
// event sent with the private key or not, so neither the stores nor a read keep the value sent.
func ServerOwned(k string, private bool) bool {
	if strings.HasPrefix(k, autoprop.PropCrawlerPrefix) {
		return true
	}
	return serverOwned[k] && (!private || !clientLocation[k])
}

// clientLocation are the geo properties a private-key event keeps as sent: geo enrichment reads
// the client's address, which on a private-key request is the customer's backend, so it skips
// those events. Only $ip goes from every event.
var clientLocation = map[string]bool{
	geo.PropContinent: true, geo.PropCountry: true, geo.PropRegion: true, geo.PropCity: true,
	geo.PropPostalCode: true, geo.PropMetroCode: true, geo.PropLatitude: true, geo.PropLongitude: true,
	geo.PropTimezone: true,
}

// promoted are the auto-properties stored in a column of their own (comparePromoted).
var promoted = func() map[string]bool {
	m := map[string]bool{autoprop.PropMobile: true}
	for _, k := range chq.PromotedStringAutoProperties() {
		m[k] = true
	}
	return m
}()

// CompareEvent holds a stored event to the one the SDK sent, as captured, and returns each
// difference. Every time the replay sent moved by shift and lands at ClickHouse's millisecond,
// and every property sits in the Variant slot the events worker gives its kind. What the server
// owns is left out: its auto-properties, but the location a private-key event keeps
// (clientLocation), every auto-property of a crawler's request, and the identity of a cookieless
// event or a crawler's request, which the server derives.
func CompareEvent(ev expect.Event, row EventRow, shift time.Duration) []string {
	sent := ev.Msg
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	kind := str(sent, "kind")
	if row.Kind != kind {
		add("kind: want %q; stored %q", kind, row.Kind)
	}
	if at, ok := timestamp(sent, "occur_time"); ok {
		if w := moved(at, shift); !row.OccurTime.Equal(w) {
			add("occur_time: want %s; stored %s", timeWanted(at, w), stamp(row.OccurTime))
		}
	}
	isCrawler := kind == crawler.EventKind
	switch {
	case isCrawler:
		if !strings.HasPrefix(row.DistinctID, crawler.DistinctIDPrefix) {
			add("distinct_id: want a %s ID for a %s; stored %q", crawler.DistinctIDPrefix, crawler.EventKind, row.DistinctID)
		}
	case flag(sent, "cookieless"):
		if !row.Cookieless {
			add("distinct_id: want a %s ID for a cookieless event; stored %q", cookieless.IDPrefix, row.DistinctID)
		}
	default:
		if d := str(sent, "distinct_id"); row.DistinctID != d {
			add("distinct_id: want %q; stored %q", d, row.DistinctID)
		}
		// A UUID column answers in lowercase.
		if s := str(sent, "session_id"); !strings.EqualFold(row.SessionID, s) {
			add("session_id: want %q; stored %q", s, row.SessionID)
		}
	}

	custom := props(sent, "custom_properties")
	for _, k := range slices.Sorted(maps.Keys(custom)) {
		path := "custom_properties" + bracket(k)
		w, ok := wanted(custom[k], shift)
		if !ok {
			add("%s: sent a value of a kind no events worker stores", path)
			continue
		}
		v, has := row.Custom[k]
		switch {
		case !has:
			add("%s: want %s; stored none", path, w)
		case v.Type() != w.slot || !same(w.v, v.Any()):
			add("%s: want %s; stored %s %s", path, w, v.Type(), format(v.Any()))
		}
	}

	if isCrawler {
		return problems
	}
	auto := props(sent, "auto_properties")
	for _, k := range slices.Sorted(maps.Keys(auto)) {
		if ServerOwned(k, ev.Private) {
			continue
		}
		path := "auto_properties" + bracket(k)
		w, ok := wanted(auto[k], shift)
		if !ok {
			add("%s: sent a value of a kind no events worker stores", path)
			continue
		}
		// Ingest stores these two as strings, and an SDK's old name as its current one.
		if s, ok := columnString(auto[k]); ok && (k == autoprop.PropLib || k == autoprop.PropSDKVersion) {
			if k == autoprop.PropLib {
				s = sdkname.Lib(s)
			}
			w = value{slot: "String", v: s}
		}
		got, has := row.Auto[k]
		if s, ok := columnString(auto[k]); ok && promoted[k] && (k != autoprop.PropMobile || mobileBool(auto[k], s)) {
			if p := comparePromoted(k, s, got, has); p != "" {
				add("%s: %s", path, p)
			}
			continue
		}
		switch {
		case !has:
			add("%s: want %s; stored none", path, w)
		case slotOf(got) != w.slot || !same(w.v, got):
			add("%s: want %s; stored %s %s", path, w, slotOf(got), format(got))
		}
	}
	return problems
}

// columnString is a sent value as a promoted column stores it, the string autoprop.String makes
// of it. A timestamp or a duration has none: the events worker keeps it in auto_properties.
func columnString(pv protoreflect.Message) (string, bool) {
	od := pv.Descriptor().Oneofs().ByName("value")
	if od == nil {
		return "", false
	}
	fd := pv.WhichOneof(od)
	if fd == nil {
		return "", false
	}
	v := pv.Get(fd)
	switch fd.Name() {
	case "string_value":
		return v.String(), true
	case "int_value":
		return strconv.FormatInt(v.Int(), 10), true
	case "double_value":
		return strconv.FormatFloat(v.Float(), 'g', -1, 64), true
	case "bool_value":
		return strconv.FormatBool(v.Bool()), true
	}
	return "", false
}

// mobileBool reports whether ingest promotes $mobile, sent as pv whose column string is s, to
// its Bool column: from a bool, or a string parseBoolString in internal/core/clickhouse reads
// as one. Any other value stays in auto_properties as sent.
func mobileBool(pv protoreflect.Message, s string) bool {
	switch pv.WhichOneof(pv.Descriptor().Oneofs().ByName("value")).Name() {
	case "bool_value":
		return true
	case "string_value":
		return s == "true" || s == "1" || s == "false" || s == "0" || s == ""
	}
	return false
}

// comparePromoted holds a promoted property, sent as the column string s, to what the read
// merged back, and says how it differs. Ingest stores it as sent but for three rewrites: $locale
// normalized, an Apple or Android device code named (so any $device stored will do), and an
// empty value stored as none, which attribution may derive a value for. $mobile's Bool column
// is shown only when true, and ingest reads its strings "false" and "0" as false too
// (parseBoolString in internal/core/clickhouse), the form the browser SDK and the server's own
// user-agent parse both send.
func comparePromoted(k, s string, got any, has bool) string {
	switch k {
	case autoprop.PropMobile:
		if s == "" || s == "false" || s == "0" {
			return ""
		}
		s = "true"
	case attribution.PropLocale:
		s = attribution.NormalizeLocale(s)
	}
	switch {
	case s == "":
		return ""
	case !has:
		return fmt.Sprintf("want String %s; stored none", strconv.Quote(s))
	case k == useragent.PropDevice && got != "":
		return ""
	case got != s:
		return fmt.Sprintf("want String %s; stored %s %s", strconv.Quote(s), slotOf(got), format(got))
	}
	return ""
}

// value is a property as the events worker stores it: a Variant slot and the value in it.
type value struct {
	slot string
	v    any
	sent time.Time // a timestamp as the SDK sent it, before the replay moved it
}

func (w value) String() string {
	if t, ok := w.v.(time.Time); ok {
		return w.slot + " " + timeWanted(w.sent, t)
	}
	return w.slot + " " + format(w.v)
}

// wanted is how the events worker stores a sent common.v1.PropertyValue, its timestamp moved by
// shift. It mirrors propertyValueToVariant in internal/app/workers/events.
func wanted(pv protoreflect.Message, shift time.Duration) (value, bool) {
	od := pv.Descriptor().Oneofs().ByName("value")
	if od == nil {
		return value{}, false
	}
	fd := pv.WhichOneof(od)
	if fd == nil {
		return value{}, false
	}
	v := pv.Get(fd)
	switch fd.Name() {
	case "string_value":
		return value{slot: "String", v: v.String()}, true
	case "int_value":
		return value{slot: "Int64", v: v.Int()}, true
	case "double_value":
		return value{slot: "Float64", v: v.Float()}, true
	case "bool_value":
		return value{slot: "Bool", v: v.Bool()}, true
	case "timestamp_value":
		at := timeOf(v.Message())
		return value{slot: "DateTime64(3)", v: moved(at, shift), sent: at}, true
	case "duration_value":
		secs, nanos := secondsAndNanos(v.Message())
		return value{slot: "Float64", v: float64(secs) + float64(nanos)/1e9}, true
	}
	return value{}, false
}

// slotOf names the Variant slot a value read from auto_properties came from. A promoted column
// merged back reads as a String.
func slotOf(v any) string {
	switch v.(type) {
	case string:
		return "String"
	case int64:
		return "Int64"
	case float64:
		return "Float64"
	case bool:
		return "Bool"
	case time.Time:
		return "DateTime64(3)"
	}
	return fmt.Sprintf("%T", v)
}

func same(want, got any) bool {
	if w, ok := want.(time.Time); ok {
		g, ok := got.(time.Time)
		return ok && w.Equal(g)
	}
	switch got.(type) {
	case string, int64, float64, bool:
		return want == got
	}
	return false
}

func format(v any) string {
	switch x := v.(type) {
	case string:
		return strconv.Quote(x)
	case time.Time:
		return stamp(x)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	return fmt.Sprint(v)
}

// moved is where a sent time lands: shifted by the replay, at DateTime64(3)'s millisecond.
func moved(at time.Time, shift time.Duration) time.Time {
	return at.Add(shift).Truncate(time.Millisecond)
}

// timeWanted writes a wanted time, and the time sent when the two differ.
func timeWanted(sent, want time.Time) string {
	if sent.Equal(want) {
		return stamp(want)
	}
	return stamp(want) + " (sent " + stamp(sent) + ")"
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func bracket(key string) string { return "[" + strconv.Quote(key) + "]" }

// singular finds a field that is neither a list nor a map, by name: the capture's protos may
// predate a field, which then reads as unset.
func singular(m protoreflect.Message, name string) (protoreflect.FieldDescriptor, bool) {
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	return fd, fd != nil && !fd.IsList() && !fd.IsMap()
}

func str(m protoreflect.Message, name string) string {
	if fd, ok := singular(m, name); ok && fd.Kind() == protoreflect.StringKind {
		return m.Get(fd).String()
	}
	return ""
}

func flag(m protoreflect.Message, name string) bool {
	if fd, ok := singular(m, name); ok && fd.Kind() == protoreflect.BoolKind {
		return m.Get(fd).Bool()
	}
	return false
}

func timestamp(m protoreflect.Message, name string) (time.Time, bool) {
	fd, ok := singular(m, name)
	if !ok || fd.Message() == nil || !m.Has(fd) {
		return time.Time{}, false
	}
	return timeOf(m.Get(fd).Message()), true
}

// props reads a map<string, common.v1.PropertyValue>.
func props(m protoreflect.Message, name string) map[string]protoreflect.Message {
	out := map[string]protoreflect.Message{}
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil || !fd.IsMap() || fd.MapValue().Message() == nil {
		return out
	}
	m.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		out[k.String()] = v.Message()
		return true
	})
	return out
}

// timeOf reads a google.protobuf.Timestamp.
func timeOf(ts protoreflect.Message) time.Time {
	secs, nanos := secondsAndNanos(ts)
	return time.Unix(secs, nanos).UTC()
}

// secondsAndNanos reads a google.protobuf.Timestamp or Duration.
func secondsAndNanos(m protoreflect.Message) (int64, int64) {
	var secs, nanos int64
	if fd := m.Descriptor().Fields().ByName("seconds"); fd != nil {
		secs = m.Get(fd).Int()
	}
	if fd := m.Descriptor().Fields().ByName("nanos"); fd != nil {
		nanos = m.Get(fd).Int()
	}
	return secs, nanos
}
