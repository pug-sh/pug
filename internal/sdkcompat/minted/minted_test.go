package minted_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/types/dynamicpb"

	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/minted"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	run             = "run7f3a"
	identify        = "/sdk.profiles.v1.ProfilesSDKService/Identify"
	getByExternalID = "/shared.profiles.v1.ProfilesService/GetByExternalId"
	get             = "/shared.profiles.v1.ProfilesService/Get"
	list            = "/shared.profiles.v1.ProfilesService/List"
)

func registry(t *testing.T) *protoset.Registry {
	t.Helper()
	r, err := protoset.NewRegistry(protoset.FromFiles(
		profilesv1.File_shared_profiles_v1_profiles_proto,
		sdkprofilesv1.File_sdk_profiles_v1_profiles_proto,
	))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// call is a unary JSON call that succeeded.
func call(procedure, request, answer string) capture.Exchange {
	return capture.Exchange{
		Request:  capture.Request{Method: http.MethodPost, Path: procedure, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(request)},
		Response: capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(answer)},
	}
}

// stream is a server-streaming JSON call that succeeded: one frame per answer, then the stream's end.
func stream(procedure, request string, answers ...string) capture.Exchange {
	frames := make([]capture.Envelope, 0, len(answers)+1)
	for _, a := range answers {
		frames = append(frames, capture.Envelope{Data: []byte(a)})
	}
	frames = append(frames, capture.Envelope{Flags: capture.FlagEndStream, Data: []byte(`{}`)})
	return capture.Exchange{
		Request: capture.Request{Method: http.MethodPost, Path: procedure, Header: http.Header{"Content-Type": {"application/connect+json"}},
			Body: capture.JoinEnvelopes([]capture.Envelope{{Data: []byte(request)}})},
		Response: capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/connect+json"}},
			Body: capture.JoinEnvelopes(frames)},
	}
}

