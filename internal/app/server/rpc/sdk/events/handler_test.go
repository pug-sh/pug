package events

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/botdetect"
	"github.com/pug-sh/pug/internal/cookieless"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/useragent"
)

// stubJetStream captures the published batch. Only Publish is exercised, so the
// embedded nil interface is never dereferenced.
type stubJetStream struct {
	jetstream.JetStream
	data []byte
}

func (s *stubJetStream) Publish(_ context.Context, _ string, data []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	s.data = data
	return &jetstream.PubAck{}, nil
}

type stubProvider struct {
	loc geo.Location
}

func (s stubProvider) Locate(http.Header) geo.Location { return s.loc }

func propValue(v string) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{
		StringValue: proto.String(v),
	}.Build()
}

func propMap(m map[string]string) map[string]*commonv1.PropertyValue {
	if m == nil {
		return nil
	}
	out := make(map[string]*commonv1.PropertyValue, len(m))
	for k, v := range m {
		out[k] = propValue(v)
	}
	return out
}

func propString(v *commonv1.PropertyValue) string {
	if v == nil {
		return ""
	}
	switch {
	case v.HasStringValue():
		return v.GetStringValue()
	case v.HasBoolValue():
		return strconv.FormatBool(v.GetBoolValue())
	case v.HasIntValue():
		return strconv.FormatInt(v.GetIntValue(), 10)
	case v.HasDoubleValue():
		return strconv.FormatFloat(v.GetDoubleValue(), 'f', -1, 64)
	default:
		return ""
	}
}

func TestEnrichGeo(t *testing.T) {
	tests := []struct {
		name   string
		loc    geo.Location
		events []*eventsv1.Event
		want   map[string]string // expected auto-properties on each event (nil = no geo keys)
	}{
		{
			"all geo fields set",
			geo.Location{
				geo.PropContinent: "NA", geo.PropCountry: "US",
				geo.PropRegion: "California", geo.PropCity: "San Francisco",
				geo.PropPostalCode: "94105", geo.PropMetroCode: "807",
				geo.PropLatitude: "37.7749", geo.PropLongitude: "-122.4194", geo.PropTimezone: "America/Los_Angeles",
			},
			[]*eventsv1.Event{{}},
			map[string]string{
				geo.PropContinent: "NA", geo.PropCountry: "US",
				geo.PropRegion: "California", geo.PropCity: "San Francisco",
				geo.PropPostalCode: "94105", geo.PropMetroCode: "807",
				geo.PropLatitude: "37.7749", geo.PropLongitude: "-122.4194", geo.PropTimezone: "America/Los_Angeles",
			},
		},
		{
			"partial geo: country only",
			geo.Location{geo.PropCountry: "DE"},
			[]*eventsv1.Event{{}},
			map[string]string{geo.PropCountry: "DE"},
		},
		{
			"empty location: no properties set",
			geo.Location{},
			[]*eventsv1.Event{{}},
			nil,
		},
		{
			"nil location: no properties set",
			nil,
			[]*eventsv1.Event{{}},
			nil,
		},
		{
			"multiple events enriched",
			geo.Location{geo.PropCountry: "JP"},
			[]*eventsv1.Event{{}, {}},
			map[string]string{geo.PropCountry: "JP"},
		},
		{
			"preserves existing auto-properties",
			geo.Location{geo.PropCountry: "US"},
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$browser": "Chrome"})}.Build()},
			map[string]string{geo.PropCountry: "US", "$browser": "Chrome"},
		},
		{
			"geo overwrites existing geo keys",
			geo.Location{geo.PropCountry: "ServerSide"},
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropCountry: "ClientSide"})}.Build()},
			map[string]string{geo.PropCountry: "ServerSide"},
		},
		{
			// $ip is personal data and is never stored. Our SDKs never send it, but
			// the SDK endpoint assumes untrusted callers: a hand-crafted request
			// must not be able to smuggle an IP into storage via auto_properties.
			"client-supplied $ip is stripped",
			geo.Location{geo.PropCountry: "US"},
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropIP: "9.9.9.9", "$browser": "Chrome"})}.Build()},
			map[string]string{geo.PropCountry: "US", "$browser": "Chrome"},
		},
		{
			// The strip runs even when the provider returns no location (the
			// empty-location early-return must not skip it).
			"client-supplied $ip stripped with empty location",
			geo.Location{},
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropIP: "9.9.9.9", "$browser": "Chrome"})}.Build()},
			map[string]string{"$browser": "Chrome"},
		},
		{
			// Defense in depth: even if a provider's Location carries $ip, it is
			// dropped before merge and never reaches the event.
			"provider $ip is dropped",
			geo.Location{geo.PropIP: "1.2.3.4", geo.PropCountry: "US"},
			[]*eventsv1.Event{{}},
			map[string]string{geo.PropCountry: "US"},
		},
		{
			"metro targeting fields",
			geo.Location{geo.PropCountry: "US", geo.PropPostalCode: "10001", geo.PropMetroCode: "501"},
			[]*eventsv1.Event{{}},
			map[string]string{geo.PropCountry: "US", geo.PropPostalCode: "10001", geo.PropMetroCode: "501"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{geoProvider: stubProvider{loc: tt.loc}}
			s.enrichGeo(context.Background(), "test-project", rpc.AuthTypePublicKey, http.Header{}, tt.events)

			for _, event := range tt.events {
				if tt.want == nil {
					if len(event.GetAutoProperties()) != 0 {
						t.Errorf("expected no auto-properties, got %v", event.GetAutoProperties())
					}
					continue
				}
				if len(event.GetAutoProperties()) != len(tt.want) {
					t.Errorf("AutoProperties has %d keys, want %d\ngot:  %v\nwant: %v",
						len(event.GetAutoProperties()), len(tt.want), event.GetAutoProperties(), tt.want)
					continue
				}
				for k, wantV := range tt.want {
					gotV, ok := event.GetAutoProperties()[k]
					if !ok {
						t.Errorf("missing expected key %q in AutoProperties", k)
					} else if got := propString(gotV); got != wantV {
						t.Errorf("AutoProperties[%q] = %q, want %q", k, got, wantV)
					}
				}
			}
		})
	}
}

// Private-key requests never take header geo: the CDN headers describe the
// customer's backend, so an event keeps the location it came with, or has none.
func TestEnrichGeoPrivateKeyIgnoresHeaderGeo(t *testing.T) {
	edge := geo.Location{geo.PropCountry: "US", geo.PropCity: "San Francisco"}

	tests := []struct {
		name   string
		events []*eventsv1.Event
		want   map[string]string
	}{
		{
			"caller location is kept",
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropCountry: "DE", geo.PropCity: "Berlin"})}.Build()},
			map[string]string{geo.PropCountry: "DE", geo.PropCity: "Berlin"},
		},
		{
			"no caller location: the event stores none",
			[]*eventsv1.Event{{}},
			nil,
		},
		{
			"a partial caller location is not completed from the edge",
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropCity: "Berlin"})}.Build()},
			map[string]string{geo.PropCity: "Berlin"},
		},
		{
			"non-geo properties are untouched",
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$browser": "Chrome"})}.Build()},
			map[string]string{"$browser": "Chrome"},
		},
		{
			// Junk reads as "not supplied" on the metric, but is never rewritten.
			"a non-ISO country is left as sent",
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropCountry: "USA"})}.Build()},
			map[string]string{geo.PropCountry: "USA"},
		},
		{
			"$ip is still stripped",
			[]*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{geo.PropCountry: "DE", geo.PropIP: "9.9.9.9"})}.Build()},
			map[string]string{geo.PropCountry: "DE"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{geoProvider: stubProvider{loc: edge}}
			s.enrichGeo(context.Background(), "test-project", rpc.AuthTypePrivateKey, http.Header{}, tt.events)

			for _, event := range tt.events {
				assertProps(t, event, tt.want)
			}
		})
	}
}

