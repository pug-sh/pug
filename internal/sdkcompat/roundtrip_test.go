package sdkcompat

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1/eventsv1connect"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1/sdkprofilesv1connect"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
	"github.com/pug-sh/pug/internal/sdkcompat/proxy"
	"github.com/pug-sh/pug/internal/sdkcompat/verify"
)

var update = flag.Bool("update", false, "rewrite testdata/fixture")

// fixtureDir holds the capture TestToolRoundTrip stores with -update, which the replay tests
// replay. It is pug's own Go clients, not a supported SDK release.
const fixtureDir = "testdata/fixture"

// fixtureExchanges is the fixture's traffic in order. The replay tests name exchanges by index,
// so a change here is a change to them.
var fixtureExchanges = []string{
	"OPTIONS /sdk.events.v1.EventsService/BatchCreate",
	"POST /sdk.events.v1.EventsService/BatchCreate",
	"POST /sdk.events.v1.EventsService/BatchCreate",
	"POST /sdk.profiles.v1.ProfilesSDKService/BatchIdentify",
	"POST /shared.profiles.v1.ProfilesService/GetByExternalId",
	"POST /shared.profiles.v1.ProfilesService/Get",
	"POST /shared.activity.v1.ActivityService/GetEventExplorer",
	"POST /shared.activity.v1.ActivityService/GetEventExplorer",
	"POST /shared.profiles.v1.ProfilesService/List",
	"POST /shared.activity.v1.ActivityService/GetFilterSchema",
	"POST /shared.profiles.v1.ProfilesService/DeleteDataSubject",
}

// TestToolRoundTrip runs the proxy in front of the stack, drives pug's own Go clients through it,
// verifies the capture, and with -update stores it as the fixture the replay tests replay.
func TestToolRoundTrip(t *testing.T) {
	st := startStack(t)
	p := st.newProject(t)
	ctx := t.Context()
	keys := capture.Keys{Public: p.PublicKey, Private: p.PrivateKey}

	upstream, err := url.Parse(st.BaseURL)
	if err != nil {
		t.Fatalf("parse the stack's URL: %v", err)
	}
	runID := capture.NewRunID()
	px, err := proxy.New(proxy.Config{
		Upstream:    upstream,
		SDK:         "sdk-fixture",
		Version:     "0.0.0",
		ProtoCommit: "fixture",
		RunID:       runID,
		Keys:        keys,
		Erase:       true, // a release run, which erases
	})
	if err != nil {
		t.Fatalf("start the proxy: %v", err)
	}
	srv := httptest.NewServer(px)
	(&fixtureClient{t: t, proxy: srv.URL, direct: st.BaseURL, p: p, runID: runID}).drive(ctx)
	srv.Close() // waits for every request to be answered
	c := px.Capture(time.Now())

	var got []string
	for _, e := range c.Exchanges {
		got = append(got, e.Request.Method+" "+e.Request.Path)
	}
	if !slices.Equal(got, fixtureExchanges) {
		t.Fatalf("exchanges:\n%q\nwant:\n%q", got, fixtureExchanges)
	}
	if enc := c.Exchanges[1].Request.Header.Get("Content-Encoding"); enc != "gzip" {
		t.Errorf("exchange 1 Content-Encoding %q, want gzip", enc)
	}

	dir := t.TempDir()
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	set, err := proto.Marshal(protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto,
		sdkprofilesv1.File_sdk_profiles_v1_profiles_proto, profilesv1.File_shared_profiles_v1_profiles_proto,
		activityv1.File_shared_activity_v1_activity_proto))
	if err != nil {
		t.Fatalf("encode the descriptors: %v", err)
	}
	descriptors := filepath.Join(t.TempDir(), "sdk-protos.binpb")
	if err := os.WriteFile(descriptors, set, 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := verify.Run(ctx, verify.Options{
		Dir:            dir,
		Descriptors:    descriptors,
		ReadURL:        st.BaseURL,
		Mode:           "release", // the fixture erases a profile
		Keys:           keys,
		Timeout:        time.Minute,
		ErasureTimeout: time.Minute,
		HTTPClient:     http.DefaultClient,
	})
	if err != nil || !rep.Passed() {
		t.Fatalf("verify: %v\n%s", err, rep.Markdown(c))
	}
	if *update {
		storeFixture(t, dir)
	}
}

