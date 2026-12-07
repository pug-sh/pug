package protoset_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"flag"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

var update = flag.Bool("update", false, "rewrite testdata/readable.golden.json")

const (
	batchCreate = "/sdk.events.v1.EventsService/BatchCreate"
	identify    = "/sdk.profiles.v1.ProfilesSDKService/Identify"
	list        = "/shared.profiles.v1.ProfilesService/List"
)

func fullSet() *descriptorpb.FileDescriptorSet {
	return protoset.FromFiles(
		eventsv1.File_sdk_events_v1_events_proto,
		sdkprofilesv1.File_sdk_profiles_v1_profiles_proto,
		profilesv1.File_shared_profiles_v1_profiles_proto,
		activityv1.File_shared_activity_v1_activity_proto,
	)
}

func newRegistry(t *testing.T) *protoset.Registry {
	t.Helper()
	r, err := protoset.NewRegistry(fullSet())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return r
}

func method(t *testing.T, r *protoset.Registry, procedure string) protoreflect.MethodDescriptor {
	t.Helper()
	m, err := r.Method(procedure)
	if err != nil {
		t.Fatalf("Method(%s): %v", procedure, err)
	}
	return m
}

// message builds md from protojson, which reads the same under every Go API level.
func message(t *testing.T, md protoreflect.MessageDescriptor, js string) *dynamicpb.Message {
	t.Helper()
	m := dynamicpb.NewMessage(md)
	if err := protojson.Unmarshal([]byte(js), m); err != nil {
		t.Fatalf("protojson.Unmarshal(%s): %v", js, err)
	}
	return m
}

func wire(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func names(set *descriptorpb.FileDescriptorSet) []string {
	var ns []string
	for _, f := range set.GetFile() {
		ns = append(ns, f.GetName())
	}
	return ns
}

func TestPruneKeepsClosure(t *testing.T) {
	full := protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto, activityv1.File_shared_activity_v1_activity_proto)
	if !slices.Contains(names(full), "shared/activity/v1/activity.proto") {
		t.Fatalf("FromFiles lost a file it was given: %v", names(full))
	}
	got, err := protoset.Prune(full, []string{batchCreate})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	have := names(got)
	for _, want := range []string{
		"sdk/events/v1/events.proto",
		"common/v1/property_value.proto",
		"google/protobuf/timestamp.proto",
		"buf/validate/validate.proto",
	} {
		if !slices.Contains(have, want) {
			t.Errorf("Prune dropped %s: kept %v", want, have)
		}
	}
	if slices.Contains(have, "shared/activity/v1/activity.proto") {
		t.Errorf("Prune kept a file no procedure needs: %v", have)
	}
	// Every import of every import is kept, or the set can't be loaded on its own.
	if _, err := protoset.NewRegistry(got); err != nil {
		t.Errorf("the pruned set doesn't load on its own: %v", err)
	}

	if _, err := protoset.Prune(full, []string{"/no.such.v1.S/M"}); err == nil || !strings.Contains(err.Error(), "/no.such.v1.S/M") {
		t.Errorf("Prune of an unknown procedure: error = %v, want one naming it", err)
	}
}

func TestSaveIsDeterministic(t *testing.T) {
	set, err := protoset.Prune(fullSet(), []string{batchCreate, identify})
	if err != nil {
		t.Fatal(err)
	}
	reversed := proto.CloneOf(set)
	slices.Reverse(reversed.File)

	saved := func(set *descriptorpb.FileDescriptorSet) (string, []byte) {
		dir := t.TempDir()
		if err := protoset.Save(dir, set); err != nil {
			t.Fatalf("Save: %v", err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "descriptors.binpb.gz"))
		if err != nil {
			t.Fatal(err)
		}
		return dir, b
	}
	dir, first := saved(set)
	_, second := saved(set)
	_, third := saved(reversed)
	if !bytes.Equal(first, second) {
		t.Error("two Saves of one set differ")
	}
	if !bytes.Equal(first, third) {
		t.Error("Save depends on the order of the set's files")
	}

	r, err := protoset.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, p := range []string{batchCreate, identify} {
		if _, err := r.Method(p); err != nil {
			t.Errorf("the loaded set lost %s: %v", p, err)
		}
	}
	if _, err := r.Method(list); err == nil {
		t.Errorf("the loaded set has %s, which was never saved", list)
	}
}