// TestBatchCreateWiresAuthTypedEnrichers pins that BatchCreate passes the real
// principal.AuthType to enrichGeo and enrichUserAgent. Every other test calls
// them directly with a literal, so hardcoding either argument leaves the whole
// suite green and the gate silently dead. A private-key caller's own $country
// survives because nothing overwrites it, not because anything applied it.
func TestBatchCreateWiresAuthTypedEnrichers(t *testing.T) {
	uaParser, err := useragent.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		authType     rpc.AuthType
		want         string
		wantBrowser  string
		wantBotScore string
	}{
		{rpc.AuthTypePublicKey, "US", "Google Chrome", "5"},
		{rpc.AuthTypePrivateKey, "DE", "", ""},
		{rpc.AuthTypeJWT, "US", "", ""},
	} {
		t.Run(string(tt.authType), func(t *testing.T) {
			js := &stubJetStream{}
			s := &Server{
				publisher:   coreevents.NewPublisher(js),
				geoProvider: stubProvider{loc: geo.Location{geo.PropCountry: "US"}},
				uaParser:    uaParser,
			}
			req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{
				Events: []*eventsv1.Event{eventsv1.Event_builder{
					EventId:        proto.String(uuid.NewString()),
					DistinctId:     proto.String("u1"),
					Kind:           proto.String("page_view"),
					OccurTime:      timestamppb.New(time.Unix(1700000000, 0)),
					SessionId:      proto.String(uuid.NewString()),
					AutoProperties: propMap(map[string]string{geo.PropCountry: "DE"}),
				}.Build()},
			}.Build())
			req.Header().Set("User-Agent", chromeWindowsUA)
			req.Header().Set(botdetect.HeaderBotScore, "5")
			req.Header().Set(botdetect.HeaderVerifiedBot, "false")
			ctx := authn.SetInfo(context.Background(), &rpc.Principal{
				AuthType: tt.authType,
				Project:  &dbread.Project{ID: "test-project"},
			})

			if _, err := s.BatchCreate(ctx, req); err != nil {
				t.Fatalf("BatchCreate: %v", err)
			}

			var batch eventsv1.EventBatch
			if err := proto.Unmarshal(js.data, &batch); err != nil {
				t.Fatalf("unmarshal published batch: %v", err)
			}
			published := batch.GetEvents()[0].GetAutoProperties()
			if got := propString(published[geo.PropCountry]); got != tt.want {
				t.Errorf("published $country = %q, want %q; is principal.AuthType still passed to enrichGeo?", got, tt.want)
			}
			if got := propString(published[useragent.PropBrowser]); got != tt.wantBrowser {
				t.Errorf("published $browser = %q, want %q; is principal.AuthType still passed to enrichUserAgent?", got, tt.wantBrowser)
			}
			if got := propString(published[autoprop.PropBotScore]); got != tt.wantBotScore {
				t.Errorf("published $bot_score = %q, want %q; is principal.AuthType still passed to enrichBotScore?", got, tt.wantBotScore)
			}
			if _, set := published[autoprop.PropVerifiedBot]; set != (tt.wantBotScore != "") {
				t.Errorf("published $verified_bot set = %v, want %v; is principal.AuthType still passed to enrichVerifiedBot?", set, tt.wantBotScore != "")
			}
		})
	}
}

const chromeWindowsUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/118.0.0.0 Safari/537.36"

func assertProps(t *testing.T, event *eventsv1.Event, want map[string]string) {
	t.Helper()
	if want == nil {
		if len(event.GetAutoProperties()) != 0 {
			t.Errorf("expected no auto-properties, got %v", event.GetAutoProperties())
		}
		return
	}
	if len(event.GetAutoProperties()) != len(want) {
		t.Errorf("AutoProperties has %d keys, want %d\ngot:  %v\nwant: %v",
			len(event.GetAutoProperties()), len(want), event.GetAutoProperties(), want)
		return
	}
	for k, wantV := range want {
		gotV, ok := event.GetAutoProperties()[k]
		if !ok {
			t.Errorf("missing expected key %q in AutoProperties", k)
		} else if got := propString(gotV); got != wantV {
			t.Errorf("AutoProperties[%q] = %q, want %q", k, got, wantV)
		}
	}
}

func TestEnrichUserAgent(t *testing.T) {
	chromeProps := map[string]string{
		useragent.PropBrowser:        "Google Chrome",
		useragent.PropBrowserVersion: "118",
		useragent.PropOS:             "Windows",
		useragent.PropMobile:         "false",
	}

	tests := []struct {
		name     string
		uaHeader string // empty = omit header
		events   []*eventsv1.Event
		want     map[string]string // expected auto-properties on each event (nil = no UA props)
	}{
		{
			name:     "chrome desktop: browser and os set (no device for desktop)",
			uaHeader: chromeWindowsUA,
			events:   []*eventsv1.Event{{}},
			want:     chromeProps,
		},
		{
			name:     "no user-agent header: no properties set",
			uaHeader: "",
			events:   []*eventsv1.Event{{}},
			want:     nil,
		},
		{
			name:     "multiple events all enriched",
			uaHeader: chromeWindowsUA,
			events:   []*eventsv1.Event{{}, {}},
			want:     chromeProps,
		},
		{
			name:     "preserves other auto-properties",
			uaHeader: chromeWindowsUA,
			events:   []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$custom": "value"})}.Build()},
			want: map[string]string{
				"$custom":                    "value",
				useragent.PropBrowser:        "Google Chrome",
				useragent.PropBrowserVersion: "118",
				useragent.PropOS:             "Windows",
				useragent.PropMobile:         "false",
			},
		},
		{
			// Mobile SDKs send device props explicitly; server must not overwrite them.
			name:     "client-supplied ua props not overwritten",
			uaHeader: chromeWindowsUA,
			events:   []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{useragent.PropDevice: "Mobile", useragent.PropOS: "iOS"})}.Build()},
			want: map[string]string{
				useragent.PropDevice:         "Mobile", // client value preserved
				useragent.PropOS:             "iOS",    // client value preserved
				useragent.PropBrowser:        "Google Chrome",
				useragent.PropBrowserVersion: "118",
				useragent.PropMobile:         "false",
			},
		},
		{
			// CupertinoClient's User-Agent: parsed, it names the app's bundle as $browser.
			name:     "native app event skipped",
			uaHeader: "Runner/1 CFNetwork/1568.100.1 Darwin/24.0.0",
			events:   []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "ios"})}.Build()},
			want:     map[string]string{autoprop.PropPlatform: "ios"},
		},
		{
			name:     "hybrid app event from its webview enriched",
			uaHeader: "Mozilla/5.0 (Linux; Android 15; Pixel 8 Build/AP4A.250105.002; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/124.0.6367.219 Mobile Safari/537.36",
			events:   []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "android"})}.Build()},
			want: map[string]string{
				autoprop.PropPlatform:        "android",
				useragent.PropBrowser:        "Chrome Mobile WebView",
				useragent.PropBrowserVersion: "124",
				useragent.PropOS:             "Android",
				useragent.PropOSVersion:      "15",
				useragent.PropDevice:         "Pixel 8",
				useragent.PropMobile:         "true",
			},
		},
		{
			// An iPad's WebView sends a Mac's User-Agent by default.
			name:     "hybrid app event from an ipad webview skipped",
			uaHeader: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)",
			events:   []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "ios"})}.Build()},
			want:     map[string]string{autoprop.PropPlatform: "ios"},
		},
		{
			name:     "web event enriched",
			uaHeader: chromeWindowsUA,
			events:   []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: autoprop.PlatformWeb})}.Build()},
			want: map[string]string{
				autoprop.PropPlatform:        autoprop.PlatformWeb,
				useragent.PropBrowser:        "Google Chrome",
				useragent.PropBrowserVersion: "118",
				useragent.PropOS:             "Windows",
				useragent.PropMobile:         "false",
			},
		},
	}

	uaParser, err := useragent.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{geoProvider: stubProvider{}, uaParser: uaParser}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.uaHeader != "" {
				h.Set("User-Agent", tt.uaHeader)
			}
			s.enrichUserAgent(context.Background(), "test-project", rpc.AuthTypePublicKey, h, tt.events)
			for _, event := range tt.events {
				assertProps(t, event, tt.want)
			}
		})
	}

	// A relay's User-Agent is its HTTP client: uap-go parses curl/okhttp into a
	// $browser, so an ungated enricher names the transport as the visitor's.
	t.Run("private key derives nothing", func(t *testing.T) {
		for _, ua := range []string{chromeWindowsUA, "curl/8.1.2"} {
			h := http.Header{}
			h.Set("User-Agent", ua)
			events := []*eventsv1.Event{{}}
			s.enrichUserAgent(context.Background(), "test-project", rpc.AuthTypePrivateKey, h, events)
			assertProps(t, events[0], nil)
		}
	})

	t.Run("native event skipped, rest of batch enriched", func(t *testing.T) {
		h := http.Header{}
		h.Set("User-Agent", "okhttp/4.12.0")
		native := eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "android"})}.Build()
		plain := &eventsv1.Event{}
		s.enrichUserAgent(context.Background(), "test-project", rpc.AuthTypePublicKey, h, []*eventsv1.Event{native, plain})
		assertProps(t, native, map[string]string{autoprop.PropPlatform: "android"})
		assertProps(t, plain, map[string]string{
			useragent.PropBrowser:        "okhttp",
			useragent.PropBrowserVersion: "4",
			useragent.PropMobile:         "false",
		})
	})
}