// answer decodes ex's answer, as a replay decodes what the new server answered.
func answer(t *testing.T, r *protoset.Registry, ex capture.Exchange) []*dynamicpb.Message {
	t.Helper()
	m, err := r.Method(ex.Request.Path)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := r.Response(m, ex.Response)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func find(t *testing.T, r *protoset.Registry, exchanges ...capture.Exchange) []minted.Value {
	t.Helper()
	values, err := minted.Find(&capture.Capture{RunID: run, Exchanges: exchanges}, r)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	return values
}

// A profile id a later Get asks for is kept. A page token nobody sends back, a project id, and an
// external id the SDK sent before any answer carried it are not.
func TestFindKeepsOnlyUsedValues(t *testing.T) {
	got := find(t, registry(t),
		call(identify, `{"externalId":"run7f3a-profile-1"}`, `{}`),
		call(getByExternalID, `{"externalId":"run7f3a-profile-1"}`, `{"profile":{"id":"p1","externalId":"run7f3a-profile-1","projectId":"proj"}}`),
		stream(list, `{}`, `{"profiles":[{"id":"p1"}],"nextPageToken":"t1"}`, `{"profiles":[{"id":"p2"}]}`),
		call(get, `{"id":"p1"}`, `{"profile":{"id":"p1","externalId":"run7f3a-profile-1"}}`),
	)
	want := []minted.Value{{Exchange: 1, Captured: "p1", Path: []minted.Step{{Field: 1, Index: -1}, {Field: 3, Index: -1}}}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Find (-want +got):\n%s", diff)
	}
}

func TestFindFirstOccurrenceWins(t *testing.T) {
	exchanges := make([]capture.Exchange, 10)
	for i := range exchanges {
		exchanges[i] = call(identify, fmt.Sprintf(`{"externalId":"run7f3a-profile-%d"}`, i), `{}`)
	}
	exchanges[2] = capture.Exchange{ // a CORS preflight
		Request:  capture.Request{Method: http.MethodOptions, Path: get, Header: http.Header{}},
		Response: capture.Response{Status: http.StatusNoContent, Header: http.Header{}},
	}
	exchanges[3] = call("/sdk.events.v1.EventsService/BatchCreate", `{}`, `{"x":"x"}`) // not in the descriptors
	exchanges[5] = call("/healthz", ``, `x`)                                           // not a procedure
	exchanges[4] = call(getByExternalID, `{"externalId":"run7f3a-profile-0"}`, `{"profile":{"id":"x"}}`)
	exchanges[8] = call(getByExternalID, `{"externalId":"run7f3a-profile-0"}`, `{"profile":{"id":"x"}}`)
	exchanges[9] = call(get, `{"id":"x"}`, `{"profile":{"id":"x"}}`)

	got := find(t, registry(t), exchanges...)
	want := []minted.Value{{Exchange: 4, Captured: "x", Path: []minted.Step{{Field: 1, Index: -1}, {Field: 3, Index: -1}}}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Find (-want +got):\n%s", diff)
	}
}

func TestResolveByAnchor(t *testing.T) {
	r := registry(t)
	got := find(t, r,
		call(identify, `{"externalId":"run7f3a-profile-1"}`, `{}`),
		stream(list, `{}`, `{"profiles":[{"id":"a","externalId":"run0000-profile-1"},{"id":"x","externalId":"run7f3a-profile-1"}]}`),
		call(get, `{"id":"x"}`, `{"profile":{"id":"x","externalId":"run7f3a-profile-1"}}`),
	)
	want := []minted.Value{{Exchange: 1, Captured: "x", Path: []minted.Step{
		{Field: 1, Index: 1, Anchor: map[string]string{"external_id": "run7f3a-profile-1"}},
		{Field: 3, Index: -1},
	}}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Find (-want +got):\n%s", diff)
	}

	// The new server has only this run's profile, so it sits at index 0.
	candidate := answer(t, r, stream(list, `{}`, `{"profiles":[{"id":"y","externalId":"run7f3a-profile-1"}]}`))
	if s, ok := minted.Resolve(got[0], candidate); s != "y" || !ok {
		t.Errorf("Resolve = %q, %v, want y, true", s, ok)
	}
}

func TestAnchors(t *testing.T) {
	cases := []struct {
		name      string
		exchanges []capture.Exchange
		want      []minted.Value
	}{{
		name: "a value the SDK sent",
		exchanges: []capture.Exchange{
			call(identify, `{"externalId":"user-42"}`, `{}`),
			stream(list, `{}`, `{"profiles":[{"id":"a","externalId":"user-7"},{"id":"x","externalId":"user-42"}]}`),
			call(get, `{"id":"x"}`, `{}`),
		},
		want: []minted.Value{{Exchange: 1, Captured: "x", Path: []minted.Step{
			{Field: 1, Index: 1, Anchor: map[string]string{"external_id": "user-42"}},
			{Field: 3, Index: -1},
		}}},
	}, {
		name: "a trait the SDK sent",
		exchanges: []capture.Exchange{
			call(identify, `{"externalId":"user-42","traits":{"email":"a@example.com"}}`, `{}`),
			stream(list, `{}`, `{"profiles":[{"id":"a"},{"id":"x","properties":{"email":"a@example.com"}}]}`),
			call(get, `{"id":"x"}`, `{}`),
		},
		want: []minted.Value{{Exchange: 1, Captured: "x", Path: []minted.Step{
			{Field: 1, Index: 1, Anchor: map[string]string{`properties.fields["email"].string_value`: "a@example.com"}},
			{Field: 3, Index: -1},
		}}},
	}, {
		// The new server mints its own, so a minted value can't name an item, even once a request
		// sent it back.
		name: "a minted value the SDK sent back",
		exchanges: []capture.Exchange{
			call(getByExternalID, `{"externalId":"user-42"}`, `{"profile":{"id":"p1"}}`),
			call(get, `{"id":"p1"}`, `{}`),
			stream(list, `{}`, `{"profiles":[{"id":"p1","projectId":"q9"}]}`),
			call(get, `{"id":"q9"}`, `{}`),
		},
		want: []minted.Value{
			{Exchange: 0, Captured: "p1", Path: []minted.Step{{Field: 1, Index: -1}, {Field: 3, Index: -1}}},
			{Exchange: 2, Captured: "q9", Path: []minted.Step{{Field: 1, Index: 0}, {Field: 5, Index: -1}}},
		},
	}, {
		// The anchor would pick the first profile, so the index names the item instead.
		name: "an anchor an earlier item shares",
		exchanges: []capture.Exchange{
			call(identify, `{"externalId":"run7f3a-profile-1"}`, `{}`),
			stream(list, `{}`, `{"profiles":[{"id":"a","externalId":"run7f3a-profile-1"},{"id":"x","externalId":"run7f3a-profile-1"}]}`),
			call(get, `{"id":"x"}`, `{}`),
		},
		want: []minted.Value{{Exchange: 1, Captured: "x", Path: []minted.Step{{Field: 1, Index: 1}, {Field: 3, Index: -1}}}},
	}}
	r := registry(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, find(t, r, tc.exchanges...)); diff != "" {
				t.Errorf("Find (-want +got):\n%s", diff)
			}
		})
	}
}

