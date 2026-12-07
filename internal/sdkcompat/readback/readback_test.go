package readback_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/dynamicpb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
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
			want(t, readback.CompareEvent(event, r, shift), tc.want)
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
			want(t, readback.CompareEvent(sent(t, tc.event), r, shift), tc.want)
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
	cases := []struct {
		name   string
		event  string
		change func(map[string]any)
		want   []string
	}{
		{"keys the server owns", person(auto), func(map[string]any) {}, nil},
		{"a promoted key rewritten", person(auto), func(m map[string]any) { m["$platform"] = "Web" }, nil},
		{"a promoted key gone", person(auto), func(m map[string]any) { delete(m, "$platform") },
			[]string{`auto_properties["$platform"]: want String "web"; stored none`}},
		{"another key changed", person(auto), func(m map[string]any) { m["$screenWidth"] = int64(1024) },
			[]string{`auto_properties["$screenWidth"]: want Int64 1280; stored Int64 1024`}},
		{"another key stored as a string", person(auto), func(m map[string]any) { m["$screenWidth"] = "1280" },
			[]string{`auto_properties["$screenWidth"]: want Int64 1280; stored String "1280"`}},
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
			want(t, readback.CompareEvent(sent(t, tc.event), r, shift), tc.want)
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

	// An SDK may send an event ID in capitals; ClickHouse answers a UUID in lowercase.
	asked := strings.ToUpper(eventID)
	events, err := readback.ReadEvents(ctx, stores, []string{asked, cookielessID, elsewhere, "1b2c3d4e-5f6a-4b7c-8d9e-0f1a2b3c4d5e"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("read %d events, want 2: %v", len(events), events)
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