func TestEnrichDevice(t *testing.T) {
	osKey, deviceKey, modelKey := useragent.PropOS, useragent.PropDevice, autoprop.PropDeviceModel
	for _, tt := range []struct {
		name       string
		props      map[string]string
		wantDevice string
	}{
		{"android sdk", map[string]string{osKey: "Android", deviceKey: "SM-S918B", modelKey: "SM-S918B"}, "Galaxy S23 Ultra"},
		{"flutter on android", map[string]string{osKey: "android", modelKey: "SM-S918B"}, "Galaxy S23 Ultra"},
		{"chrome on android", map[string]string{osKey: "Android", deviceKey: "SM-S918B"}, "Galaxy S23 Ultra"},
		{"android sdk, a code the table lacks", map[string]string{osKey: "Android", deviceKey: "KFTRWI", modelKey: "KFTRWI"}, "KFTRWI"},
		{"a device the app set", map[string]string{osKey: "Android", deviceKey: "Kiosk 4", modelKey: "SM-S918B"}, "Kiosk 4"},
		{"a device the app set to a known code", map[string]string{osKey: "Android", deviceKey: "SM-S918B", modelKey: "KFTRWI"}, "SM-S918B"},
		{"flutter on a fire tablet", map[string]string{osKey: "android", modelKey: "KFTRWI"}, "KFTRWI"},
		{"ios sdk", map[string]string{osKey: "iOS", deviceKey: "iPhone17,1", modelKey: "iPhone17,1"}, "iPhone 16 Pro"},
		{"flutter on ios", map[string]string{osKey: "ios", modelKey: "iPhone17,1"}, "iPhone 16 Pro"},
		{"safari on an iphone", map[string]string{osKey: "iOS", deviceKey: "iPhone"}, "iPhone"},
		{"ios sdk on a mac", map[string]string{osKey: "iOS", deviceKey: "Mac14,2", modelKey: "Mac14,2"}, "MacBook Air (M2, 2022)"},
		{"flutter on macos", map[string]string{osKey: "macos", modelKey: "MacBookPro18,3"}, "MacBook Pro (14-inch, M1 Pro, 2021)"},
		{"flutter on macos, the plugin's name", map[string]string{osKey: "macos", modelKey: "MacBook Pro (14-inch, 2021)"}, "MacBook Pro (14-inch, 2021)"},
		{"chrome on a mac", map[string]string{osKey: "macOS"}, ""},
		{"another os", map[string]string{osKey: "Windows", modelKey: "SM-S918B"}, ""},
		{"no code", map[string]string{osKey: "Android"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			event := eventsv1.Event_builder{AutoProperties: propMap(tt.props)}.Build()
			enrichDevice(context.Background(), []*eventsv1.Event{event})
			want := maps.Clone(tt.props)
			if tt.wantDevice != "" {
				want[deviceKey] = tt.wantDevice
			}
			assertProps(t, event, want)
		})
	}
}

// The code comes from the event, so a private-key relay's events are named too.
func TestBatchCreateWiresDeviceEnricher(t *testing.T) {
	js := &stubJetStream{}
	s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
	event := testConsentedEvent("u1")
	event.SetAutoProperties(propMap(map[string]string{
		useragent.PropOS:         "Android",
		useragent.PropDevice:     "SM-S918B",
		autoprop.PropDeviceModel: "SM-S918B",
	}))
	ctx := authn.SetInfo(context.Background(), &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: "test-project"},
	})
	if _, err := s.BatchCreate(ctx, connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{event}}.Build())); err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	var batch eventsv1.EventBatch
	if err := proto.Unmarshal(js.data, &batch); err != nil {
		t.Fatalf("unmarshal published batch: %v", err)
	}
	if got := propString(batch.GetEvents()[0].GetAutoProperties()[useragent.PropDevice]); got != "Galaxy S23 Ultra" {
		t.Errorf("published $device = %q, want Galaxy S23 Ultra; is enrichDevice still wired into BatchCreate?", got)
	}
}

func TestEnrichBotScore(t *testing.T) {
	tests := []struct {
		name      string
		header    string // empty = omit header
		events    []*eventsv1.Event
		wantScore string // empty = expect absent
	}{
		{
			name:      "valid score applied to all events",
			header:    "42",
			events:    []*eventsv1.Event{{}, {}},
			wantScore: "42",
		},
		{
			name:      "score 0 applied (existing value overwritten)",
			header:    "0",
			events:    []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$bot_score": "99"})}.Build()},
			wantScore: "0",
		},
		{
			name:      "score 99 applied",
			header:    "99",
			events:    []*eventsv1.Event{{}},
			wantScore: "99",
		},
		{
			name:      "no header: client-supplied bot_score stripped",
			header:    "",
			events:    []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$bot_score": "50"})}.Build()},
			wantScore: "",
		},
		{
			name:      "invalid header: bot_score absent",
			header:    "not-a-number",
			events:    []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$bot_score": "10"})}.Build()},
			wantScore: "",
		},
		{
			name:      "out of range for UInt8: bot_score absent",
			header:    "256",
			events:    []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$bot_score": "10"})}.Build()},
			wantScore: "",
		},
		{
			name:      "negative value: bot_score absent",
			header:    "-1",
			events:    []*eventsv1.Event{{}},
			wantScore: "",
		},
		{
			name:      "max valid score 255",
			header:    "255",
			events:    []*eventsv1.Event{{}},
			wantScore: "255",
		},
		{
			name:      "score 0 on fresh event",
			header:    "0",
			events:    []*eventsv1.Event{{}},
			wantScore: "0",
		},
		{
			name:      "whitespace in header rejected",
			header:    " 42 ",
			events:    []*eventsv1.Event{{}},
			wantScore: "",
		},
		{
			name:      "preserves other auto-properties",
			header:    "42",
			events:    []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$browser": "Chrome"})}.Build()},
			wantScore: "42",
		},
		{
			name:      "no header, nil AutoProperties: no panic",
			header:    "",
			events:    []*eventsv1.Event{{}},
			wantScore: "",
		},
	}

	s := &Server{geoProvider: stubProvider{}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.header != "" {
				h.Set(botdetect.HeaderBotScore, tt.header)
			}
			s.enrichBotScore(context.Background(), "test-project", rpc.AuthTypePublicKey, h, tt.events)
			for _, event := range tt.events {
				got, exists := event.GetAutoProperties()["$bot_score"]
				if tt.wantScore == "" {
					if exists {
						t.Errorf("expected $bot_score absent, got %q", got)
					}
				} else if !exists {
					t.Errorf("expected $bot_score = %q, got absent", tt.wantScore)
				} else if got := propString(got); got != tt.wantScore {
					t.Errorf("$bot_score = %q, want %q", got, tt.wantScore)
				}
			}
		})
	}

	t.Run("private key: header ignored, client value still stripped", func(t *testing.T) {
		h := http.Header{}
		h.Set(botdetect.HeaderBotScore, "5")
		events := []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$bot_score": "99"})}.Build()}
		s.enrichBotScore(context.Background(), "test-project", rpc.AuthTypePrivateKey, h, events)
		assertProps(t, events[0], nil)
	})
}