func TestResolveMissing(t *testing.T) {
	r := registry(t)
	inProfile := minted.Value{Captured: "p1", Path: []minted.Step{{Field: 1, Index: -1}, {Field: 3, Index: -1}}}
	byAnchor := minted.Value{Captured: "x", Path: []minted.Step{
		{Field: 1, Index: 0, Anchor: map[string]string{"external_id": "run7f3a-profile-1"}},
		{Field: 3, Index: -1},
	}}
	byIndex := minted.Value{Captured: "x", Path: []minted.Step{{Field: 1, Index: 1}, {Field: 3, Index: -1}}}
	cases := []struct {
		name   string
		v      minted.Value
		answer []*dynamicpb.Message
	}{
		{"no id", inProfile, answer(t, r, call(getByExternalID, `{}`, `{"profile":{"externalId":"run7f3a-profile-1"}}`))},
		{"an empty id", inProfile, answer(t, r, call(getByExternalID, `{}`, `{"profile":{"id":""}}`))},
		{"no profile", inProfile, answer(t, r, call(getByExternalID, `{}`, `{}`))},
		{"no answer", inProfile, nil},
		{"no item matches", byAnchor, answer(t, r, stream(list, `{}`, `{"profiles":[{"id":"y","externalId":"run7f3a-profile-2"}]}`))},
		{"too few items", byIndex, answer(t, r, stream(list, `{}`, `{"profiles":[{"id":"y"}]}`))},
		{"no path", minted.Value{Captured: "x"}, answer(t, r, call(getByExternalID, `{}`, `{"profile":{"id":"y"}}`))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if s, ok := minted.Resolve(tc.v, tc.answer); s != "" || ok {
				t.Errorf("Resolve = %q, %v, want \"\", false", s, ok)
			}
		})
	}
}

// The frames of a streaming answer are one list: items count across frames, and so do the values
// of a field each frame sets once, such as the next page's token.
func TestStreamingAnswerIsOneList(t *testing.T) {
	r := registry(t)
	got := find(t, r,
		stream(list, `{}`,
			`{"profiles":[{"id":"a"}],"nextPageToken":"t1"}`,
			`{"profiles":[{"id":"x"}],"nextPageToken":"t2"}`,
			`{"profiles":[{"id":"c"}]}`),
		call(get, `{"id":"x"}`, `{}`),
		stream(list, `{"pageToken":"t2"}`, `{}`),
	)
	want := []minted.Value{
		{Exchange: 0, Captured: "x", Path: []minted.Step{{Field: 1, Index: 1}, {Field: 3, Index: -1}}},
		{Exchange: 0, Captured: "t2", Path: []minted.Step{{Field: 2, Index: 1}}, PageToken: true},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Find (-want +got):\n%s", diff)
	}

	for name, candidate := range map[string]capture.Exchange{
		"one frame": stream(list, `{}`, `{"profiles":[{"id":"b"},{"id":"y"}],"nextPageToken":"u1"}`),
		"split differently": stream(list, `{}`,
			`{"profiles":[{"id":"b"}],"nextPageToken":"u1"}`,
			`{"nextPageToken":"u2"}`,
			`{"profiles":[{"id":"y"}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			if s, ok := minted.Resolve(got[0], answer(t, r, candidate)); s != "y" || !ok {
				t.Errorf("Resolve(profile id) = %q, %v, want y, true", s, ok)
			}
		})
	}
	split := answer(t, r, stream(list, `{}`, `{"nextPageToken":"u1"}`, `{"profiles":[{"id":"y"}],"nextPageToken":"u2"}`))
	if s, ok := minted.Resolve(got[1], split); s != "u2" || !ok {
		t.Errorf("Resolve(page token) = %q, %v, want u2, true", s, ok)
	}
}

// Hosted's project holds every run's profiles, so its List can need more pages than a fresh
// server's. A page token the fresh server doesn't answer is its last page: the later request
// asks for the first page again, which holds what hosted's later page did.
func TestResolveExhaustedPages(t *testing.T) {
	r := registry(t)
	values := find(t, r,
		stream(list, `{}`, `{"profiles":[{"id":"p1"}],"nextPageToken":"t1"}`),
		stream(list, `{"pageToken":"t1"}`, `{"profiles":[{"id":"p2","externalId":"run7f3a-profile-1"}]}`),
	)
	if len(values) != 1 || values[0].Captured != "t1" {
		t.Fatalf("Find = %+v, want the page token", values)
	}
	got, ok := minted.Resolve(values[0], answer(t, r, stream(list, `{}`, `{"profiles":[{"id":"q2","externalId":"run7f3a-profile-1"}]}`)))
	if !ok || got != "" {
		t.Errorf("Resolve = %q, %v; want the first page asked for again, \"\", true", got, ok)
	}
	got, ok = minted.Resolve(values[0], answer(t, r, stream(list, `{}`, `{"profiles":[{"id":"q2"}],"nextPageToken":"u1"}`)))
	if !ok || got != "u1" {
		t.Errorf("Resolve = %q, %v; want the fresh server's token, \"u1\", true", got, ok)
	}
}