func TestRequestEncodings(t *testing.T) {
	r := newRegistry(t)
	m := method(t, r, identify)
	want := message(t, m.Input(), `{"externalId":"u_1","traits":{"plan":"pro & co","seats":3,"beta":true},"anonymousId":"anon-1"}`)
	bin := wire(t, want)
	js, err := protojson.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}

	post := func(contentType string, body []byte, more ...string) capture.Request {
		h := http.Header{"Content-Type": {contentType}}
		for i := 0; i+1 < len(more); i += 2 {
			h.Set(more[i], more[i+1])
		}
		return capture.Request{Method: http.MethodPost, Path: identify, Header: h, Body: body}
	}
	get := func(query string) capture.Request {
		return capture.Request{Method: http.MethodGet, Path: identify, Query: query, Header: http.Header{}}
	}
	tests := []struct {
		name string
		req  capture.Request
	}{
		{"binary POST", post("application/proto", bin)},
		{"JSON POST", post("application/json; charset=utf-8", js)},
		{"gzip binary POST", post("application/proto", gzipBytes(t, bin), "Content-Encoding", "gzip")},
		{"Connect GET", get("connect=v1&encoding=proto&base64=1&message=" + base64.RawURLEncoding.EncodeToString(bin))},
		{"Connect GET, gzip and padded base64", get("connect=v1&encoding=proto&base64=1&compression=gzip&message=" +
			url.QueryEscape(base64.URLEncoding.EncodeToString(gzipBytes(t, bin))))},
		{"Connect GET JSON", get("connect=v1&encoding=json&message=" + url.QueryEscape(string(js)))},
		{"stream envelope", post("application/connect+proto", capture.JoinEnvelopes([]capture.Envelope{{Data: bin}}))},
		{"compressed JSON stream envelope", post("application/connect+json",
			capture.JoinEnvelopes([]capture.Envelope{{Flags: 1, Data: gzipBytes(t, js)}}), "Connect-Content-Encoding", "gzip")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.Request(m, tt.req)
			if err != nil {
				t.Fatalf("Request: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("Request gave %d messages, want 1", len(got))
			}
			if !bytes.Equal(wire(t, got[0]), bin) {
				t.Errorf("Request decoded %v, want %v", got[0], want)
			}
		})
	}

	t.Run("preflight carries no message", func(t *testing.T) {
		got, err := r.Request(m, capture.Request{Method: http.MethodOptions, Path: identify, Header: http.Header{}})
		if err != nil || len(got) != 0 {
			t.Fatalf("Request(OPTIONS) = %v, %v; want no messages", got, err)
		}
	})
	t.Run("unknown content type", func(t *testing.T) {
		_, err := r.Request(m, post("text/plain", bin))
		if err == nil || !strings.Contains(err.Error(), "text/plain") {
			t.Fatalf("Request(text/plain) error = %v, want one naming the type", err)
		}
	})
}

func TestResponseStreaming(t *testing.T) {
	r := newRegistry(t)
	m := method(t, r, list)
	var frames []capture.Envelope
	var want [][]byte
	for _, js := range []string{`{"nextPageToken":"a"}`, `{"nextPageToken":"b"}`, `{"nextPageToken":"c"}`} {
		b := wire(t, message(t, m.Output(), js))
		want = append(want, b)
		frames = append(frames, capture.Envelope{Data: b})
	}
	frames = append(frames, capture.Envelope{Flags: 2, Data: []byte(`{}`)})
	got, err := r.Response(m, capture.Response{
		Status: 200,
		Header: http.Header{"Content-Type": {"application/connect+proto"}},
		Body:   capture.JoinEnvelopes(frames),
	})
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("Response gave %d messages, want 3", len(got))
	}
	for i := range got {
		if !bytes.Equal(wire(t, got[i]), want[i]) {
			t.Errorf("message %d = %v", i, got[i])
		}
	}
}