func TestEnrichVerifiedBot(t *testing.T) {
	tests := []struct {
		name   string
		header string // empty = omit header
		events []*eventsv1.Event
		want   string // empty = expect absent
	}{
		{
			name:   "true applied to all events",
			header: "true",
			events: []*eventsv1.Event{{}, {}},
			want:   "true",
		},
		{
			name:   "false applied",
			header: "false",
			events: []*eventsv1.Event{{}},
			want:   "false",
		},
		{
			name:   "no header: client-supplied value stripped",
			header: "",
			events: []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$verified_bot": "true"})}.Build()},
			want:   "",
		},
		{
			name:   "invalid header: value absent",
			header: "yes",
			events: []*eventsv1.Event{{}},
			want:   "",
		},
		{
			name:   "client-supplied value overwritten",
			header: "false",
			events: []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$verified_bot": "true"})}.Build()},
			want:   "false",
		},
		{
			name:   "preserves other auto-properties",
			header: "true",
			events: []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$browser": "Chrome"})}.Build()},
			want:   "true",
		},
		{
			name:   "no header, nil AutoProperties: no panic",
			header: "",
			events: []*eventsv1.Event{{}},
			want:   "",
		},
		{
			name:   "case-sensitive: True rejected",
			header: "True",
			events: []*eventsv1.Event{{}},
			want:   "",
		},
	}

	s := &Server{geoProvider: stubProvider{}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.header != "" {
				h.Set(botdetect.HeaderVerifiedBot, tt.header)
			}
			s.enrichVerifiedBot(context.Background(), "test-project", rpc.AuthTypePublicKey, h, tt.events)
			for _, event := range tt.events {
				got, exists := event.GetAutoProperties()["$verified_bot"]
				if tt.want == "" {
					if exists {
						t.Errorf("expected $verified_bot absent, got %q", got)
					}
				} else if !exists {
					t.Errorf("expected $verified_bot = %q, got absent", tt.want)
				} else if got := propString(got); got != tt.want {
					t.Errorf("$verified_bot = %q, want %q", got, tt.want)
				}
			}
		})
	}

	t.Run("private key: header ignored, client value still stripped", func(t *testing.T) {
		h := http.Header{}
		h.Set(botdetect.HeaderVerifiedBot, "true")
		events := []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$verified_bot": "true"})}.Build()}
		s.enrichVerifiedBot(context.Background(), "test-project", rpc.AuthTypePrivateKey, h, events)
		assertProps(t, events[0], nil)
	})
}

func TestEnrichGeoAndUserAgentAndBotScore(t *testing.T) {
	uaParser, err := useragent.NewParser()
	if err != nil {
		t.Fatal(err)
	}

	loc := geo.Location{geo.PropCountry: "US", geo.PropCity: "San Francisco"}
	s := &Server{geoProvider: stubProvider{loc: loc}, uaParser: uaParser}

	events := []*eventsv1.Event{eventsv1.Event_builder{
		AutoProperties: propMap(map[string]string{useragent.PropOS: "iOS", "$bot_score": "99", "$verified_bot": "true"}),
	}.Build()}

	h := http.Header{}
	h.Set("User-Agent", chromeWindowsUA)
	h.Set(botdetect.HeaderBotScore, "5")
	h.Set(botdetect.HeaderVerifiedBot, "false")

	// Same order as BatchCreate: geo, UA, bot score, verified bot.
	s.enrichGeo(context.Background(), "test-project", rpc.AuthTypePublicKey, h, events)
	s.enrichUserAgent(context.Background(), "test-project", rpc.AuthTypePublicKey, h, events)
	s.enrichBotScore(context.Background(), "test-project", rpc.AuthTypePublicKey, h, events)
	s.enrichVerifiedBot(context.Background(), "test-project", rpc.AuthTypePublicKey, h, events)

	want := map[string]string{
		// Geo props (a public key always overwrites them).
		geo.PropCountry: "US",
		geo.PropCity:    "San Francisco",
		// UA props (skip existing keys; client-supplied OS preserved).
		useragent.PropOS:             "iOS",
		useragent.PropBrowser:        "Google Chrome",
		useragent.PropBrowserVersion: "118",
		useragent.PropMobile:         "false",
		// Bot management (CDN headers overwrite client-supplied values).
		"$bot_score":    "5",
		"$verified_bot": "false",
	}

	assertProps(t, events[0], want)
}

func ctxWithProject(ctx context.Context) context.Context {
	return authn.SetInfo(ctx, &rpc.Principal{
		AuthType: rpc.AuthTypePublicKey,
		Project:  &dbread.Project{ID: "test-project"},
	})
}

// A repeated event_id costs only the repeat: the first event with it is kept.
func TestBatchCreate_DuplicateEventIDDropsTheRepeat(t *testing.T) {
	js := &stubJetStream{}
	s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
	first, other, repeat := testConsentedEvent("u1"), testConsentedEvent("u2"), testConsentedEvent("u3")
	repeat.SetEventId(first.GetEventId())

	resp, err := s.BatchCreate(ctxWithProject(context.Background()),
		connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{first, other, repeat}}.Build()))
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	invalid := resp.Msg.GetInvalidEvents()
	if resp.Msg.GetAccepted() != 2 || len(invalid) != 1 || invalid[0].GetIndex() != 2 ||
		strings.Join(invalid[0].GetViolations(), "\n") != "event.event_id: repeats the event at index 0" {
		t.Errorf("accepted=%d invalid_events=%v, want 2 accepted and index 2 repeating index 0", resp.Msg.GetAccepted(), invalid)
	}

	var batch eventsv1.EventBatch
	if err := proto.Unmarshal(js.data, &batch); err != nil {
		t.Fatal(err)
	}
	if got := batch.GetEvents(); len(got) != 2 || got[0].GetDistinctId() != "u1" || got[1].GetDistinctId() != "u2" {
		t.Errorf("published %v, want the events of u1 and u2", got)
	}
}

