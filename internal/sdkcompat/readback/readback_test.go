package readback_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/structpb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkcompat/readback"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const (
	eventID   = "0d9b7a8e-1c1f-4c55-9a0e-5f1d6c2b3a41"
	sessionID = "8b1f5e2a-3c4d-4e5f-8a9b-0c1d2e3f4a5b"
	sentAt    = `"occurTime":"2026-12-07T10:00:00.123456Z"`
	shift     = 49 * time.Hour
)

// stored is when the replay's event lands: sent plus the shift, at ClickHouse's millisecond.
var stored = time.Date(2026, 12, 9, 11, 0, 0, 123_000_000, time.UTC)

var eventMD = eventsv1.File_sdk_events_v1_events_proto.Messages().ByName("Event")

// sent decodes an Event the way the replay decodes a captured request: with the capture's
// protos, into a dynamic message. fields go inside the event's braces.
func sent(t *testing.T, fields string) *dynamicpb.Message {
	t.Helper()
	m := dynamicpb.NewMessage(eventMD)
	if err := protojson.Unmarshal([]byte("{"+fields+"}"), m); err != nil {
		t.Fatalf("decode the sent event: %v", err)
	}
	return m
}

func person(extra string) string {
	return `"eventId":"` + eventID + `","kind":"$pageview","distinctId":"u1","sessionId":"` + sessionID + `",` + sentAt + extra
}

func row() readback.EventRow {
	return readback.EventRow{EventID: eventID, Kind: "$pageview", DistinctID: "u1", SessionID: sessionID, OccurTime: stored}
}

// want holds problems to one part of each wanted problem, in order.
func want(t *testing.T, problems, parts []string) {
	t.Helper()
	if len(problems) != len(parts) {
		t.Errorf("problems = %q, want %d: %q", problems, len(parts), parts)
		return
	}
	for i, p := range parts {
		if !strings.Contains(problems[i], p) {
			t.Errorf("problem %d = %q, want it to contain %q", i, problems[i], p)
		}
	}
}

func TestCompareEventTypes(t *testing.T) {
	event := sent(t, person(`,"customProperties":{
		"s":{"stringValue":"pro"},
		"i":{"intValue":"9007199254740993"},
		"d":{"doubleValue":2.5},
		"b":{"boolValue":true},
		"t":{"timestampValue":"2026-12-07T10:00:00.123456Z"},
		"dur":{"durationValue":"90.500s"}}`))
	asSent := func() map[string]chcol.Variant {
		return map[string]chcol.Variant{
			"s":   chcol.NewVariantWithType("pro", "String"),
			"i":   chcol.NewVariantWithType(int64(9007199254740993), "Int64"),
			"d":   chcol.NewVariantWithType(2.5, "Float64"),
			"b":   chcol.NewVariantWithType(true, "Bool"),
			"t":   chcol.NewVariantWithType(stored, "DateTime64(3)"),
			"dur": chcol.NewVariantWithType(90.5, "Float64"),
		}
	}
	cases := []struct {
		name   string
		change func(map[string]chcol.Variant)
		want   []string
	}{
		{"every kind as sent", func(map[string]chcol.Variant) {}, nil},
		{"an int stored as Float64", func(m map[string]chcol.Variant) {
			m["i"] = chcol.NewVariantWithType(float64(9007199254740993), "Float64")
		}, []string{`custom_properties["i"]: want Int64 9007199254740993; stored Float64 `}},
		{"an int one off", func(m map[string]chcol.Variant) {
			m["i"] = chcol.NewVariantWithType(int64(9007199254740992), "Int64")
		}, []string{`custom_properties["i"]: want Int64 9007199254740993; stored Int64 9007199254740992`}},
		{"a timestamp the replay didn't move", func(m map[string]chcol.Variant) {
			m["t"] = chcol.NewVariantWithType(stored.Add(-shift), "DateTime64(3)")
		}, []string{`custom_properties["t"]: want DateTime64(3) 2026-12-09T11:00:00.123Z (sent 2026-12-07T10:00:00.123456Z); stored DateTime64(3) 2026-12-07T10:00:00.123Z`}},
		{"a duration stored whole", func(m map[string]chcol.Variant) {
			m["dur"] = chcol.NewVariantWithType(int64(90), "Int64")
		}, []string{`custom_properties["dur"]: want Float64 90.5; stored Int64 90`}},
		{"a bool stored as a string", func(m map[string]chcol.Variant) {
			m["b"] = chcol.NewVariantWithType("true", "String")
		}, []string{`custom_properties["b"]: want Bool true; stored String "true"`}},
		{"a property gone", func(m map[string]chcol.Variant) { delete(m, "s") },
			[]string{`custom_properties["s"]: want String "pro"; stored none`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := row()
			r.Custom = asSent()
			tc.change(r.Custom)
			want(t, readback.CompareEvent(expect.Event{Msg: event}, r, shift), tc.want)
		})
	}
}

