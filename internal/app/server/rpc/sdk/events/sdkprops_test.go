package events

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/autoprop"
	coreevents "github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// Counters bind to the first global MeterProvider (OTel delegates once), so
// tests share one reader and read only their own project's series.
var (
	testMeterOnce   sync.Once
	testMeterReader *sdkmetric.ManualReader
)

func metricReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	testMeterOnce.Do(func() {
		testMeterReader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(testMeterReader)))
	})
	return testMeterReader
}

func sdkLibCounts(t *testing.T, reader *sdkmetric.ManualReader, projectID string) map[sdkLibSeries]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[sdkLibSeries]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "events.sdk_lib_total" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("events.sdk_lib_total holds %T, want metricdata.Sum[int64]", m.Data)
			}
			for _, dp := range sum.DataPoints {
				if p, _ := dp.Attributes.Value("project_id"); p.AsString() != projectID {
					continue
				}
				lib, _ := dp.Attributes.Value("lib")
				legacy, _ := dp.Attributes.Value("legacy")
				got[sdkLibSeries{lib.AsString(), legacy.AsBool()}] += dp.Value
			}
		}
	}
	return got
}

type failingJetStream struct{ jetstream.JetStream }

func (failingJetStream) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return nil, errors.New("jetstream unavailable")
}

func published(t *testing.T, js *stubJetStream) []*eventsv1.Event {
	t.Helper()
	var batch eventsv1.EventBatch
	if err := proto.Unmarshal(js.data, &batch); err != nil {
		t.Fatal(err)
	}
	return batch.GetEvents()
}

func sendBatch(t *testing.T, ctx context.Context, events ...*eventsv1.Event) (*eventsv1.BatchCreateResponse, []*eventsv1.Event) {
	t.Helper()
	js := &stubJetStream{}
	s := &Server{publisher: coreevents.NewPublisher(js), geoProvider: stubProvider{}}
	resp, err := s.BatchCreate(ctx, connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: events}.Build()))
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	return resp.Msg, published(t, js)
}

func TestBatchCreate_SDKPropertiesBecomeStrings(t *testing.T) {
	numbers, flag := testConsentedEvent("u1"), testConsentedEvent("u2")
	numbers.SetAutoProperties(map[string]*commonv1.PropertyValue{
		autoprop.PropLib:        commonv1.PropertyValue_builder{IntValue: proto.Int64(3)}.Build(),
		autoprop.PropSDKVersion: commonv1.PropertyValue_builder{DoubleValue: proto.Float64(1.5)}.Build(),
	})
	flag.SetAutoProperties(map[string]*commonv1.PropertyValue{
		autoprop.PropLib: commonv1.PropertyValue_builder{BoolValue: proto.Bool(true)}.Build(),
	})

	resp, got := sendBatch(t, ctxWithProject(context.Background()), numbers, flag)
	if resp.GetAccepted() != 2 || len(got) != 2 {
		t.Fatalf("accepted %d, published %d; want both", resp.GetAccepted(), len(got))
	}
	want := []map[string]string{
		{autoprop.PropLib: "3", autoprop.PropSDKVersion: "1.5"},
		{autoprop.PropLib: "true"},
	}
	for i, e := range got {
		for key, value := range want[i] {
			if v := e.GetAutoProperties()[key]; !v.HasStringValue() || v.GetStringValue() != value {
				t.Errorf("event %d: %s = %v, want the string %q", i, key, v, value)
			}
		}
	}
}

func TestBatchCreate_SDKPropertiesKeptAsSent(t *testing.T) {
	custom, bare, stamped := testConsentedEvent("u1"), testConsentedEvent("u2"), testConsentedEvent("u3")
	custom.SetAutoProperties(propMap(map[string]string{autoprop.PropLib: "my-sdk", autoprop.PropSDKVersion: "v1.2"}))
	stamped.SetAutoProperties(map[string]*commonv1.PropertyValue{
		autoprop.PropLib:        propValue("sdk-node"),
		autoprop.PropSDKVersion: commonv1.PropertyValue_builder{TimestampValue: timestamppb.New(time.Unix(1700000000, 0))}.Build(),
	})

	resp, got := sendBatch(t, ctxWithProject(context.Background()), custom, bare, stamped)
	if resp.GetAccepted() != 3 || len(got) != 3 {
		t.Fatalf("accepted %d, published %d; want all three", resp.GetAccepted(), len(got))
	}
	if p := got[0].GetAutoProperties(); p[autoprop.PropLib].GetStringValue() != "my-sdk" || p[autoprop.PropSDKVersion].GetStringValue() != "v1.2" {
		t.Errorf("custom SDK: $lib = %v, $sdkVersion = %v; want my-sdk and v1.2", p[autoprop.PropLib], p[autoprop.PropSDKVersion])
	}
	for _, key := range []string{autoprop.PropLib, autoprop.PropSDKVersion} {
		if v, ok := got[1].GetAutoProperties()[key]; ok {
			t.Errorf("event without SDK properties: %s = %v, want it absent", key, v)
		}
	}
	if v := got[2].GetAutoProperties()[autoprop.PropSDKVersion]; !v.HasTimestampValue() {
		t.Errorf("timestamp $sdkVersion became %v, want it kept as sent", v)
	}
}