func TestBatchCreate_DropsInvalidEventsAlone(t *testing.T) {
	bad := func(edit func(*eventsv1.Event)) *eventsv1.Event {
		e := testConsentedEvent("u2")
		edit(e)
		return e
	}
	cases := []struct {
		name string
		bad  []*eventsv1.Event
		want string
	}{
		{"kind_with_space", []*eventsv1.Event{bad(func(e *eventsv1.Event) {
			e.SetKind("Order Completed")
		})}, "event.kind: "},
		{"dollar_custom_key", []*eventsv1.Event{bad(func(e *eventsv1.Event) {
			e.SetCustomProperties(propMap(map[string]string{"$plan": "pro"}))
		})}, "custom_properties keys must not start with '$'"},
		{"reserved_distinct_id", []*eventsv1.Event{bad(func(e *eventsv1.Event) {
			e.SetDistinctId(cookieless.IDPrefix + "x")
		})}, "reserved 'cookieless-' prefix"},
		{"long_distinct_id", []*eventsv1.Event{bad(func(e *eventsv1.Event) {
			e.SetDistinctId(strings.Repeat("d", 256))
		})}, "distinct_id must be at most 255 characters"},
		{"cookieless_with_session_id", []*eventsv1.Event{bad(func(e *eventsv1.Event) {
			e.SetCookieless(true)
			e.ClearDistinctId()
		})}, "cookieless events must not send distinct_id or session_id"},
		// Both lack an event_id, so the duplicate check must not see them.
		{"two_missing_event_ids", []*eventsv1.Event{
			bad(func(e *eventsv1.Event) { e.ClearEventId() }),
			bad(func(e *eventsv1.Event) { e.ClearEventId() }),
		}, "event.event_id: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			js := &stubJetStream{}
			s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
			good := testConsentedEvent("u1")
			req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: append([]*eventsv1.Event{good}, tc.bad...)}.Build())

			resp, err := s.BatchCreate(ctxWithProject(context.Background()), req)
			if err != nil {
				t.Fatalf("BatchCreate: %v", err)
			}
			n := uint32(len(tc.bad))
			if got := resp.Msg; got.GetAccepted() != 1 || got.GetDropped() != n || got.GetDroppedByReason()[dropReasonInvalidEvent] != n {
				t.Errorf("accepted=%d dropped=%d by_reason=%v, want 1, %d, {%s:%d}",
					got.GetAccepted(), got.GetDropped(), got.GetDroppedByReason(), n, dropReasonInvalidEvent, n)
			}
			invalid := resp.Msg.GetInvalidEvents()
			if len(invalid) != len(tc.bad) {
				t.Fatalf("invalid_events = %v, want %d entries", invalid, len(tc.bad))
			}
			for i, inv := range invalid {
				if inv.GetIndex() != uint32(i+1) {
					t.Errorf("invalid_events[%d].index = %d, want %d", i, inv.GetIndex(), i+1)
				}
				if v := strings.Join(inv.GetViolations(), "\n"); !strings.Contains(v, tc.want) {
					t.Errorf("invalid_events[%d].violations = %q, want one containing %q", i, v, tc.want)
				}
			}

			var batch eventsv1.EventBatch
			if err := proto.Unmarshal(js.data, &batch); err != nil {
				t.Fatal(err)
			}
			if got := batch.GetEvents(); len(got) != 1 || got[0].GetEventId() != good.GetEventId() {
				t.Errorf("published %v, want only the valid event", got)
			}
		})
	}
}

// An event that breaks one rule many times over, here with 100,000 empty property
// values, is dropped naming the first alone.
func TestBatchCreate_InvalidEventNamesItsFirstBrokenRule(t *testing.T) {
	js := &stubJetStream{}
	s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
	e := testConsentedEvent("u1")
	props := make(map[string]*commonv1.PropertyValue, 100_000)
	for i := range 100_000 {
		props[fmt.Sprintf("k%d", i)] = &commonv1.PropertyValue{}
	}
	e.SetCustomProperties(props)
	req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{e}}.Build())

	resp, err := s.BatchCreate(ctxWithProject(context.Background()), req)
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	invalid := resp.Msg.GetInvalidEvents()
	if len(invalid) != 1 {
		t.Fatalf("invalid_events = %d entries, want 1", len(invalid))
	}
	if v := invalid[0].GetViolations(); len(v) != 1 || !strings.Contains(v[0], "event.custom_properties[") {
		t.Errorf("violations = %q, want one naming a custom property", v)
	}
}

func TestBatchCreate_AllInvalidPublishesNothing(t *testing.T) {
	js := &stubJetStream{}
	s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
	e := testConsentedEvent("u1")
	e.SetKind("signup:started")

	resp, err := s.BatchCreate(ctxWithProject(context.Background()), connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{e}}.Build()))
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	if got := resp.Msg; got.GetAccepted() != 0 || got.GetDropped() != 1 || len(got.GetInvalidEvents()) != 1 {
		t.Errorf("accepted=%d dropped=%d invalid_events=%v, want 0, 1 and one entry", got.GetAccepted(), got.GetDropped(), got.GetInvalidEvents())
	}
	if js.data != nil {
		t.Error("published a batch with no valid event")
	}
}

// TestEnrichBotAndVerified_TypedSlots pins the oneof contract that the regular
// string-comparison tests cannot catch: $bot_score must land in IntValue (not
// StringValue), $verified_bot in BoolValue. A regression that returned the
// String slot for either would round-trip through propString and pass the
// existing tests, then write a String slot to the ClickHouse Variant column.
func TestEnrichBotAndVerified_TypedSlots(t *testing.T) {
	s := &Server{geoProvider: stubProvider{}}

	t.Run("bot_score is IntValue", func(t *testing.T) {
		events := []*eventsv1.Event{{}}
		h := http.Header{}
		h.Set(botdetect.HeaderBotScore, "42")
		s.enrichBotScore(context.Background(), "test-project", rpc.AuthTypePublicKey, h, events)

		got := events[0].GetAutoProperties()["$bot_score"]
		if !got.HasIntValue() {
			t.Fatalf("expected IntValue, got %v", got.WhichValue())
		}
		if value := got.GetIntValue(); value != 42 {
			t.Errorf("IntValue = %d, want 42", value)
		}
	})

	t.Run("verified_bot is BoolValue", func(t *testing.T) {
		events := []*eventsv1.Event{{}}
		h := http.Header{}
		h.Set(botdetect.HeaderVerifiedBot, "true")
		s.enrichVerifiedBot(context.Background(), "test-project", rpc.AuthTypePublicKey, h, events)

		got := events[0].GetAutoProperties()["$verified_bot"]
		if !got.HasBoolValue() {
			t.Fatalf("expected BoolValue, got %v", got.WhichValue())
		}
		if !got.GetBoolValue() {
			t.Errorf("BoolValue = false, want true")
		}
	})
}

// TestBatchCreateWiresAttributionEnricher pins that BatchCreate actually RUNS
// enrichAttribution, by asserting on what reaches the publisher. Every other
// attribution test invokes the enricher itself (TestEnrichAttribution calls
// the method directly, and TestEnrichGeoAndUserAgentAndBotScore replays the
// chain by hand), so all of them keep passing if the call is dropped from the
// handler, leaving every ingested event with no $channel/$pathname/
// $referrerDomain forever and no error anywhere. This is the only test that
// fails when the wiring goes.
func TestBatchCreateWiresAttributionEnricher(t *testing.T) {
	js := &stubJetStream{}
	s := &Server{
		publisher:   coreevents.NewPublisher(js),
		geoProvider: stubProvider{},
	}
	req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{
		Events: []*eventsv1.Event{eventsv1.Event_builder{
			EventId:    proto.String(uuid.NewString()),
			DistinctId: proto.String("u1"),
			Kind:       proto.String("page_view"),
			OccurTime:  timestamppb.New(time.Unix(1700000000, 0)),
			SessionId:  proto.String(uuid.NewString()),
			AutoProperties: propMap(map[string]string{
				"$url":      "https://shop.example.com/products/ball",
				"$referrer": "https://www.google.com/",
			}),
		}.Build()},
	}.Build())

	if _, err := s.BatchCreate(ctxWithProject(context.Background()), req); err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}

	var batch eventsv1.EventBatch
	if err := proto.Unmarshal(js.data, &batch); err != nil {
		t.Fatalf("unmarshal published batch: %v", err)
	}
	if len(batch.GetEvents()) != 1 {
		t.Fatalf("published %d events, want 1", len(batch.GetEvents()))
	}
	for key, want := range map[string]string{
		"$pathname":       "/products/ball",
		"$hostname":       "shop.example.com",
		"$referrerDomain": "google.com",
		"$channel":        "Organic Search",
	} {
		if got := propString(batch.GetEvents()[0].GetAutoProperties()[key]); got != want {
			t.Errorf("published event %s = %q, want %q; is enrichAttribution still wired into BatchCreate?", key, got, want)
		}
	}
}