func TestCompareEventIdentity(t *testing.T) {
	cookieless := `"eventId":"` + eventID + `","kind":"$pageview","cookieless":true,` + sentAt
	crawler := `"eventId":"` + eventID + `","kind":"crawler_request",` + sentAt
	cases := []struct {
		name   string
		event  string
		change func(*readback.EventRow)
		want   []string
	}{
		{"as sent", person(""), func(*readback.EventRow) {}, nil},
		{"another kind", person(""), func(r *readback.EventRow) { r.Kind = "$screen" },
			[]string{`kind: want "$pageview"; stored "$screen"`}},
		{"a time the replay didn't move", person(""), func(r *readback.EventRow) { r.OccurTime = stored.Add(-shift) },
			[]string{`occur_time: want 2026-12-09T11:00:00.123Z (sent 2026-12-07T10:00:00.123456Z); stored 2026-12-07T10:00:00.123Z`}},
		{"another distinct ID", person(""), func(r *readback.EventRow) { r.DistinctID = "u2" },
			[]string{`distinct_id: want "u1"; stored "u2"`}},
		{"another session", person(""), func(r *readback.EventRow) { r.SessionID = "00000000-0000-0000-0000-000000000000" },
			[]string{`session_id: want "` + sessionID + `"; stored "00000000-0000-0000-0000-000000000000"`}},
		{"a session sent in capitals", strings.Replace(person(""), sessionID, strings.ToUpper(sessionID), 1),
			func(*readback.EventRow) {}, nil},
		{"cookieless", cookieless, func(r *readback.EventRow) {
			r.DistinctID, r.Cookieless, r.SessionID = "cookieless-3f9a", true, "5a0e6f1d-0c2b-4b3a-9e1c-1f0d9b7a8e4c"
		}, nil},
		{"cookieless, stored as a person", cookieless, func(*readback.EventRow) {},
			[]string{`distinct_id: want a cookieless- ID for a cookieless event; stored "u1"`}},
		{"a crawler's request", crawler, func(r *readback.EventRow) {
			r.Kind, r.DistinctID, r.SessionID = "crawler_request", "crawler-gptbot", "00000000-0000-0000-0000-000000000000"
		}, nil},
		{"a crawler's request, stored as a person", crawler, func(r *readback.EventRow) { r.Kind = "crawler_request" },
			[]string{`distinct_id: want a crawler- ID for a crawler_request; stored "u1"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := row()
			tc.change(&r)
			want(t, readback.CompareEvent(expect.Event{Msg: sent(t, tc.event)}, r, shift), tc.want)
		})
	}
}

func TestCompareEventAuto(t *testing.T) {
	const auto = `,"autoProperties":{
		"$ip":{"stringValue":"203.0.113.9"},
		"$country":{"stringValue":"FR"},
		"$bot":{"boolValue":true},
		"$bot_reason":{"stringValue":"app"},
		"$crawler_company":{"stringValue":"app"},
		"$channel":{"stringValue":"paid"},
		"$platform":{"stringValue":"web"},
		"$pathname":{"stringValue":""},
		"$screenWidth":{"intValue":"1280"}}`
	// Ingest overwrote geo, re-derived $channel, dropped the bot keys a client may not set,
	// and stored an empty promoted string as no value at all.
	asStored := func() map[string]any {
		return map[string]any{"$platform": "web", "$screenWidth": int64(1280), "$country": "US", "$channel": "direct"}
	}
	// $mobile as a string, the way the browser SDK and the server's user-agent parse both send it.
	// Ingest reads "false", "0" and "" as false, which its Bool column stores as no value at all.
	mobile := func(v string) string {
		return `,"autoProperties":{"$mobile":{"stringValue":"` + v + `"}}`
	}
	cases := []struct {
		name   string
		event  string
		change func(map[string]any)
		want   []string
	}{
		{"keys the server owns", person(auto), func(map[string]any) {}, nil},
		{"a promoted key changed", person(auto), func(m map[string]any) { m["$platform"] = "Web" },
			[]string{`auto_properties["$platform"]: want String "web"; stored String "Web"`}},
		{"a promoted key gone", person(auto), func(m map[string]any) { delete(m, "$platform") },
			[]string{`auto_properties["$platform"]: want String "web"; stored none`}},
		{"another key changed", person(auto), func(m map[string]any) { m["$screenWidth"] = int64(1024) },
			[]string{`auto_properties["$screenWidth"]: want Int64 1280; stored Int64 1024`}},
		{"another key stored as a string", person(auto), func(m map[string]any) { m["$screenWidth"] = "1280" },
			[]string{`auto_properties["$screenWidth"]: want Int64 1280; stored String "1280"`}},
		{"$mobile false, as a string", person(mobile("false")), func(map[string]any) {}, nil},
		{"$mobile false, as 0", person(mobile("0")), func(map[string]any) {}, nil},
		{"$mobile true, gone", person(mobile("true")), func(map[string]any) {},
			[]string{`auto_properties["$mobile"]: want String "true"; stored none`}},
		{"a crawler's request", `"eventId":"` + eventID + `","kind":"crawler_request",` + sentAt + auto,
			func(m map[string]any) { clear(m) }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := row()
			if strings.Contains(tc.event, "crawler_request") {
				r.Kind, r.DistinctID = "crawler_request", "crawler-gptbot"
			}
			r.Auto = asStored()
			tc.change(r.Auto)
			want(t, readback.CompareEvent(expect.Event{Msg: sent(t, tc.event)}, r, shift), tc.want)
		})
	}
}

// A promoted value is stored as sent, as its column's string, except where ingest rewrites it:
// $locale normalized, a device code named, and an empty value stored as none. A private-key
// event keeps the location it was sent with, since geo enrichment reads the client's address.
// $lib and $sdkVersion have no column, but ingest rewrites them too.
func TestCompareEventPromotedValues(t *testing.T) {
	props := func(kv ...string) string {
		parts := make([]string, 0, len(kv)/2)
		for i := 0; i < len(kv); i += 2 {
			parts = append(parts, `"`+kv[i]+`":`+kv[i+1])
		}
		return `,"autoProperties":{` + strings.Join(parts, ",") + `}`
	}
	cases := []struct {
		name    string
		private bool
		sent    string
		stored  map[string]any
		want    []string
	}{
		{"a Bool sent for a string column", false, props("$platform", `{"boolValue":false}`), map[string]any{"$platform": "false"}, nil},
		{"a Bool false for a string column, gone", false, props("$platform", `{"boolValue":false}`), map[string]any{},
			[]string{`auto_properties["$platform"]: want String "false"; stored none`}},
		{"an Int sent for a string column", false, props("$os", `{"intValue":"7"}`), map[string]any{"$os": "7"}, nil},
		{"a whitespace $locale", false, props("$locale", `{"stringValue":"   "}`), map[string]any{}, nil},
		{"a $locale normalized", false, props("$locale", `{"stringValue":"en_us"}`), map[string]any{"$locale": "en-US"}, nil},
		{"an SDK's old $lib renamed", false, props("$lib", `{"stringValue":"pug-go"}`), map[string]any{"$lib": "sdk-go"}, nil},
		{"an SDK's old $lib kept", false, props("$lib", `{"stringValue":"pug-go"}`), map[string]any{"$lib": "pug-go"},
			[]string{`auto_properties["$lib"]: want String "sdk-go"; stored String "pug-go"`}},
		{"a number $sdkVersion", false, props("$sdkVersion", `{"intValue":"2"}`), map[string]any{"$sdkVersion": "2"}, nil},
		{"a $locale gone", false, props("$locale", `{"stringValue":"en_us"}`), map[string]any{},
			[]string{`auto_properties["$locale"]: want String "en-US"; stored none`}},
		{"a device code named", false, props("$device", `{"stringValue":"iPhone15,2"}`, "$os", `{"stringValue":"iOS"}`),
			map[string]any{"$device": "iPhone 14 Pro", "$os": "iOS"}, nil},
		{"a public-key location overwritten", false, props("$country", `{"stringValue":"FR"}`), map[string]any{"$country": "US"}, nil},
		{"a private-key location kept", true, props("$country", `{"stringValue":"FR"}`, "$ip", `{"stringValue":"203.0.113.9"}`),
			map[string]any{"$country": "FR"}, nil},
		{"a private-key location changed", true, props("$country", `{"stringValue":"FR"}`), map[string]any{"$country": "US"},
			[]string{`auto_properties["$country"]: want String "FR"; stored String "US"`}},
		{"a private-key location gone", true, props("$timezone", `{"stringValue":"Europe/Paris"}`), map[string]any{},
			[]string{`auto_properties["$timezone"]: want String "Europe/Paris"; stored none`}},
		// Ingest promotes $mobile only from a bool or a string it reads as one; any other value
		// stays in auto_properties as sent.
		{"a $mobile string 1, promoted", false, props("$mobile", `{"stringValue":"1"}`), map[string]any{"$mobile": "true"}, nil},
		{"a $mobile string ingest reads as no bool, kept", false, props("$mobile", `{"stringValue":"yes"}`), map[string]any{"$mobile": "yes"}, nil},
		{"a $mobile string ingest reads as no bool, made a bool", false, props("$mobile", `{"stringValue":"yes"}`), map[string]any{"$mobile": "true"},
			[]string{`auto_properties["$mobile"]: want String "yes"; stored String "true"`}},
		{"a $mobile Int, kept", false, props("$mobile", `{"intValue":"1"}`), map[string]any{"$mobile": int64(1)}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := row()
			r.Auto = tc.stored
			want(t, readback.CompareEvent(expect.Event{Msg: sent(t, person(tc.sent)), Private: tc.private}, r, shift), tc.want)
		})
	}
}

// insertEvent writes one event row the way the events worker does.
func insertEvent(t *testing.T, conn driver.Conn, project, id, distinct, session string, custom, auto map[string]chcol.Variant, promoted chq.PromotedAutoRow) {
	t.Helper()
	batch, err := conn.PrepareBatch(context.Background(), chq.EventsInsertStmt)
	if err != nil {
		t.Fatalf("prepare the insert: %v", err)
	}
	args := append([]any{id, project, distinct, "$pageview", auto, custom}, promoted.AppendArgs()...)
	if err := batch.Append(append(args, stored, session)...); err != nil {
		t.Fatalf("append the event: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("insert the event: %v", err)
	}
}

func insertProfile(t *testing.T, conn driver.Conn, project, externalID, properties string, deleted uint8) {
	t.Helper()
	now := time.Now().UTC()
	if err := conn.Exec(context.Background(),
		`insert into profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time) values (?, ?, ?, ?, ?, ?, ?, ?)`,
		project+"-"+externalID, project, externalID, properties, deleted, now, now, now); err != nil {
		t.Fatalf("insert profile %s: %v", externalID, err)
	}
}

func TestReadStores(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	ch := testutil.SetupClickHouse(t)
	const project, other = "p_readback", "p_other"
	const cookielessID = "5a0e6f1d-0c2b-4b3a-9e1c-1f0d9b7a8e4c"
	stores := readback.Stores{CH: ch.Conn, ProjectID: project}

	insertEvent(t, ch.Conn, project, eventID, "u1", sessionID,
		map[string]chcol.Variant{
			"seats": chcol.NewVariantWithType(int64(9007199254740993), "Int64"),
			"at":    chcol.NewVariantWithType(stored, "DateTime64(3)"),
		},
		map[string]chcol.Variant{"$screenWidth": chcol.NewVariantWithType(int64(1280), "Int64")},
		chq.PromotedAutoRow{Platform: "web"})
	insertEvent(t, ch.Conn, project, cookielessID, "cookieless-3f9a", sessionID, nil, nil, chq.PromotedAutoRow{})
	const elsewhere = "9c8b7a6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
	insertEvent(t, ch.Conn, other, elsewhere, "u1", sessionID, nil, nil, chq.PromotedAutoRow{})

	// An SDK may send an event ID in capitals, and separate batches may spell one ID both ways;
	// ClickHouse answers a UUID in lowercase.
	asked := strings.ToUpper(eventID)
	events, err := readback.ReadEvents(ctx, stores, []string{asked, eventID, cookielessID, elsewhere, "1b2c3d4e-5f6a-4b7c-8d9e-0f1a2b3c4d5e"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("read %d events, want 3: %v", len(events), events)
	}
	if events[eventID].EventID != eventID {
		t.Errorf("the lowercase spelling read %+v, want the event", events[eventID])
	}
	e := events[asked]
	if e.Kind != "$pageview" || e.DistinctID != "u1" || e.SessionID != sessionID || !e.OccurTime.Equal(stored) || e.Cookieless {
		t.Errorf("event = %+v, want it as inserted", e)
	}
	if v := e.Custom["seats"]; v.Type() != "Int64" || v.Any() != int64(9007199254740993) {
		t.Errorf("seats = %s %v, want Int64 9007199254740993", v.Type(), v.Any())
	}
	if v, ok := e.Custom["at"].Any().(time.Time); e.Custom["at"].Type() != "DateTime64(3)" || !ok || !v.Equal(stored) {
		t.Errorf("at = %s %v, want DateTime64(3) %v", e.Custom["at"].Type(), e.Custom["at"].Any(), stored)
	}
	if e.Auto["$platform"] != "web" || e.Auto["$screenWidth"] != int64(1280) {
		t.Errorf("auto = %v, want $platform merged back and $screenWidth as an Int64", e.Auto)
	}
	if !events[cookielessID].Cookieless {
		t.Errorf("event %s isn't cookieless", cookielessID)
	}

	insertProfile(t, ch.Conn, project, "run-profile-1", `{"plan":"pro","seats":3,"big":9007199254740993,"score":99.5}`, 0)
	insertProfile(t, ch.Conn, project, "run-profile-2", `{"plan":"pro"}`, 1)
	insertProfile(t, ch.Conn, other, "run-profile-3", `{"plan":"pro"}`, 0)
	profiles, err := readback.ReadProfiles(ctx, stores, []string{"run-profile-1", "run-profile-2", "run-profile-3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 1 {
		t.Fatalf("read %d profiles, want 1: %v", len(profiles), profiles)
	}
	p := profiles["run-profile-1"]
	if p["plan"] != "pro" || p["seats"] != json.Number("3") || p["big"] != json.Number("9007199254740993") || p["score"] != json.Number("99.5") {
		t.Errorf("profile = %#v, want its properties with numbers exact", p)
	}
}

// traits decodes an identify's traits as its request carried them.
func traits(t *testing.T, doc string) *structpb.Struct {
	t.Helper()
	s := &structpb.Struct{}
	if err := protojson.Unmarshal([]byte(doc), s); err != nil {
		t.Fatalf("decode the traits: %v", err)
	}
	return s
}

// properties decodes a profile's properties as ReadProfiles does, numbers as json.Number.
func properties(t *testing.T, doc string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode the properties: %v", err)
	}
	return m
}

func TestCompareProfile(t *testing.T) {
	sent := expect.Identify{Exchange: 2, ExternalID: "run-profile-1", Traits: traits(t, `{
		"plan":"pro","code":"12","seats":3,"big":9007199254740993,"score":99.5,"trial":false,
		"since":"2026-12-08T10:00:00.123+05:30","gone":null,"address":{"city":"Lyon"},"tags":[1,"a",true]}`)}
	// As ReadProfiles reads them: the int above 2^53 at its nearest double, which is all a trait
	// carries; the instant in UTC; the null dropped; a property no identify set beside them.
	const asStored = `{"plan":"pro","code":"12","seats":3,"big":9007199254740992,"score":99.5,"trial":false,
		"since":"2026-12-08T04:30:00.123000000Z","address":{"city":"Lyon","zip":"69001"},"tags":[1,"a",true],"extra":"kept"}`
	cases := []struct {
		name   string
		change func(map[string]any)
		want   []string
	}{
		{"traits a subset of the properties", func(map[string]any) {}, nil},
		{"a null trait stored as null", func(m map[string]any) { m["gone"] = nil }, nil},
		{"a trait gone", func(m map[string]any) { delete(m, "plan") },
			[]string{`properties["plan"]: want "pro"; stored none`}},
		{"a number changed", func(m map[string]any) { m["seats"] = json.Number("4") },
			[]string{`properties["seats"]: want 3; stored 4`}},
		{"a number stored as a string", func(m map[string]any) { m["seats"] = "3" },
			[]string{`properties["seats"]: want 3; stored "3"`}},
		{"a string stored as a number", func(m map[string]any) { m["code"] = json.Number("12") },
			[]string{`properties["code"]: want "12"; stored 12`}},
		{"another instant", func(m map[string]any) { m["since"] = "2026-12-08T10:00:00.123000000Z" },
			[]string{`properties["since"]: want "2026-12-08T10:00:00.123+05:30"; stored "2026-12-08T10:00:00.123000000Z"`}},
		{"an instant not in RFC 3339", func(m map[string]any) { m["since"] = "2026-12-08 04:30:00.123000000" },
			[]string{`properties["since"]: want "2026-12-08T10:00:00.123+05:30"; stored "2026-12-08 04:30:00.123000000"`}},
		{"a struct's field changed", func(m map[string]any) { m["address"] = map[string]any{"city": "Paris"} },
			[]string{`properties["address"]: want {"city":"Lyon"}; stored {"city":"Paris"}`}},
		{"a list reordered", func(m map[string]any) { m["tags"] = []any{"a", json.Number("1"), true} },
			[]string{`properties["tags"]: want [1,"a",true]; stored ["a",1,true]`}},
		{"two traits gone", func(m map[string]any) { delete(m, "trial"); delete(m, "code") },
			[]string{`properties["code"]: want "12"; stored none`, `properties["trial"]: want false; stored none`}},
		{"a value no trait can hold where a null was set", func(m map[string]any) { m["gone"] = json.Number("1e400") },
			[]string{`properties["gone"]: want null; stored 1e400`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			props := properties(t, asStored)
			tc.change(props)
			want(t, readback.CompareProfile(sent, props), tc.want)
		})
	}
}

// accepted is the index-th event of exchange ex's batch, which the answer accepted.
func accepted(t *testing.T, ex, index int, id, distinct, extra string) expect.Event {
	t.Helper()
	return expect.Event{Exchange: ex, Index: index, Msg: sent(t,
		`"eventId":"`+id+`","kind":"$pageview","distinctId":"`+distinct+`","sessionId":"`+sessionID+`",`+sentAt+extra)}
}

// newer orders the rows putProfile writes; the profiles table keeps a profile's newest.
var newer atomic.Int64

// putProfile stores a profile as the upsert worker does, its properties marshaled from the
// identify's traits, in a row newer than any written before it.
func putProfile(t *testing.T, conn driver.Conn, project, externalID string, traits *structpb.Struct) {
	t.Helper()
	props, err := json.Marshal(traits.AsMap())
	if err != nil {
		t.Fatal(err)
	}
	batch, err := conn.PrepareBatch(context.Background(),
		`insert into profiles (id, project_id, external_id, properties, is_deleted, create_time, update_time, insert_time)`)
	if err != nil {
		t.Fatalf("prepare the profile insert: %v", err)
	}
	now := time.Now().UTC()
	version := now.Add(time.Duration(newer.Add(1)) * time.Millisecond)
	if err := batch.Append(project+"-"+externalID, project, externalID, string(props), uint8(0), now, now, version); err != nil {
		t.Fatalf("append profile %s: %v", externalID, err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("insert profile %s: %v", externalID, err)
	}
}

// eraseRows deletes rows as the erasure worker does, with a mutation it waits for.
func eraseRows(t *testing.T, conn driver.Conn, table, project, column, value string) {
	t.Helper()
	if err := conn.Exec(context.Background(),
		"alter table "+table+" delete where project_id = ? and "+column+" = ? settings mutations_sync = 1", project, value); err != nil {
		t.Fatalf("erase %s from %s: %v", value, table, err)
	}
}

// hookedStore runs before ahead of each query, numbered from 1: a test's way to hold a read past
// the read-back's limit, or to change the stores between two reads.
type hookedStore struct {
	driver.Conn
	queries atomic.Int32
	before  func(ctx context.Context, n int32) error
}

func (s *hookedStore) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if err := s.before(ctx, s.queries.Add(1)); err != nil {
		return nil, err
	}
	return s.Conn.Query(ctx, query, args...)
}

// held answers no query until its context ends.
func held(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// The profiles table infers a type for each trait, a DateTime from an RFC 3339 string among them,
// and ReadProfiles still reads every kind of trait back as the identify sent it.
func TestReadProfilesShowsTraits(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	const project = "p_traits"
	sent := expect.Identify{ExternalID: "run-profile-1", Traits: traits(t, `{
		"plan":"pro","code":"12","day":"2026-12-08","since":"2026-12-08T10:00:00+05:30","at":"2026-12-08T10:00:00.123Z",
		"seats":3,"big":9007199254740993,"tiny":1e-7,"huge":1e21,"score":99.5,"trial":false,"gone":null,
		"address":{"city":"Lyon","geo":{"lat":45.76}},"tags":[1,"a",true],"none":[]}`)}
	putProfile(t, ch.Conn, project, sent.ExternalID, sent.Traits)
	profiles, err := readback.ReadProfiles(t.Context(), readback.Stores{CH: ch.Conn, ProjectID: project}, []string{sent.ExternalID})
	if err != nil {
		t.Fatal(err)
	}
	p, ok := profiles[sent.ExternalID]
	if !ok {
		t.Fatalf("profile %s not read: %v", sent.ExternalID, profiles)
	}
	want(t, readback.CompareProfile(sent, p), nil)
}

// Settled waits for what the exchanges up to a point wrote: each event they accepted, each
// profile with the traits they set, and each profile they erased gone, with the events it had
// before the erasure. An event whose distinct ID an erasure took only as an alias, or one sent
// after the erasure, is waited for neither way.
func TestSettled(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	const project = "p_settled"
	stores := readback.Stores{CH: ch.Conn, ProjectID: project}
	const (
		e1 = "11111111-1111-4111-8111-111111111111" // run-user-1's, at exchange 0
		e2 = "22222222-2222-4222-8222-222222222222" // run-erase's, at exchange 0, before its erasure
		e3 = "33333333-3333-4333-8333-333333333333" // run-user-2's, at exchange 3: run-erase's alias
		e4 = "44444444-4444-4444-8444-444444444444" // run-erase's, at exchange 5, after its erasure
	)
	o := expect.Outcome{
		Accepted: []expect.Event{
			accepted(t, 0, 0, e1, "run-user-1", ""), accepted(t, 0, 1, e2, "run-erase", ""),
			accepted(t, 3, 0, e3, "run-user-2", ""), accepted(t, 5, 0, e4, "run-erase", ""),
		},
		Identified: []expect.Identify{
			{Exchange: 1, ExternalID: "run-profile-1", Traits: traits(t, `{"plan":"free"}`)},
			{Exchange: 2, ExternalID: "run-erase", AnonymousID: "run-user-2", Traits: traits(t, `{"plan":"pro"}`)},
			{Exchange: 6, ExternalID: "run-profile-1", Traits: traits(t, `{"plan":"pro","seats":3}`)},
		},
		// run-user-2's own erasure comes after run-erase's took it as an alias.
		Erased: []expect.Erasure{{Exchange: 4, ExternalID: "run-erase"}, {Exchange: 7, ExternalID: "run-user-2"}},
	}
	settled := func(upTo int) bool {
		t.Helper()
		ok, err := readback.Settled(t.Context(), stores, o, upTo)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	store := func(id, distinct string) {
		insertEvent(t, ch.Conn, project, id, distinct, sessionID, nil, nil, chq.PromotedAutoRow{})
	}

	store(e1, "run-user-1")
	if settled(0) {
		t.Error("settled with exchange 0's event 1 not stored")
	}
	store(e2, "run-erase")
	if !settled(0) {
		t.Error("exchange 0's events stored, yet not settled")
	}
	if settled(1) {
		t.Error("settled with run-profile-1 not stored")
	}
	putProfile(t, ch.Conn, project, "run-profile-1", traits(t, `{"plan":"trial"}`))
	if settled(1) {
		t.Error("settled with run-profile-1's plan not the one exchange 1 set")
	}
	putProfile(t, ch.Conn, project, "run-profile-1", traits(t, `{"plan":"free"}`))
	putProfile(t, ch.Conn, project, "run-erase", traits(t, `{"plan":"pro"}`))
	if !settled(2) {
		t.Error("both profiles stored as identified, yet not settled")
	}
	if settled(3) {
		t.Error("settled with exchange 3's event not stored")
	}
	store(e3, "run-user-2")
	if !settled(3) {
		t.Error("everything up to exchange 3 stored, yet not settled")
	}

	// The erasure at exchange 4 takes run-erase's profile and its event from before it.
	eraseRows(t, ch.Conn, "profiles", project, "external_id", "run-erase")
	if settled(4) {
		t.Error("settled with run-erase's event from exchange 0 still stored")
	}
	eraseRows(t, ch.Conn, "events", project, "distinct_id", "run-erase")
	if !settled(4) {
		t.Error("run-erase erased with its event, yet not settled")
	}
	putProfile(t, ch.Conn, project, "run-erase", traits(t, `{"plan":"pro"}`))
	if settled(4) {
		t.Error("settled with run-erase's profile stored again")
	}
	eraseRows(t, ch.Conn, "profiles", project, "external_id", "run-erase")

	// run-user-2 went only as run-erase's alias, which the erasure finds in a table another worker
	// writes, and exchange 5's event came after the erasure: each may be stored or not.
	eraseRows(t, ch.Conn, "events", project, "distinct_id", "run-user-2")
	if !settled(5) {
		t.Error("waited for an alias's event, or one sent after its distinct ID's erasure, to be stored")
	}
	store(e3, "run-user-2")
	store(e4, "run-erase")
	if !settled(5) {
		t.Error("waited for an alias's event, or one sent after its distinct ID's erasure, to go")
	}

	if settled(6) {
		t.Error("settled with run-profile-1 not showing what exchange 6 set")
	}
	putProfile(t, ch.Conn, project, "run-profile-1", traits(t, `{"plan":"pro","seats":3}`))
	if !settled(6) {
		t.Error("everything stored as the capture left it, yet not settled")
	}
	// run-erase's erasure may have taken run-user-2's events as an alias's, or not, but the
	// erasure of run-user-2 itself names it, so it takes them whatever the alias did.
	if settled(7) {
		t.Error("settled with run-user-2's event from exchange 3 still stored after its own erasure")
	}
	eraseRows(t, ch.Conn, "events", project, "distinct_id", "run-user-2")
	if !settled(7) {
		t.Error("run-user-2 erased with its event, yet not settled")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readback.Settled(ctx, stores, o, 6); err == nil {
		t.Error("Settled read nothing, and reported no error")
	}
}

// Check reports what the whole capture wrote that the stores never showed within its limit.
func TestCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	const project = "p_check"
	stores := readback.Stores{CH: ch.Conn, ProjectID: project}
	const (
		clean   = "11111111-1111-4111-8111-111111111111" // stored as sent
		changed = "22222222-2222-4222-8222-222222222222" // stored without its property
		missing = "33333333-3333-4333-8333-333333333333" // never stored
		kept    = "44444444-4444-4444-8444-444444444444" // run-erase's, before its erasure: still stored
		// A crawler's request that named run-erase: the server stores it under a crawler- ID, which
		// the erasure can't find.
		crawled = "55555555-5555-4555-8555-555555555555"
	)
	o := expect.Outcome{
		Accepted: []expect.Event{
			accepted(t, 0, 0, clean, "run-user-1", ""),
			accepted(t, 0, 1, changed, "run-user-1", `,"customProperties":{"plan":{"stringValue":"pro"}}`),
			accepted(t, 0, 2, missing, "run-user-1", ""),
			accepted(t, 0, 3, kept, "run-erase", ""),
			{Exchange: 0, Index: 4, Msg: sent(t, `"eventId":"`+crawled+`","kind":"crawler_request","distinctId":"run-erase",`+sentAt)},
		},
		Identified: []expect.Identify{
			{Exchange: 1, ExternalID: "run-profile-1", Traits: traits(t, `{"plan":"pro"}`)},
			{Exchange: 1, ExternalID: "run-profile-2"},
			{Exchange: 2, ExternalID: "run-profile-3", Traits: traits(t, `{"plan":"free"}`)},
			{Exchange: 3, ExternalID: "run-profile-3", Traits: traits(t, `{"seats":3}`)},
			{Exchange: 3, ExternalID: "run-erase", Traits: traits(t, `{"plan":"pro"}`)},
		},
		Erased: []expect.Erasure{{Exchange: 4, ExternalID: "run-erase"}},
	}
	for _, e := range []struct{ id, distinct string }{{clean, "run-user-1"}, {changed, "run-user-1"}, {kept, "run-erase"}, {crawled, "crawler-gptbot"}} {
		insertEvent(t, ch.Conn, project, e.id, e.distinct, sessionID, nil, nil, chq.PromotedAutoRow{})
	}
	putProfile(t, ch.Conn, project, "run-profile-1", traits(t, `{"plan":"free"}`))
	putProfile(t, ch.Conn, project, "run-profile-3", traits(t, `{"plan":"free","seats":3}`))
	putProfile(t, ch.Conn, project, "run-erase", traits(t, `{"plan":"pro"}`))

	t.Run("what never showed", func(t *testing.T) {
		want(t, readback.Check(t.Context(), stores, o, shift, time.Second), []string{
			`exchange 0, event 1 (` + changed + `): custom_properties["plan"]: want String "pro"; stored none`,
			`exchange 0, event 2 (` + missing + `): not stored after 1s`,
			`exchange 0, event 3 (` + kept + `): still stored after 1s, though exchange 4 erased "run-erase"`,
			`profile "run-profile-1" (identified by exchange 1): properties["plan"]: want "pro"; stored "free"`,
			`profile "run-profile-2" (identified by exchange 1): not stored after 1s`,
			`profile "run-erase", which exchange 4 erased: still stored after 1s`,
		})
	})
	t.Run("everything as sent", func(t *testing.T) {
		start := time.Now()
		clean := expect.Outcome{Accepted: o.Accepted[:1], Identified: o.Identified[2:4]}
		want(t, readback.Check(t.Context(), stores, clean, shift, 5*time.Second), nil)
		if waited := time.Since(start); waited > 4*time.Second {
			t.Errorf("Check took %s over what had settled", waited)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		want(t, readback.Check(ctx, stores, o, shift, time.Second),
			[]string{"the read-back stopped before the stores settled: context canceled"})
		// With nothing left to read, what the reads found stands.
		want(t, readback.Check(ctx, stores, expect.Outcome{}, shift, time.Second), nil)
	})
	t.Run("a read the limit cut short", func(t *testing.T) {
		// The first read finds the event missing. The limit cuts the second short, which is no
		// failure of the stores.
		slow := &hookedStore{Conn: ch.Conn, before: func(ctx context.Context, n int32) error {
			if n > 1 {
				return held(ctx)
			}
			return nil
		}}
		want(t, readback.Check(t.Context(), readback.Stores{CH: slow, ProjectID: project}, expect.Outcome{Accepted: o.Accepted[2:3]}, shift, time.Second),
			[]string{`exchange 0, event 2 (` + missing + `): not stored after 1s`})
	})
	t.Run("no read finished", func(t *testing.T) {
		stuck := &hookedStore{Conn: ch.Conn, before: func(ctx context.Context, _ int32) error { return held(ctx) }}
		// Nothing was read, so nothing is reported missing or still there, but the check fails.
		want(t, readback.Check(t.Context(), readback.Stores{CH: stuck, ProjectID: project}, o, shift, 600*time.Millisecond),
			[]string{"reading the stores: read events: context deadline exceeded"})
	})
	t.Run("an erasure landing between reads", func(t *testing.T) {
		const project = "p_check_erasure"
		insertEvent(t, ch.Conn, project, kept, "run-erase", sessionID, nil, nil, chq.PromotedAutoRow{})
		putProfile(t, ch.Conn, project, "run-erase", traits(t, `{"plan":"pro"}`))
		// The first read, queries 1 and 2, finds the event and the profile; the erasure lands
		// before the second.
		erasing := &hookedStore{Conn: ch.Conn, before: func(_ context.Context, n int32) error {
			if n == 3 {
				eraseRows(t, ch.Conn, "events", project, "distinct_id", "run-erase")
				eraseRows(t, ch.Conn, "profiles", project, "external_id", "run-erase")
			}
			return nil
		}}
		erasure := expect.Outcome{Accepted: o.Accepted[3:4], Identified: o.Identified[4:], Erased: o.Erased}
		want(t, readback.Check(t.Context(), readback.Stores{CH: erasing, ProjectID: project}, erasure, shift, 5*time.Second), nil)
		if n := erasing.queries.Load(); n != 4 {
			t.Errorf("read the stores in %d queries, want 4: the erasure didn't land between two reads", n)
		}
	})
	t.Run("an erased event inserted late", func(t *testing.T) {
		const project = "p_check_late"
		// The first read, queries 1 and 2, finds neither event: the erased one looks gone. The
		// worker inserts both before the second, so the erasure missed the erased one.
		late := &hookedStore{Conn: ch.Conn, before: func(_ context.Context, n int32) error {
			if n == 3 {
				insertEvent(t, ch.Conn, project, clean, "run-user-1", sessionID, nil, nil, chq.PromotedAutoRow{})
				insertEvent(t, ch.Conn, project, kept, "run-erase", sessionID, nil, nil, chq.PromotedAutoRow{})
			}
			return nil
		}}
		erasure := expect.Outcome{Accepted: []expect.Event{o.Accepted[0], o.Accepted[3]}, Erased: o.Erased}
		want(t, readback.Check(t.Context(), readback.Stores{CH: late, ProjectID: project}, erasure, shift, 2*time.Second),
			[]string{`exchange 0, event 3 (` + kept + `): still stored after 2s, though exchange 4 erased "run-erase"`})
	})
	t.Run("a store that can't be read", func(t *testing.T) {
		opts, err := clickhouse.ParseDSN(ch.URL)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := clickhouse.Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		// Nothing was read, so nothing is reported missing or still there: the error is.
		want(t, readback.Check(t.Context(), readback.Stores{CH: conn, ProjectID: project}, o, shift, 600*time.Millisecond),
			[]string{"reading the stores: "})
	})
}