// storeFixture replaces testdata/fixture with the three files of dir.
func storeFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.RemoveAll(fixtureDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, name := range []string{"capture.json", "descriptors.binpb.gz", "readable.json"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		total += len(b)
		if err := os.WriteFile(filepath.Join(fixtureDir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture is committed, so it gets the scan every committed capture does: no value
	// shaped like any key, not only the run's two, and the size budget.
	if err := capture.CheckDir(fixtureDir, []*regexp.Regexp{capture.KeyShape}); err != nil {
		t.Fatalf("the fixture can't be committed: %v", err)
	}
	t.Logf("wrote %s: %d bytes", fixtureDir, total)
}

// gptBotUA is the user agent OpenAI documents for GPTBot.
const gptBotUA = "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)"

// fixtureClient sends the fixture's exchanges through the proxy with pug's own Go clients. What
// a read needs stored, it waits for by asking the stack directly, past the proxy, so no wait
// reaches the capture.
type fixtureClient struct {
	t      *testing.T
	proxy  string // the proxy's base URL
	direct string // the stack's
	p      project
	runID  string
}

// drive sends fixtureExchanges in order.
func (f *fixtureClient) drive(ctx context.Context) {
	f.preflight(ctx)
	f.events(ctx)
	f.crawlerRequest(ctx)
	f.identify(ctx)
	id := f.profileByExternalID(ctx)
	f.profile(ctx, id)
	f.explore(ctx)
	f.listProfiles(ctx)
	f.filterSchema(ctx)
	f.erase(ctx)
}

// preflight is exchange 0: the CORS preflight a browser sends before BatchCreate.
func (f *fixtureClient) preflight(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodOptions, f.proxy+eventsv1connect.EventsServiceBatchCreateProcedure, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Origin", "http://localhost:8080")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	// Sorted, as a browser sends them: rs/cors answers an unsorted list without CORS headers.
	req.Header.Set("Access-Control-Request-Headers", "connect-protocol-version,content-type,x-api-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatalf("exchange 0: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		f.t.Fatalf("exchange 0: HTTP %d, Access-Control-Allow-Origin %q; want 204 and *",
			resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}
}

// events is exchange 1: one event per PropertyValue case, a cookieless event, and one the
// server refuses, in binary with a gzip-compressed request, with the public key.
func (f *fixtureClient) events(ctx context.Context) {
	now := time.Now()
	user, session := f.runID+"-user-1", uuid.NewString()
	event := func(kind string, props map[string]*commonv1.PropertyValue) *eventsv1.Event {
		props[capture.RunProperty] = stringValue(f.runID)
		return eventsv1.Event_builder{
			EventId:          proto.String(uuid.NewString()),
			Kind:             proto.String(kind),
			DistinctId:       proto.String(user),
			SessionId:        proto.String(session),
			OccurTime:        timestamppb.New(now),
			CustomProperties: props,
		}.Build()
	}
	events := []*eventsv1.Event{
		event("sdkcheck_string", map[string]*commonv1.PropertyValue{"plan": stringValue("pro")}),
		// Above 2^53, where a JSON number loses precision.
		event("sdkcheck_int", map[string]*commonv1.PropertyValue{
			"big": commonv1.PropertyValue_builder{IntValue: proto.Int64(9007199254740993)}.Build()}),
		event("sdkcheck_double", map[string]*commonv1.PropertyValue{
			"ratio": commonv1.PropertyValue_builder{DoubleValue: proto.Float64(0.25)}.Build()}),
		event("sdkcheck_bool", map[string]*commonv1.PropertyValue{
			"beta": commonv1.PropertyValue_builder{BoolValue: proto.Bool(true)}.Build()}),
		event("sdkcheck_timestamp", map[string]*commonv1.PropertyValue{
			"signed_up": commonv1.PropertyValue_builder{
				TimestampValue: timestamppb.New(time.Date(2026, 12, 1, 10, 20, 30, 123e6, time.UTC))}.Build()}),
		event("sdkcheck_duration", map[string]*commonv1.PropertyValue{
			"elapsed": commonv1.PropertyValue_builder{DurationValue: durationpb.New(1500 * time.Millisecond)}.Build()}),
		eventsv1.Event_builder{
			EventId:          proto.String(uuid.NewString()),
			Kind:             proto.String("sdkcheck_cookieless"),
			OccurTime:        timestamppb.New(now),
			Cookieless:       proto.Bool(true),
			CustomProperties: map[string]*commonv1.PropertyValue{capture.RunProperty: stringValue(f.runID)},
		}.Build(),
		// Refused: a string property over PropertyValue's limit of 1024 characters.
		event("sdkcheck_refused", map[string]*commonv1.PropertyValue{
			expect.MarkerKey: stringValue(expect.MarkerRefused),
			"too_long":       stringValue(strings.Repeat("x", 1025)),
		}),
	}
	client := eventsv1connect.NewEventsServiceClient(http.DefaultClient, f.proxy, connect.WithSendGzip())
	resp, err := client.BatchCreate(ctx, withKey(connect.NewRequest(
		eventsv1.BatchCreateRequest_builder{Events: events}.Build()), f.p.PublicKey))
	if err != nil {
		f.t.Fatalf("exchange 1: %v", err)
	}
	if resp.Msg.GetAccepted() != 7 || resp.Msg.GetDropped() != 1 {
		f.t.Fatalf("exchange 1: %v; want 7 accepted and the last event dropped", resp.Msg)
	}
}

// crawlerRequest is exchange 2: a crawler_request in Connect's JSON, written by hand, with the
// private key, which is the only key that may send one.
func (f *fixtureClient) crawlerRequest(ctx context.Context) {
	body := fmt.Sprintf(`{"events":[{"eventId":%q,"kind":"crawler_request","occurTime":%q,`+
		`"autoProperties":{"$url":{"stringValue":%q}},"client":{"ip":"192.0.2.10","userAgent":%q}}]}`,
		uuid.NewString(), time.Now().UTC().Format(time.RFC3339Nano), "https://example.com/"+f.runID, gptBotUA)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.proxy+eventsv1connect.EventsServiceBatchCreateProcedure,
		strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", f.p.PrivateKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatalf("exchange 2: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("exchange 2: %v", err)
	}
	var got struct{ Accepted int }
	if resp.StatusCode != http.StatusOK || json.Unmarshal(answer, &got) != nil || got.Accepted != 1 {
		f.t.Fatalf("exchange 2: HTTP %d %s; want the event accepted", resp.StatusCode, answer)
	}
}

// identify is exchange 3: two profiles with traits, one merging an anonymous ID, and the profile
// exchange 10 erases.
func (f *fixtureClient) identify(ctx context.Context) {
	identify := func(externalID, anonymousID string, traits map[string]any) *sdkprofilesv1.IdentifyRequest {
		traits["sdkcheck_run"] = f.runID
		s, err := structpb.NewStruct(traits)
		if err != nil {
			f.t.Fatal(err)
		}
		b := sdkprofilesv1.IdentifyRequest_builder{ExternalId: proto.String(externalID), Traits: s}
		if anonymousID != "" {
			b.AnonymousId = proto.String(anonymousID)
		}
		return b.Build()
	}
	identifies := []*sdkprofilesv1.IdentifyRequest{
		identify(f.runID+"-profile-1", "anon-"+f.runID+"-1", map[string]any{
			"plan": "pro", "seats": 3, "beta": true, "address": map[string]any{"city": "Pune"}, "tags": []any{"a", "b"},
		}),
		identify(f.runID+"-profile-2", "", map[string]any{"plan": "team"}),
		identify(f.runID+"-erase", "", map[string]any{}),
	}
	client := sdkprofilesv1connect.NewProfilesSDKServiceClient(http.DefaultClient, f.proxy)
	resp, err := client.BatchIdentify(ctx, withKey(connect.NewRequest(
		sdkprofilesv1.BatchIdentifyRequest_builder{Identifies: identifies}.Build()), f.p.PublicKey))
	if err != nil {
		f.t.Fatalf("exchange 3: %v", err)
	}
	if resp.Msg.GetAccepted() != 3 {
		f.t.Fatalf("exchange 3: %v; want 3 accepted", resp.Msg)
	}
}

// profileByExternalID is exchange 4, once all three profiles are stored. It returns the profile
// ID the server minted, which exchange 5 sends back.
func (f *fixtureClient) profileByExternalID(ctx context.Context) string {
	byExternalID := func(id string) *connect.Request[profilesv1.GetByExternalIdRequest] {
		return withKey(connect.NewRequest(profilesv1.GetByExternalIdRequest_builder{
			ExternalId: proto.String(id), IncludeBots: proto.Bool(true)}.Build()), f.p.PrivateKey)
	}
	direct := profilesv1connect.NewProfilesServiceClient(http.DefaultClient, f.direct)
	f.waitFor(ctx, "the three profiles", func() bool {
		for _, id := range []string{f.runID + "-profile-1", f.runID + "-profile-2", f.runID + "-erase"} {
			if _, err := direct.GetByExternalId(ctx, byExternalID(id)); err != nil {
				return false
			}
		}
		return true
	})
	client := profilesv1connect.NewProfilesServiceClient(http.DefaultClient, f.proxy)
	resp, err := client.GetByExternalId(ctx, byExternalID(f.runID+"-profile-1"))
	if err != nil {
		f.t.Fatalf("exchange 4: %v", err)
	}
	return resp.Msg.GetProfile().GetId()
}

// profile is exchange 5: the profile by the ID exchange 4's answer minted.
func (f *fixtureClient) profile(ctx context.Context, id string) {
	client := profilesv1connect.NewProfilesServiceClient(http.DefaultClient, f.proxy)
	if _, err := client.Get(ctx, withKey(connect.NewRequest(profilesv1.GetRequest_builder{
		Id: proto.String(id), IncludeBots: proto.Bool(true)}.Build()), f.p.PrivateKey)); err != nil {
		f.t.Fatalf("exchange 5: %v", err)
	}
}

// explore is exchanges 6 and 7, once the run's seven tagged events are stored: their first page
// of one, then the page its answer's token names.
func (f *fixtureClient) explore(ctx context.Context) {
	request := func(pageSize int32) *activityv1.GetEventExplorerRequest {
		return activityv1.GetEventExplorerRequest_builder{
			PropertyFilters: []*commonv1.PropertyFilter{f.runFilter(commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM)},
			PageSize:        proto.Int32(pageSize),
			IncludeBots:     proto.Bool(true),
		}.Build()
	}
	direct := activityv1connect.NewActivityServiceClient(http.DefaultClient, f.direct)
	f.waitFor(ctx, "the run's seven tagged events", func() bool {
		resp, err := direct.GetEventExplorer(ctx, withKey(connect.NewRequest(request(100)), f.p.PrivateKey))
		return err == nil && len(resp.Msg.GetEvents()) == 7
	})
	client := activityv1connect.NewActivityServiceClient(http.DefaultClient, f.proxy)
	first, err := client.GetEventExplorer(ctx, withKey(connect.NewRequest(request(1)), f.p.PrivateKey))
	if err != nil {
		f.t.Fatalf("exchange 6: %v", err)
	}
	if first.Msg.GetNextPageToken() == "" {
		f.t.Fatalf("exchange 6: no next_page_token in %v", first.Msg)
	}
	next := request(1)
	next.SetPageToken(first.Msg.GetNextPageToken())
	if _, err := client.GetEventExplorer(ctx, withKey(connect.NewRequest(next), f.p.PrivateKey)); err != nil {
		f.t.Fatalf("exchange 7: %v", err)
	}
}

// listProfiles is exchange 8: the run's profiles, by their sdkcheck_run trait, as a server stream.
func (f *fixtureClient) listProfiles(ctx context.Context) {
	client := profilesv1connect.NewProfilesServiceClient(http.DefaultClient, f.proxy)
	stream, err := client.List(ctx, withKey(connect.NewRequest(profilesv1.ListRequest_builder{
		FilterGroups: []*profilesv1.FilterGroup{profilesv1.FilterGroup_builder{
			Filters: []*commonv1.PropertyFilter{f.runFilter(commonv1.PropertySource_PROPERTY_SOURCE_PROFILE)},
		}.Build()},
		IncludeBots: proto.Bool(true),
	}.Build()), f.p.PrivateKey))
	if err != nil {
		f.t.Fatalf("exchange 8: %v", err)
	}
	defer func() { _ = stream.Close() }()
	listed := map[string]bool{}
	for stream.Receive() {
		for _, p := range stream.Msg().GetProfiles() {
			listed[p.GetExternalId()] = true
		}
	}
	if err := stream.Err(); err != nil {
		f.t.Fatalf("exchange 8: %v", err)
	}
	if !listed[f.runID+"-profile-1"] || !listed[f.runID+"-profile-2"] {
		f.t.Fatalf("exchange 8 listed %v; want both run profiles", listed)
	}
}

// filterSchema is exchange 9: a project-wide read.
func (f *fixtureClient) filterSchema(ctx context.Context) {
	client := activityv1connect.NewActivityServiceClient(http.DefaultClient, f.proxy)
	if _, err := client.GetFilterSchema(ctx, withKey(connect.NewRequest(
		commonv1.GetFilterSchemaRequest_builder{}.Build()), f.p.PrivateKey)); err != nil {
		f.t.Fatalf("exchange 9: %v", err)
	}
}

// erase is exchange 10: erasing the profile made for it.
func (f *fixtureClient) erase(ctx context.Context) {
	client := profilesv1connect.NewProfilesServiceClient(http.DefaultClient, f.proxy)
	if _, err := client.DeleteDataSubject(ctx, withKey(connect.NewRequest(profilesv1.DeleteDataSubjectRequest_builder{
		ExternalId: proto.String(f.runID + "-erase")}.Build()), f.p.PrivateKey)); err != nil {
		f.t.Fatalf("exchange 10: %v", err)
	}
}

// runFilter selects what carries this run's ID under sdkcheck_run.
func (f *fixtureClient) runFilter(source commonv1.PropertySource) *commonv1.PropertyFilter {
	return commonv1.PropertyFilter_builder{
		Property: proto.String(capture.RunProperty),
		Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
		Value:    proto.String(f.runID),
		Source:   source.Enum(),
	}.Build()
}

// waitFor polls ok until it holds, for up to 60s.
func (f *fixtureClient) waitFor(ctx context.Context, what string, ok func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			f.t.Fatalf("%s aren't readable after 60s", what)
		}
		select {
		case <-ctx.Done():
			f.t.Fatal(ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func withKey[T any](req *connect.Request[T], key string) *connect.Request[T] {
	req.Header().Set("x-api-key", key)
	return req
}

func stringValue(s string) *commonv1.PropertyValue {
	return commonv1.PropertyValue_builder{StringValue: proto.String(s)}.Build()
}