func TestAttributionDegraded(t *testing.T) {
	// Drive attributionDegraded from REAL Derive outputs, not hand-built Output
	// literals: keying it off out.Channel only holds because Derive sets a
	// channel iff the $url parsed as an http(s) URL with a host, and a hand-built
	// Output{Pathname: "/p"} with an empty Channel is a state Derive can never
	// produce (a valid URL always classifies). Testing against Derive keeps the
	// impossible pairs out.
	cases := []struct {
		name string
		in   attribution.Input
		want bool
	}{
		// A $url was sent but did not parse as an http(s) URL with a host, so no
		// hostname/channel could be derived: the exact condition the
		// events.attribution_derive_degraded_total counter exists to catch.
		{"non-web url scheme", attribution.Input{URL: "myapp://screen/home"}, true},
		{"garbage url", attribution.Input{URL: "not a url"}, true},
		// A non-web $url still counts as degraded even when the client sent a
		// logical $pathname: the pathname is echoed straight through, but
		// hostname/channel are still unattributable. Keying the counter off the
		// client-echoable pathname (the prior bug) blinded it to exactly the
		// SPA/native SDKs most likely to send a non-web $url.
		{"non-web url with client pathname", attribution.Input{URL: "myapp://x", Pathname: "/route"}, true},
		// No $url at all is a native/non-web event, not a degradation.
		{"no url", attribution.Input{Referrer: "https://google.com"}, false},
		// A parseable web URL always classifies (at least Direct): not degraded.
		{"valid web url", attribution.Input{URL: "https://x.com/p"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := attribution.Derive(c.in)
			if got := attributionDegraded(c.in, out); got != c.want {
				t.Errorf("attributionDegraded = %v, want %v (out=%+v)", got, c.want, out)
			}
		})
	}
}

func TestEnrichAttribution(t *testing.T) {
	s := &Server{}
	ctx := context.Background()

	t.Run("full web pageview derives everything", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{
				"$url":      "https://Shop.PugAndPals.example.com/products/ball?utm_source=google&utm_medium=cpc&utm_term=dog+food",
				"$referrer": "https://www.google.com/",
				"$locale":   "en_us",
			}),
		}.Build()}
		events[0].GetAutoProperties()["$screenWidth"] = commonv1.PropertyValue_builder{IntValue: proto.Int64(1920)}.Build()
		events[0].GetAutoProperties()["$screenHeight"] = commonv1.PropertyValue_builder{IntValue: proto.Int64(1080)}.Build()

		s.enrichAttribution(ctx, "proj_test", events)

		want := map[string]string{
			"$pathname":       "/products/ball",
			"$hostname":       "shop.pugandpals.example.com",
			"$referrerDomain": "google.com",
			"$channel":        "Paid Search",
			"$screenSize":     "1920x1080",
			"$utmSource":      "google",
			"$utmMedium":      "cpc",
			"$utmTerm":        "dog food",
			"$locale":         "en-US",
		}
		for k, v := range want {
			if got := propString(events[0].GetAutoProperties()[k]); got != v {
				t.Errorf("%s = %q, want %q", k, got, v)
			}
		}
		if _, ok := events[0].GetAutoProperties()["$utmContent"]; ok {
			t.Error("$utmContent must stay absent when neither client nor URL carries it")
		}
	})

	// A JavaScript SDK has no int/double distinction, so a generic
	// "any JS number to PropertyValue" helper maps window.screen.width to the
	// DoubleValue slot. That must derive $screenSize exactly as the IntValue
	// slot does, reading it the way autoprop.String (the promotion layer's
	// coercion) renders it, not a hand-rolled slot switch that forgets Double.
	t.Run("screen dims in the double slot still derive", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: map[string]*commonv1.PropertyValue{
			"$screenWidth":  commonv1.PropertyValue_builder{DoubleValue: proto.Float64(1920)}.Build(),
			"$screenHeight": commonv1.PropertyValue_builder{DoubleValue: proto.Float64(1080)}.Build(),
		}}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		if got := propString(events[0].GetAutoProperties()["$screenSize"]); got != "1920x1080" {
			t.Errorf("$screenSize = %q, want 1920x1080 (double-slot dims dropped)", got)
		}
	})

	// NormalizeLocale blanks a whitespace-only tag, and the write loop cannot
	// clear a key, so without the pre-delete the raw client value would reach
	// the locale column and become a permanent rollup dimension value.
	t.Run("unnormalizable locale is dropped not stored", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{"$locale": "   "}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		if got, ok := events[0].GetAutoProperties()["$locale"]; ok {
			t.Errorf("$locale = %q, want the un-normalizable client value dropped", propString(got))
		}
	})

	// A $locale in a slot autoprop.String can't render (here a timestamp) is
	// one the promotion layer keeps in the auto_properties map (it returns
	// !ok and leaves the value in place). The enricher must mirror that: the
	// unconditional pre-delete would destroy a value storage would have kept,
	// with the value present in NEITHER the locale column NOR the map. Only a
	// locale we could actually read may be dropped.
	t.Run("unrenderable locale slot is preserved not destroyed", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: map[string]*commonv1.PropertyValue{
			"$locale": commonv1.PropertyValue_builder{TimestampValue: proto.ValueOrDefault(timestamppb.Now())}.Build(),
		}}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		if _, ok := events[0].GetAutoProperties()["$locale"]; !ok {
			t.Error("$locale in an unrenderable slot was destroyed; storage would have kept it in the map")
		}
	})

	t.Run("valid locale still normalized in place", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{"$locale": "  zh_hans_cn  "}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		if got := propString(events[0].GetAutoProperties()["$locale"]); got != "zh-Hans-CN" {
			t.Errorf("$locale = %q, want %q", got, "zh-Hans-CN")
		}
	})

	t.Run("server-only keys stripped and rederived", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{
				"$url":            "https://pugandpals.example.com/",
				"$referrer":       "https://reddit.com/r/pugs",
				"$referrerDomain": "evil.example",
				"$channel":        "Paid Search",
			}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		if got := propString(events[0].GetAutoProperties()["$referrerDomain"]); got != "reddit.com" {
			t.Errorf("$referrerDomain = %q, want server-derived reddit.com", got)
		}
		if got := propString(events[0].GetAutoProperties()["$channel"]); got != "Organic Social" {
			t.Errorf("$channel = %q, want server-derived Organic Social", got)
		}
	})

	t.Run("server-only keys stripped without url stay absent", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{
				"$referrerDomain": "evil.example",
				"$channel":        "Email",
			}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		assertProps(t, events[0], map[string]string{})
	})

	t.Run("client values win for derive-if-absent keys", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{
				"$url":        "https://pugandpals.example.com/real/path?utm_source=bing",
				"$pathname":   "/logical/route",
				"$hostname":   "app.pugandpals.example.com",
				"$screenSize": "390x844",
				"$utmSource":  "google",
			}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		for k, v := range map[string]string{
			"$pathname":   "/logical/route",
			"$hostname":   "app.pugandpals.example.com",
			"$screenSize": "390x844",
			"$utmSource":  "google",
		} {
			if got := propString(events[0].GetAutoProperties()[k]); got != v {
				t.Errorf("%s = %q, want client value %q", k, got, v)
			}
		}
	})

	t.Run("self-referral blanks referrer domain and lands direct", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{
				"$url":      "https://pugandpals.example.com/cart",
				"$referrer": "https://www.pugandpals.example.com/",
			}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		if _, ok := events[0].GetAutoProperties()["$referrerDomain"]; ok {
			t.Error("$referrerDomain must be absent for a self-referral")
		}
		if got := propString(events[0].GetAutoProperties()["$channel"]); got != "Direct" {
			t.Errorf("$channel = %q, want Direct", got)
		}
	})

	t.Run("non-web event untouched", func(t *testing.T) {
		events := []*eventsv1.Event{eventsv1.Event_builder{
			AutoProperties: propMap(map[string]string{"$platform": "ios", "$osVersion": "17.4"}),
		}.Build()}
		s.enrichAttribution(ctx, "proj_test", events)
		assertProps(t, events[0], map[string]string{"$platform": "ios", "$osVersion": "17.4"})
	})

	t.Run("nil auto properties tolerated", func(t *testing.T) {
		events := []*eventsv1.Event{{}}
		s.enrichAttribution(ctx, "proj_test", events)
		if len(events[0].GetAutoProperties()) != 0 {
			t.Errorf("expected no auto-properties, got %v", events[0].GetAutoProperties())
		}
	})
}

const headlessChromeUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/120.0.0.0 Safari/537.36"

var headlessScreen = map[string]string{"$screenWidth": "800", "$screenHeight": "600"}

func webEvent(extra map[string]string) *eventsv1.Event {
	m := map[string]string{autoprop.PropPlatform: autoprop.PlatformWeb}
	maps.Copy(m, extra)
	return eventsv1.Event_builder{AutoProperties: propMap(m)}.Build()
}

func TestEnrichBot(t *testing.T) {
	pub, prv := rpc.AuthTypePublicKey, rpc.AuthTypePrivateKey
	tests := []struct {
		name     string
		ua, asn  string // empty = omit header
		authType rpc.AuthType
		events   []*eventsv1.Event
		want     []string // $bot_reason per event; empty = untagged
	}{
		{
			name: "crawler user agent tags every web event", ua: headlessChromeUA, authType: pub,
			events: []*eventsv1.Event{webEvent(nil), webEvent(nil)},
			want:   []string{"HeadlessChrome", "HeadlessChrome"},
		},
		{
			name: "user agent wins over asn", ua: headlessChromeUA, asn: "24940", authType: pub,
			events: []*eventsv1.Event{webEvent(nil)},
			want:   []string{"HeadlessChrome"},
		},
		{
			name: "headless screen tags only that event", ua: chromeWindowsUA, asn: "7922", authType: pub,
			events: []*eventsv1.Event{webEvent(headlessScreen), webEvent(map[string]string{"$screenWidth": "1920", "$screenHeight": "1080"})},
			want:   []string{"screen:800x600", ""},
		},
		{
			name: "asn wins over screen", ua: chromeWindowsUA, asn: "24940", authType: pub,
			events: []*eventsv1.Event{webEvent(headlessScreen)},
			want:   []string{"asn:24940"},
		},
		{
			name: "headless screen on a non-web event", ua: chromeWindowsUA, authType: pub,
			events: []*eventsv1.Event{eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "android", "$screenWidth": "800", "$screenHeight": "600"})}.Build()},
			want:   []string{""},
		},
		{
			name: "headless screen on a private key", ua: chromeWindowsUA, authType: prv,
			events: []*eventsv1.Event{webEvent(headlessScreen)},
			want:   []string{""},
		},
		{
			name: "datacenter asn", ua: chromeWindowsUA, asn: "24940", authType: pub,
			events: []*eventsv1.Event{webEvent(nil)},
			want:   []string{"asn:24940"},
		},
		{
			name: "residential asn", ua: chromeWindowsUA, asn: "7922", authType: pub,
			events: []*eventsv1.Event{webEvent(nil)},
			want:   []string{""},
		},
		{
			name: "unparseable asn", ua: chromeWindowsUA, asn: "AS24940", authType: pub,
			events: []*eventsv1.Event{webEvent(nil)},
			want:   []string{""},
		},
		{
			name: "no signal strips client-sent values", ua: chromeWindowsUA, authType: pub,
			events: []*eventsv1.Event{webEvent(map[string]string{"$bot": "true", "$bot_reason": "spoofed"})},
			want:   []string{""},
		},
		{
			name: "only web events are tagged", ua: headlessChromeUA, authType: pub,
			events: []*eventsv1.Event{
				webEvent(nil),
				eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "android", "$bot": "true"})}.Build(),
				eventsv1.Event_builder{AutoProperties: propMap(map[string]string{"$os": "Linux"})}.Build(),
				{},
			},
			want: []string{"HeadlessChrome", "", "", ""},
		},
		{
			name: "private key is never tagged", ua: headlessChromeUA, asn: "24940", authType: prv,
			events: []*eventsv1.Event{webEvent(map[string]string{"$bot": "true"})},
			want:   []string{""},
		},
		{
			name: "only public keys are tagged", ua: headlessChromeUA, authType: rpc.AuthTypeJWT,
			events: []*eventsv1.Event{webEvent(nil)},
			want:   []string{""},
		},
	}

	s := &Server{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.ua != "" {
				h.Set("User-Agent", tt.ua)
			}
			if tt.asn != "" {
				h.Set("X-Pug-ASN", tt.asn)
			}
			s.enrichBot(context.Background(), "test-project", tt.authType, h, tt.events)
			for i, event := range tt.events {
				bot, botSet := event.GetAutoProperties()["$bot"]
				reason, reasonSet := event.GetAutoProperties()["$bot_reason"]
				if tt.want[i] == "" {
					if botSet || reasonSet {
						t.Errorf("event %d: expected untagged, got $bot=%q $bot_reason=%q", i, propString(bot), propString(reason))
					}
					continue
				}
				if !bot.HasBoolValue() || propString(bot) != "true" || propString(reason) != tt.want[i] {
					t.Errorf("event %d: got $bot=%q (%v) $bot_reason=%q, want typed true/%q", i, propString(bot), bot.WhichValue(), propString(reason), tt.want[i])
				}
			}
		})
	}
}