func TestBatchCreate_LegacyLibIsRenamed(t *testing.T) {
	sent := []string{"pug-go", "pug-node", "pug-ruby", "PUG-GO", "pug-go "}
	want := []string{"sdk-go", "sdk-node", "sdk-ruby", "PUG-GO", "pug-go "}
	var events []*eventsv1.Event
	for _, lib := range sent {
		e := testConsentedEvent("u1")
		e.SetAutoProperties(propMap(map[string]string{autoprop.PropLib: lib, autoprop.PropSDKVersion: "0.1.0"}))
		events = append(events, e)
	}

	resp, got := sendBatch(t, ctxWithProject(context.Background()), events...)
	if int(resp.GetAccepted()) != len(sent) || len(got) != len(sent) {
		t.Fatalf("accepted %d, published %d; want all %d", resp.GetAccepted(), len(got), len(sent))
	}
	for i, e := range got {
		p := e.GetAutoProperties()
		if lib := p[autoprop.PropLib]; !lib.HasStringValue() || lib.GetStringValue() != want[i] {
			t.Errorf("$lib %q became %v, want the string %q", sent[i], lib, want[i])
		}
		if v := p[autoprop.PropSDKVersion].GetStringValue(); v != "0.1.0" {
			t.Errorf("$lib %q: $sdkVersion = %q, want 0.1.0 as sent", sent[i], v)
		}
	}
}

func TestBatchCreate_CountsAcceptedEventsBySDK(t *testing.T) {
	reader := metricReader(t)
	projectID := "sdk-lib-" + uuid.NewString()
	ctx := authn.SetInfo(context.Background(), &rpc.Principal{
		AuthType: rpc.AuthTypePrivateKey,
		Project:  &dbread.Project{ID: projectID},
	})
	batch := func() *connect.Request[eventsv1.BatchCreateRequest] {
		withLib := func(lib string) *eventsv1.Event {
			e := testConsentedEvent("u1")
			e.SetAutoProperties(propMap(map[string]string{autoprop.PropLib: lib}))
			return e
		}
		crawled := visit(gptBotUA, "https://example.com/", "")
		crawled.GetAutoProperties()[autoprop.PropLib] = propValue("sdk-crawlers")
		return connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{
			withLib("sdk-node"), withLib("sdk-node"), withLib("pug-node"), withLib("my-sdk"), testConsentedEvent("u2"), crawled,
		}}.Build())
	}

	failing := &Server{publisher: coreevents.NewPublisher(failingJetStream{}), geoProvider: stubProvider{}, ranges: &stubRanges{}}
	if _, err := failing.BatchCreate(ctx, batch()); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("BatchCreate with a failing publish: err = %v, want CodeInternal", err)
	}
	if got := sdkLibCounts(t, reader, projectID); len(got) != 0 {
		t.Errorf("after a failed publish, counts = %v, want none", got)
	}

	s := &Server{publisher: coreevents.NewPublisher(&stubJetStream{}), geoProvider: stubProvider{}, ranges: &stubRanges{}}
	if _, err := s.BatchCreate(ctx, batch()); err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	want := map[sdkLibSeries]int64{{"sdk-node", false}: 2, {"sdk-node", true}: 1, {"other", false}: 1, {"none", false}: 1, {"sdk-crawlers", false}: 1}
	if got := sdkLibCounts(t, reader, projectID); !maps.Equal(got, want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
}

func TestCrawlerRequestKeepsSDKProperties(t *testing.T) {
	withSDK := visit(gptBotUA, "https://example.com/", "")
	withSDK.GetAutoProperties()[autoprop.PropLib] = propValue("sdk-crawlers")
	withSDK.GetAutoProperties()[autoprop.PropSDKVersion] = commonv1.PropertyValue_builder{IntValue: proto.Int64(2)}.Build()
	withSDK.GetAutoProperties()["$browser"] = propValue("Chrome")
	without := visit(gptBotUA, "https://example.com/", "")

	_, got := sendCrawlerRequests(t, &stubRanges{}, rpc.AuthTypePrivateKey, withSDK, without)
	if len(got) != 2 {
		t.Fatalf("published %d events, want 2", len(got))
	}
	props := typedProps(got[0])
	if props[autoprop.PropLib] != "sdk-crawlers" || props[autoprop.PropSDKVersion] != "2" {
		t.Errorf("$lib = %q, $sdkVersion = %q; want the strings sdk-crawlers and 2", props[autoprop.PropLib], props[autoprop.PropSDKVersion])
	}
	if v, ok := props["$browser"]; ok {
		t.Errorf("$browser = %q, want it dropped like every other client key", v)
	}
	for _, key := range []string{autoprop.PropLib, autoprop.PropSDKVersion} {
		if v, ok := typedProps(got[1])[key]; ok {
			t.Errorf("crawler_request sent without SDK properties: %s = %q, want it absent", key, v)
		}
	}
}