// An error body isn't the method's output; decoding it as one would report a garbled success.
func TestResponseSkipsFailures(t *testing.T) {
	r := newRegistry(t)
	tests := []struct {
		name      string
		procedure string
		resp      capture.Response
	}{
		{"unary error", identify, capture.Response{Status: 400, Header: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"code":"invalid_argument","message":"no"}`)}},
		{"stream error", list, capture.Response{Status: 200, Header: http.Header{"Content-Type": {"application/connect+proto"}},
			Body: capture.JoinEnvelopes([]capture.Envelope{{Flags: 2, Data: []byte(`{"error":{"code":"not_found"}}`)}})}},
		{"preflight answer", identify, capture.Response{Status: 204, Header: http.Header{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.Response(method(t, r, tt.procedure), tt.resp)
			if err != nil || len(got) != 0 {
				t.Fatalf("Response = %v, %v; want no messages and no error", got, err)
			}
		})
	}
}

func sampleCapture(t *testing.T, r *protoset.Registry) *capture.Capture {
	t.Helper()
	bc := method(t, r, batchCreate)
	events := wire(t, message(t, bc.Input(), `{"events":[{
		"eventId":"0d9b7a8e-1c1f-4c55-9a0e-5f1d6c2b3a41","kind":"$pageview","distinctId":"u_1",
		"occurTime":"2026-12-08T10:11:12.345Z",
		"customProperties":{"plan":{"stringValue":"pro <beta>"},"seats":{"intValue":"3"}}}]}`))
	accepted := wire(t, message(t, bc.Output(), `{"accepted":1}`))
	identifyJSON := []byte(`{"externalId":"u_1","traits":{"plan":"pro"}}`)
	binary := http.Header{"Content-Type": {"application/proto"}}
	return &capture.Capture{
		Format: 1, SDK: "sdk-go", Version: "0.1.0", RunID: "sdkcheck-0123456789abcdef",
		Exchanges: []capture.Exchange{
			{
				Request:  capture.Request{Method: http.MethodPost, Path: batchCreate, Header: binary, Body: events},
				Response: capture.Response{Status: 200, Header: binary, Body: accepted},
			},
			{
				Request:  capture.Request{Method: http.MethodOptions, Path: batchCreate, Header: http.Header{"Access-Control-Request-Method": {"POST"}}},
				Response: capture.Response{Status: 204, Header: http.Header{"Access-Control-Allow-Origin": {"*"}}},
			},
			{
				Request: capture.Request{Method: http.MethodPost, Path: identify,
					Header: http.Header{"Content-Type": {"application/json"}}, Body: identifyJSON},
				Response: capture.Response{Status: 400, Code: "invalid_argument", Header: http.Header{"Content-Type": {"application/json"}},
					Body: []byte(`{"code":"invalid_argument","message":"traits: too many"}`)},
			},
			{
				Request:  capture.Request{Method: http.MethodPost, Path: "/sdk.unknown.v1.Nope/Call", Header: binary, Body: []byte{0x0a, 0x01, 'x'}},
				Response: capture.Response{Status: 404, Code: "unimplemented", Header: http.Header{"Content-Type": {"text/plain"}}, Body: []byte("404 page not found")},
			},
			{
				Request: capture.Request{Method: http.MethodPost, Path: batchCreate, Header: binary, Body: []byte{0xff, 0xff}},
				Response: capture.Response{Status: 400, Code: "invalid_argument", Header: http.Header{"Content-Type": {"application/json"}},
					Body: []byte(`{"code":"invalid_argument","message":"unmarshal"}`)},
			},
		},
	}
}

func TestReadableIsStable(t *testing.T) {
	r := newRegistry(t)
	c := sampleCapture(t, r)
	first, err := protoset.Readable(c, r)
	if err != nil {
		t.Fatalf("Readable: %v", err)
	}
	second, err := protoset.Readable(c, r)
	if err != nil {
		t.Fatalf("second Readable: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("two Readables of one capture differ:\n%s\n%s", first, second)
	}

	golden := filepath.Join("testdata", "readable.golden.json")
	if *update {
		if err := os.WriteFile(golden, first, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(first, want) {
		t.Errorf("Readable differs from %s (run with -update after checking it):\n%s", golden, first)
	}
}

func TestProcedures(t *testing.T) {
	c := &capture.Capture{Exchanges: []capture.Exchange{
		{Request: capture.Request{Method: http.MethodPost, Path: identify}},
		{Request: capture.Request{Method: http.MethodOptions, Path: batchCreate}},
		{Request: capture.Request{Method: http.MethodPost, Path: batchCreate}},
		{Request: capture.Request{Method: http.MethodPost, Path: identify}},
	}}
	got := protoset.Procedures(c)
	want := []string{batchCreate, identify}
	if !slices.Equal(got, want) {
		t.Errorf("Procedures = %v, want %v", got, want)
	}
}