func TestEnrichBotNamesKnownCrawlers(t *testing.T) {
	const (
		googlebotRendererUA = "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; Googlebot/2.1; +http://www.google.com/bot.html) Chrome/141.0.7390.122 Safari/537.36"
		googleOtherUA       = "Mozilla/5.0 (Linux; Android 6.0.1; Nexus 5X Build/MMB29P) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.7390.122 Mobile Safari/537.36 (compatible; GoogleOther)"
		ahrefsUA            = "Mozilla/5.0 (compatible; AhrefsBot/7.0; +http://ahrefs.com/robot/)"
	)
	spoofed := map[string]string{
		"$crawler_category": "answers",
		"$crawler_company":  "Spoofed",
		"$crawler_verified": "verified",
		"$crawler_future":   "x",
	}
	tests := []struct {
		name     string
		ua       string
		authType rpc.AuthType
		event    *eventsv1.Event
		want     map[string]string // every $crawler_ key the event should end with
	}{
		{"a table row", googlebotRendererUA, rpc.AuthTypePublicKey, webEvent(nil),
			map[string]string{"$crawler_category": "search", "$crawler_company": "Google"}},
		{"another category", googleOtherUA, rpc.AuthTypePublicKey, webEvent(nil),
			map[string]string{"$crawler_category": "other", "$crawler_company": "Google"}},
		{"a list entry has no company", ahrefsUA, rpc.AuthTypePublicKey, webEvent(nil),
			map[string]string{"$crawler_category": "seo"}},
		{"a bot that is no crawler", headlessChromeUA, rpc.AuthTypePublicKey, webEvent(nil),
			map[string]string{}},
		{"a crawler's verdict is never set here", googlebotRendererUA, rpc.AuthTypePublicKey, webEvent(spoofed),
			map[string]string{"$crawler_category": "search", "$crawler_company": "Google"}},
		{"client values are stripped", chromeWindowsUA, rpc.AuthTypePublicKey, webEvent(spoofed),
			map[string]string{}},
		{"on a private key too", googlebotRendererUA, rpc.AuthTypePrivateKey, webEvent(spoofed),
			map[string]string{}},
		{"a non-web event is not tagged", googlebotRendererUA, rpc.AuthTypePublicKey,
			eventsv1.Event_builder{AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "android"})}.Build(),
			map[string]string{}},
	}
	s := &Server{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			h.Set("User-Agent", tt.ua)
			s.enrichBot(context.Background(), "test-project", tt.authType, h, []*eventsv1.Event{tt.event})
			got := map[string]string{}
			for k, v := range tt.event.GetAutoProperties() {
				if strings.HasPrefix(k, autoprop.PropCrawlerPrefix) {
					got[k] = propString(v)
				}
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("$crawler_ keys = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBatchCreateWiresBotEnricher(t *testing.T) {
	for _, tt := range []struct {
		authType rpc.AuthType
		want     map[string]string
	}{
		{rpc.AuthTypePublicKey, map[string]string{"$bot": "true", "$bot_reason": "HeadlessChrome"}},
		{rpc.AuthTypePrivateKey, map[string]string{"$bot": "", "$bot_reason": ""}},
	} {
		t.Run(string(tt.authType), func(t *testing.T) {
			js := &stubJetStream{}
			s := &Server{
				publisher:   coreevents.NewPublisher(js),
				geoProvider: stubProvider{},
			}
			req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{
				Events: []*eventsv1.Event{eventsv1.Event_builder{
					EventId:        proto.String(uuid.NewString()),
					DistinctId:     proto.String("u1"),
					Kind:           proto.String("page_view"),
					OccurTime:      timestamppb.New(time.Unix(1700000000, 0)),
					SessionId:      proto.String(uuid.NewString()),
					AutoProperties: propMap(map[string]string{autoprop.PropPlatform: autoprop.PlatformWeb, "$url": "https://shop.example.com/"}),
				}.Build()},
			}.Build())
			req.Header().Set("User-Agent", headlessChromeUA)
			ctx := authn.SetInfo(context.Background(), &rpc.Principal{
				AuthType: tt.authType,
				Project:  &dbread.Project{ID: "test-project"},
			})

			if _, err := s.BatchCreate(ctx, req); err != nil {
				t.Fatalf("BatchCreate: %v", err)
			}

			var batch eventsv1.EventBatch
			if err := proto.Unmarshal(js.data, &batch); err != nil {
				t.Fatalf("unmarshal published batch: %v", err)
			}
			if len(batch.GetEvents()) != 1 {
				t.Fatalf("published %d events, want 1", len(batch.GetEvents()))
			}
			for key, want := range tt.want {
				if got := propString(batch.GetEvents()[0].GetAutoProperties()[key]); got != want {
					t.Errorf("published event %s = %q, want %q; is enrichBot still wired into BatchCreate?", key, got, want)
				}
			}
		})
	}
}

type cancelingResolver struct {
	stubResolver
	cancel               context.CancelFunc
	distinctErr, sessErr error
}

func (r *cancelingResolver) DayOf(occur time.Time) (cookieless.Day, bool) {
	r.cancel()
	return r.stubResolver.DayOf(occur)
}

func (r *cancelingResolver) DistinctID(ctx context.Context, day cookieless.Day, projectID, ip, ua string) (string, error) {
	r.distinctErr = ctx.Err()
	return r.stubResolver.DistinctID(ctx, day, projectID, ip, ua)
}

func (r *cancelingResolver) SessionID(ctx context.Context, projectID, distinctID string, day cookieless.Day, occur time.Time) (string, cookieless.DegradeReason) {
	r.sessErr = ctx.Err()
	return r.stubResolver.SessionID(ctx, projectID, distinctID, day, occur)
}

type ctxRecordingJetStream struct {
	stubJetStream
	ctxErr error
}

func (s *ctxRecordingJetStream) Publish(ctx context.Context, subject string, data []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	s.ctxErr = ctx.Err()
	return s.stubJetStream.Publish(ctx, subject, data, opts...)
}

func TestBatchCreatePublishesAfterClientCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(ctxWithProject(context.Background()))
	defer cancel()
	js := &ctxRecordingJetStream{}
	res := &cancelingResolver{
		dayOK:  true,
		did:    "cookieless-testhash",
		sid:    "f47ac10b-58cc-4372-a567-0e02b2c3d999",
		cancel: cancel,
	}
	s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}, cookieless: res}

	resp, err := s.BatchCreate(ctx, cookielessReq(testCookielessEvent()))
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("resolver never canceled the request context")
	}
	if res.distinctErr != nil || res.sessErr != nil {
		t.Errorf("Redis calls saw ctx.Err() = %v, %v, want nil after the client went away", res.distinctErr, res.sessErr)
	}
	if js.ctxErr != nil {
		t.Errorf("publish saw ctx.Err() = %v, want nil after the client went away", js.ctxErr)
	}
	if js.data == nil {
		t.Error("batch was not published")
	}
	if got := resp.Msg.GetAccepted(); got != 1 {
		t.Errorf("accepted = %d, want 1", got)
	}
}

type apiErrorJetStream struct {
	jetstream.JetStream
	err *jetstream.APIError
}

func (s apiErrorJetStream) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return nil, fmt.Errorf("nats: %w", s.err)
}

type repeatJetStream struct{ jetstream.JetStream }

func (repeatJetStream) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return &jetstream.PubAck{Stream: "events", Sequence: 48211, Duplicate: true}, nil
}

// NATS drops a batch it accepted a moment ago, which the client can't tell from the answer.
func TestBatchCreateCountsARepeatedBatchApart(t *testing.T) {
	reader := metricReader(t)
	req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{
		Events: []*eventsv1.Event{testConsentedEvent("u1"), testConsentedEvent("u2")},
	}.Build())

	for _, tt := range []struct {
		name      string
		js        jetstream.JetStream
		duplicate bool
		logged    int
	}{
		{"new batch", &stubJetStream{}, false, 0},
		{"repeated batch", repeatJetStream{}, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			t.Cleanup(func() { slog.SetDefault(prev) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))

			before := acceptedCount(t, reader, tt.duplicate)
			s := &Server{publisher: coreevents.NewPublisher(tt.js), geoProvider: stubProvider{}}
			resp, err := s.BatchCreate(ctxWithProject(context.Background()), req)
			if err != nil {
				t.Fatalf("BatchCreate: %v", err)
			}
			if got := resp.Msg.GetAccepted(); got != 2 {
				t.Errorf("accepted = %d, want 2", got)
			}
			if got := acceptedCount(t, reader, tt.duplicate) - before; got != 2 {
				t.Errorf("events.accepted_total{duplicate=%v} grew by %d, want 2", tt.duplicate, got)
			}
			if got := strings.Count(logs.String(), "events=2 stream_sequence=48211"); got != tt.logged {
				t.Errorf("logged the first batch's number %d times, want %d:\n%s", got, tt.logged, logs.String())
			}
		})
	}
}

func acceptedCount(t *testing.T, reader *sdkmetric.ManualReader, duplicate bool) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "events.accepted_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if v, ok := dp.Attributes.Value("duplicate"); ok && v.AsBool() == duplicate {
					n += dp.Value
				}
			}
		}
	}
	return n
}

func TestBatchCreatePublishErrors(t *testing.T) {
	for _, tt := range []struct {
		name            string
		err             *jetstream.APIError
		wantCode        connect.Code
		wantLog, notLog string
	}{
		{
			name:     "identical batch in process",
			err:      &jetstream.APIError{Code: 409, ErrorCode: 10158, Description: "duplicate message id is in process"},
			wantCode: connect.CodeAborted,
			wantLog:  `level=WARN msg="event batch is already being stored"`,
			notLog:   "level=ERROR",
		},
		{
			name:     "any other API error",
			err:      &jetstream.APIError{Code: 503, ErrorCode: 10077, Description: "store failed"},
			wantCode: connect.CodeInternal,
			wantLog:  `level=ERROR msg="failed to publish events to NATS"`,
			notLog:   "event batch is already being stored",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			s := &Server{publisher: coreevents.NewPublisher(apiErrorJetStream{err: tt.err}), geoProvider: stubProvider{}}
			_, err := s.BatchCreate(ctxWithProject(context.Background()), connect.NewRequest(eventsv1.BatchCreateRequest_builder{
				Events: []*eventsv1.Event{eventsv1.Event_builder{
					EventId:    proto.String(uuid.NewString()),
					DistinctId: proto.String("u1"),
					Kind:       proto.String("page_view"),
					OccurTime:  timestamppb.Now(),
					SessionId:  proto.String(uuid.NewString()),
				}.Build()},
			}.Build()))
			if got := connect.CodeOf(err); got != tt.wantCode {
				t.Errorf("code = %v, want %v (err: %v)", got, tt.wantCode, err)
			}
			if got := logs.String(); !strings.Contains(got, tt.wantLog) || strings.Contains(got, tt.notLog) {
				t.Errorf("logs = %q, want %q and no %q", got, tt.wantLog, tt.notLog)
			}
		})
	}
}
