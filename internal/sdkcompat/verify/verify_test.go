package verify_test

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
	"github.com/pug-sh/pug/internal/sdkcompat/verify"
)

const (
	batchCreate       = "/sdk.events.v1.EventsService/BatchCreate"
	batchIdentify     = "/sdk.profiles.v1.ProfilesSDKService/BatchIdentify"
	getByExternalID   = "/shared.profiles.v1.ProfilesService/GetByExternalId"
	deleteDataSubject = "/shared.profiles.v1.ProfilesService/DeleteDataSubject"
	checkCompat       = "/public.protocol.v1.ProtocolService/CheckCompatibility"

	runID = "sdkcheck-0123456789abcdef"
	id1   = "0d9b7a8e-1c1f-4c55-9a0e-5f1d6c2b3a41"
	id2   = "8b1f5e2a-3c4d-4e5f-8a9b-0c1d2e3f4a5b"
	id3   = "5c6d7e8f-9a0b-4c1d-8e2f-3a4b5c6d7e8f" // another run's event
)

var (
	keys = capture.Keys{Public: "pub_00112233445566778899", Private: "prv_99887766554433221100"}
	// occur is when the capture's events happened.
	occur = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
)

// post is a JSON request to path, sent with the public key, and its successful JSON answer.
func post(path, body, answer string) capture.Exchange {
	return capture.Exchange{
		Request: capture.Request{Method: http.MethodPost, Path: path, Body: []byte(body),
			Header: http.Header{"Content-Type": {"application/json"}, "X-Api-Key": {"{{public_key}}"}}},
		Response: capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(answer)},
	}
}

// sent is a BatchCreate of one event, id1 by run-u1 at occur, with fields spliced in; its
// answer accepted it.
func sent(fields string) capture.Exchange {
	return post(batchCreate, `{"events":[{"eventId":"`+id1+`","kind":"page_view","distinctId":"run-u1",`+
		`"occurTime":"2026-12-08T10:00:00Z"`+fields+`}]}`, `{"accepted":1}`)
}

// stored is an event as the read API shows it.
func stored(id, kind, distinctID string, at time.Time, props map[string]any) *activityv1.ActivityEvent {
	s, err := structpb.NewStruct(props)
	if err != nil {
		panic(err)
	}
	return activityv1.ActivityEvent_builder{EventId: proto.String(id), Kind: proto.String(kind),
		DistinctId: proto.String(distinctID), OccurTime: timestamppb.New(at), CustomProperties: s}.Build()
}

func profile(externalID string, props map[string]any) *profilesv1.Profile {
	s, err := structpb.NewStruct(props)
	if err != nil {
		panic(err)
	}
	return profilesv1.Profile_builder{Id: proto.String("p-" + externalID), ExternalId: proto.String(externalID), Properties: s}.Build()
}

// fakeAPI is hosted's read API: the events and profiles it holds, and every read it received.
type fakeAPI struct {
	mu        sync.Mutex
	events    []*activityv1.ActivityEvent
	hidden    int // explorer reads that list nothing before the events show
	profiles  map[string]*profilesv1.Profile
	challenge bool
	deny      bool // refuse every read as unauthenticated
	// deletions scripts GetDeletionRequest: each request id's statuses, one a read, the last
	// repeating. A FAILED answer gives the error "no identifiers". A request id the script lacks
	// reads COMPLETED, unless unknownRequests, which answers it not found.
	deletions       map[string][]profilesv1.ComplianceRequestStatus
	unknownRequests bool
	unavailable     int            // GetDeletionRequest reads that fail as unavailable before any is answered
	deletionCode    connect.Code   // when set, every GetDeletionRequest read fails with it
	breakAfter      int            // when set, every GetDeletionRequest read after this many fails as unavailable
	stall           map[string]int // GetDeletionRequest reads of a request id that hang until the caller gives up, before it is answered

	explorerReads []*activityv1.GetEventExplorerRequest
	profileReads  []*profilesv1.GetByExternalIdRequest
	deletionReads []string // each GetDeletionRequest's request id
	log           []string // every read in order, as its procedure and what it named
	keys          []string // each read's x-api-key
}

func (f *fakeAPI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(activityv1connect.NewActivityServiceHandler(activity{f: f}))
	mux.Handle(profilesv1connect.NewProfilesServiceHandler(profiles{f: f}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		challenge := f.challenge
		f.mu.Unlock()
		if challenge {
			w.Header().Set("Cf-Mitigated", "challenge")
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<html>Just a moment...</html>")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type activity struct {
	activityv1connect.UnimplementedActivityServiceHandler
	f *fakeAPI
}

// GetEventExplorer lists the events inside the request's time range, two to a page.
func (a activity) GetEventExplorer(_ context.Context, req *connect.Request[activityv1.GetEventExplorerRequest]) (*connect.Response[activityv1.GetEventExplorerResponse], error) {
	f := a.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.explorerReads = append(f.explorerReads, req.Msg)
	f.log = append(f.log, "GetEventExplorer")
	f.keys = append(f.keys, req.Header().Get("X-Api-Key"))
	if f.deny {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid API key"))
	}
	if f.hidden > 0 {
		f.hidden--
		return connect.NewResponse(activityv1.GetEventExplorerResponse_builder{}.Build()), nil
	}
	from, to := req.Msg.GetTimeRange().GetFrom().AsTime(), req.Msg.GetTimeRange().GetTo().AsTime()
	var in []*activityv1.ActivityEvent
	for _, e := range f.events {
		if t := e.GetOccurTime().AsTime(); !t.Before(from) && !t.After(to) {
			in = append(in, e)
		}
	}
	start, _ := strconv.Atoi(req.Msg.GetPageToken())
	end := min(start+2, len(in))
	page := activityv1.GetEventExplorerResponse_builder{Events: in[start:end]}
	if end < len(in) {
		page.NextPageToken = proto.String(strconv.Itoa(end))
	}
	return connect.NewResponse(page.Build()), nil
}

type profiles struct {
	profilesv1connect.UnimplementedProfilesServiceHandler
	f *fakeAPI
}

func (p profiles) GetByExternalId(_ context.Context, req *connect.Request[profilesv1.GetByExternalIdRequest]) (*connect.Response[profilesv1.GetByExternalIdResponse], error) {
	f := p.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.profileReads = append(f.profileReads, req.Msg)
	f.log = append(f.log, "GetByExternalId "+req.Msg.GetExternalId())
	f.keys = append(f.keys, req.Header().Get("X-Api-Key"))
	if f.deny {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid API key"))
	}
	pr, ok := f.profiles[req.Msg.GetExternalId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("profile not found"))
	}
	return connect.NewResponse(profilesv1.GetByExternalIdResponse_builder{Profile: pr}.Build()), nil
}

func (p profiles) GetDeletionRequest(ctx context.Context, req *connect.Request[profilesv1.GetDeletionRequestRequest]) (*connect.Response[profilesv1.GetDeletionRequestResponse], error) {
	f := p.f
	f.mu.Lock()
	id := req.Msg.GetRequestId()
	n := 0 // reads of id before this one
	for _, r := range f.deletionReads {
		if r == id {
			n++
		}
	}
	f.deletionReads = append(f.deletionReads, id)
	f.log = append(f.log, "GetDeletionRequest "+id)
	f.keys = append(f.keys, req.Header().Get("X-Api-Key"))
	if f.stall[id] > 0 {
		f.stall[id]--
		f.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
		return nil, connect.NewError(connect.CodeDeadlineExceeded, errors.New("stalled"))
	}
	defer f.mu.Unlock()
	if f.breakAfter > 0 && len(f.deletionReads) > f.breakAfter {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("upstream connect error"))
	}
	if f.deny {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid API key"))
	}
	if f.unavailable > 0 {
		f.unavailable--
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("upstream connect error"))
	}
	if f.deletionCode != 0 {
		return nil, connect.NewError(f.deletionCode, errors.New("refused"))
	}
	script, ok := f.deletions[id]
	if !ok {
		if f.unknownRequests {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("deletion request not found"))
		}
		script = []profilesv1.ComplianceRequestStatus{profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_COMPLETED}
	}
	status := script[min(n, len(script)-1)]
	resp := profilesv1.GetDeletionRequestResponse_builder{RequestId: proto.String(id), Status: status.Enum()}
	if status == profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_FAILED {
		resp.Error = proto.String("no identifiers")
	}
	return connect.NewResponse(resp.Build()), nil
}

// check is one verify run: a capture of exchanges read back from api.
type check struct {
	exchanges []capture.Exchange
	api       *fakeAPI
	mode      string          // release when empty
	timeout   time.Duration   // 2s when zero
	erasures  time.Duration   // how long it waits for the erasures; 2s when zero
	ctx       context.Context // the test's when nil
	opts      func(*verify.Options)
	extra     map[string][]byte // files written beside capture.json
}

// run verifies the check's capture and returns the report and the capture's directory.
func (c check) run(t *testing.T) (verify.Report, string) {
	t.Helper()
	rep, dir, err := c.runErr(t)
	if err != nil {
		t.Fatal(err)
	}
	return rep, dir
}

func (c check) runErr(t *testing.T) (verify.Report, string, error) {
	t.Helper()
	dir := t.TempDir()
	capt := &capture.Capture{Format: capture.Format, SDK: "sdk-test", Version: "1.2.3", ProtoCommit: "abc123",
		CapturedAt: occur.Add(time.Minute), Server: capture.Server{URL: "https://api.pugs.dev"}, RunID: runID,
		Exchanges: c.exchanges}
	if err := capt.Write(dir); err != nil {
		t.Fatal(err)
	}
	for name, b := range c.extra {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	descriptors := writeDescriptors(t, descriptorSet())
	api := c.api
	if api == nil {
		api = &fakeAPI{}
	}
	srv := httptest.NewServer(api.handler())
	t.Cleanup(srv.Close)
	opt := verify.Options{Dir: dir, Descriptors: descriptors, ReadURL: srv.URL,
		Mode: cmp.Or(c.mode, "release"), Keys: keys, Timeout: cmp.Or(c.timeout, 2*time.Second),
		ErasureTimeout: cmp.Or(c.erasures, 2*time.Second), HTTPClient: srv.Client()}
	if c.opts != nil {
		c.opts(&opt)
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = t.Context()
	}
	rep, err := verify.Run(ctx, opt)
	return rep, dir, err
}

// descriptorSet describes what the tests' SDK calls.
func descriptorSet() *descriptorpb.FileDescriptorSet {
	return protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto,
		sdkprofilesv1.File_sdk_profiles_v1_profiles_proto, profilesv1.File_shared_profiles_v1_profiles_proto,
		activityv1.File_shared_activity_v1_activity_proto, protocolv1.File_public_protocol_v1_protocol_proto)
}

// writeDescriptors writes set where Options.Descriptors can name it.
func writeDescriptors(t *testing.T, set *descriptorpb.FileDescriptorSet) string {
	t.Helper()
	b, err := proto.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sdk-protos.binpb")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func wantPassed(t *testing.T, rep verify.Report) {
	t.Helper()
	if !rep.Passed() {
		t.Errorf("didn't pass: %q", rep.Problems)
	}
}

// wantProblem fails unless one problem holds every part.
func wantProblem(t *testing.T, rep verify.Report, parts ...string) {
	t.Helper()
	for _, p := range rep.Problems {
		if containsAll(p, parts) {
			return
		}
	}
	t.Errorf("no problem holds %q; problems: %q", parts, rep.Problems)
}

func wantNote(t *testing.T, rep verify.Report, parts ...string) {
	t.Helper()
	for _, n := range rep.Notes {
		if containsAll(n, parts) {
			return
		}
	}
	t.Errorf("no note holds %q; notes: %q", parts, rep.Notes)
}

func containsAll(s string, parts []string) bool {
	for _, part := range parts {
		if !strings.Contains(s, part) {
			return false
		}
	}
	return true
}

// passing is a capture of two events, sent twice as a retried batch would, and two identifies,
// and an API that shows all of them.
func passing() check {
	events := `{"events":[` +
		`{"eventId":"` + id1 + `","kind":"page_view","distinctId":"run-u1","sessionId":"` + id2 + `","occurTime":"2026-12-08T10:00:00Z",` +
		`"customProperties":{"sdkcheck_run":{"stringValue":"` + runID + `"},"plan":{"stringValue":"pro"},` +
		`"n":{"intValue":"3"},"price":{"doubleValue":9.5},"beta":{"boolValue":true}}},` +
		`{"eventId":"` + strings.ToUpper(id2) + `","kind":"signup","distinctId":"run-u1","occurTime":"2026-12-08T10:00:01Z",` +
		`"customProperties":{"sdkcheck_run":{"stringValue":"` + runID + `"}}}]}`
	return check{
		exchanges: []capture.Exchange{
			post(batchCreate, events, `{"accepted":2}`),
			post(batchIdentify, `{"identifies":[{"externalId":"run-u1","traits":{"plan":"pro","seats":3}}]}`, `{"accepted":1}`),
			post(batchIdentify, `{"identifies":[{"externalId":"run-u1","traits":{"plan":"team"}}]}`, `{"accepted":1}`),
			post(batchCreate, events, `{"accepted":2}`),
		},
		api: &fakeAPI{
			events: []*activityv1.ActivityEvent{
				stored(id3, "page_view", "other-run", occur, nil),
				stored(id1, "page_view", "run-u1", occur, map[string]any{"sdkcheck_run": runID, "plan": "pro", "n": 3, "price": 9.5, "beta": true}),
				stored(id2, "signup", "run-u1", occur.Add(time.Second), map[string]any{"sdkcheck_run": runID}),
			},
			// A later identify's trait wins, and the profile may hold more than the run set.
			profiles: map[string]*profilesv1.Profile{"run-u1": profile("run-u1", map[string]any{"plan": "team", "seats": 3, "country": "IN"})},
		},
	}
}

func TestVerifyPasses(t *testing.T) {
	rep, dir := passing().run(t)
	wantPassed(t, rep)
	for _, name := range []string{"descriptors.binpb.gz", "readable.json", "capture.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An SDK whose protos predate invalid_events reads the answer to its refused event as a count
// alone. The check takes the count, says so, and still reads back every other event.
func TestVerifyRefusalBeforeTheListing(t *testing.T) {
	const refusedID = "6e7f8a9b-0c1d-4e2f-9a3b-4c5d6e7f8a9b"
	set := descriptorSet()
	for _, f := range set.GetFile() {
		for _, m := range f.GetMessageType() {
			if f.GetPackage() == "sdk.events.v1" && m.GetName() == "BatchCreateResponse" {
				m.Field = slices.DeleteFunc(m.Field, func(fd *descriptorpb.FieldDescriptorProto) bool {
					return fd.GetName() == "invalid_events"
				})
			}
		}
	}
	c := passing()
	c.exchanges = append(c.exchanges, post(batchCreate, `{"events":[{"eventId":"`+refusedID+`","kind":"page_view",`+
		`"distinctId":"run-u1","occurTime":"2026-12-08T10:00:02Z","customProperties":{`+
		`"sdkcheck_run":{"stringValue":"`+runID+`"},"sdkcheck_expect":{"stringValue":"refused"}}}]}`,
		`{"dropped":1,"droppedByReason":{"invalid_event":1},`+
			`"invalidEvents":[{"index":0,"violations":["event.kind: does not match regex pattern"]}]}`))
	c.opts = func(o *verify.Options) { o.Descriptors = writeDescriptors(t, set) }
	rep, _ := c.run(t)
	wantPassed(t, rep)
	wantNote(t, rep, "predate invalid_events", "the refused event (event 0) was dropped")
}

func TestVerifyIncludeBots(t *testing.T) {
	c := passing()
	rep, _ := c.run(t)
	wantPassed(t, rep)
	c.api.mu.Lock()
	defer c.api.mu.Unlock()
	// Everything shows at once, so one round reads it: two pages of events, then the profile.
	if len(c.api.explorerReads) != 2 || len(c.api.profileReads) != 1 {
		t.Fatalf("%d explorer reads and %d profile reads, want two pages and one profile", len(c.api.explorerReads), len(c.api.profileReads))
	}
	for i, r := range c.api.explorerReads {
		if !r.GetIncludeBots() || r.GetPageSize() != 1000 {
			t.Errorf("explorer read %d: include_bots %v, page_size %d", i, r.GetIncludeBots(), r.GetPageSize())
		}
	}
	for i, r := range c.api.profileReads {
		if !r.GetIncludeBots() {
			t.Errorf("profile read %d leaves out bots", i)
		}
	}
	for i, k := range c.api.keys {
		if k != keys.Private {
			t.Errorf("read %d sent key %q, want the private key", i, k)
		}
	}
}

func TestVerifyStructValues(t *testing.T) {
	for _, tc := range []struct {
		name, sent string // the property v as the request set it
		stored     any    // v as the read API shows it; nil for none
		problem    bool
		note       bool
	}{
		{"timestamp to the millisecond", `{"timestampValue":"2026-12-08T10:00:00.123456789Z"}`, "2026-12-08T10:00:00.123Z", false, false},
		{"timestamp a millisecond off", `{"timestampValue":"2026-12-08T10:00:00.123456789Z"}`, "2026-12-08T10:00:00.124Z", true, false},
		// The driver truncates toward zero, so before 1970 a fraction of a millisecond goes up.
		{"timestamp before 1970", `{"timestampValue":"1969-12-31T23:59:59.9995Z"}`, "1970-01-01T00:00:00Z", false, false},
		{"timestamp before 1970 rounded down", `{"timestampValue":"1969-12-31T23:59:59.9995Z"}`, "1969-12-31T23:59:59.999Z", true, false},
		{"duration in seconds", `{"durationValue":"1.500s"}`, 1.5, false, false},
		{"duration changed", `{"durationValue":"1.500s"}`, 1.6, true, false},
		{"int at 2^53", `{"intValue":"9007199254740992"}`, float64(9007199254740992), false, false},
		{"int at 2^53 changed", `{"intValue":"9007199254740992"}`, float64(9007199254740990), true, false},
		{"int beyond 2^53", `{"intValue":"9007199254740993"}`, float64(9007199254740992), false, true},
		{"negative int beyond 2^53", `{"intValue":"-9007199254740993"}`, float64(-9007199254740992), false, true},
		{"double", `{"doubleValue":2.5}`, 2.5, false, false},
		{"double changed", `{"doubleValue":2.5}`, 2.25, true, false},
		{"bool changed", `{"boolValue":true}`, false, true, false},
		{"string changed", `{"stringValue":"pro"}`, "free", true, false},
		{"string shown as a number", `{"stringValue":"3"}`, 3, true, false},
		{"missing", `{"stringValue":"pro"}`, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := map[string]any{}
			if tc.stored != nil {
				props["v"] = tc.stored
			}
			rep, _ := check{
				exchanges: []capture.Exchange{sent(`,"customProperties":{"v":` + tc.sent + `}`)},
				api:       &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, props)}},
			}.run(t)
			if tc.problem {
				wantProblem(t, rep, `custom_properties["v"]`, id1, "exchange 0, event 0")
			} else {
				wantPassed(t, rep)
			}
			if tc.note {
				wantNote(t, rep, `custom_properties["v"]`, id1, "2^53")
			} else if len(rep.Notes) != 0 {
				t.Errorf("notes %q, want none", rep.Notes)
			}
		})
	}
}

func TestVerifyDistinctIDRules(t *testing.T) {
	cookieless := []string{`"distinctId":"run-u1"`, `"cookieless":true`}
	crawler := []string{`"kind":"page_view"`, `"kind":"crawler_request"`}
	for _, tc := range []struct {
		name                 string
		edit                 []string // old, new pairs replaced in the request body
		storedKind, storedID string
		problem              []string
	}{
		{"cookieless", cookieless, "page_view", "cookieless-3f2a9c", nil},
		{"cookieless shown under another id", cookieless, "page_view", "run-u1", []string{"distinct_id", "cookieless-"}},
		{"crawler", crawler, "crawler_request", "crawler-gptbot", nil},
		{"crawler shown without its prefix", crawler, "crawler_request", "gptbot", []string{"distinct_id", "crawler-"}},
		{"another distinct id", nil, "page_view", "run-u2", []string{"distinct_id", `"run-u1"`, `"run-u2"`}},
		{"another kind", nil, "screen_view", "run-u1", []string{"kind", `"page_view"`, `"screen_view"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := sent("")
			ex.Request.Body = []byte(strings.NewReplacer(tc.edit...).Replace(string(ex.Request.Body)))
			rep, _ := check{
				exchanges: []capture.Exchange{ex},
				api:       &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, tc.storedKind, tc.storedID, occur, nil)}},
			}.run(t)
			if tc.problem == nil {
				wantPassed(t, rep)
				return
			}
			wantProblem(t, rep, append(tc.problem, id1)...)
		})
	}
}

func TestVerifyPollsUntilVisible(t *testing.T) {
	t.Run("shows on the third read", func(t *testing.T) {
		api := &fakeAPI{hidden: 2, events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)}}
		rep, _ := check{exchanges: []capture.Exchange{sent("")}, api: api}.run(t)
		wantPassed(t, rep)
		api.mu.Lock()
		defer api.mu.Unlock()
		if len(api.explorerReads) < 3 {
			t.Errorf("%d explorer reads, want 3", len(api.explorerReads))
		}
	})
	t.Run("never shows", func(t *testing.T) {
		api := &fakeAPI{hidden: 1 << 30}
		rep, _ := check{exchanges: []capture.Exchange{sent("")}, api: api, timeout: 300 * time.Millisecond}.run(t)
		wantProblem(t, rep, "exchange 0, event 0", id1, "not readable after 300ms")
	})
	t.Run("a profile that never shows", func(t *testing.T) {
		rep, _ := check{
			exchanges: []capture.Exchange{post(batchIdentify, `{"identifies":[{"externalId":"run-u1","traits":{"plan":"pro"}}]}`, `{"accepted":1}`)},
			timeout:   300 * time.Millisecond,
		}.run(t)
		wantProblem(t, rep, `profile "run-u1"`, "exchange 0", "not readable after 300ms")
	})
	t.Run("a trait the profile never gets", func(t *testing.T) {
		rep, _ := check{
			exchanges: []capture.Exchange{post(batchIdentify, `{"identifies":[{"externalId":"run-u1","traits":{"plan":"pro","seats":3}}]}`, `{"accepted":1}`)},
			api:       &fakeAPI{profiles: map[string]*profilesv1.Profile{"run-u1": profile("run-u1", map[string]any{"plan": "free"})}},
			timeout:   300 * time.Millisecond,
		}.run(t)
		wantProblem(t, rep, `profile "run-u1"`, `properties["plan"]`, `"pro"`, `"free"`)
		wantProblem(t, rep, `profile "run-u1"`, `properties["seats"]`, "none")
	})
}

// erasing is a run that erases the profile it identified, and with it the event its anonymous ID
// sent: exchange 2 asks, and its answer names request r1.
func erasing() []capture.Exchange {
	return []capture.Exchange{
		post(batchCreate, `{"events":[{"eventId":"`+id1+`","kind":"page_view","distinctId":"anon-7","occurTime":"2026-12-08T10:00:00Z"}]}`, `{"accepted":1}`),
		post(batchIdentify, `{"identifies":[{"externalId":"run-erase","anonymousId":"anon-7","traits":{"plan":"pro"}}]}`, `{"accepted":1}`),
		post(deleteDataSubject, `{"externalId":"run-erase"}`, `{"requestId":"r1","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`),
	}
}

const (
	pending    = profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PENDING
	processing = profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PROCESSING
	completed  = profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_COMPLETED
	failed     = profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_FAILED
)

// count is how many times s holds v.
func count(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

// An erasure runs after its answer, and until it completes the profile's events still read back,
// so verify reads nothing back until every erasure the run asked for has completed. A check
// script erases twice, so the wait mustn't end at the first.
func TestVerifyWaitsForErasure(t *testing.T) {
	exchanges := append(erasing(),
		post(deleteDataSubject, `{"externalId":"run-erase-2"}`, `{"requestId":"r2","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`))
	api := &fakeAPI{deletions: map[string][]profilesv1.ComplianceRequestStatus{
		"r1": {pending, processing, completed},
		"r2": {pending, pending, pending, pending, completed},
	}}
	rep, _ := check{exchanges: exchanges, api: api}.run(t)
	wantPassed(t, rep)
	log := readLog(api)
	if r1, r2 := count(log, "GetDeletionRequest r1"), count(log, "GetDeletionRequest r2"); r1 != 3 || r2 != 5 {
		t.Errorf("read r1 %d times and r2 %d times, want 3 and 5, each until it completed", r1, r2)
	}
	last := -1 // the read that found the last erasure completed
	for i, read := range log {
		if strings.HasPrefix(read, "GetDeletionRequest ") {
			last = i
		}
	}
	for i, read := range log[:last+1] {
		if !strings.HasPrefix(read, "GetDeletionRequest ") {
			t.Errorf("read %d, %q, came before the erasures completed; reads: %q", i, read, log)
		}
	}
	if !slices.Contains(log, "GetByExternalId run-erase") {
		t.Errorf("never read the erased profile back; reads: %q", log)
	}
}

func TestVerifyErasureFailed(t *testing.T) {
	api := &fakeAPI{deletions: map[string][]profilesv1.ComplianceRequestStatus{"r1": {failed}}}
	rep, _ := check{exchanges: erasing(), api: api}.run(t)
	wantProblem(t, rep, `erasure request "r1" (exchange 2)`, "FAILED", "no identifiers")
	// A failed erasure won't complete, so it isn't read again.
	if n := count(readLog(api), "GetDeletionRequest r1"); n != 1 {
		t.Errorf("read r1 %d times, want 1", n)
	}
}

func TestVerifyErasureTimesOut(t *testing.T) {
	api := &fakeAPI{deletions: map[string][]profilesv1.ComplianceRequestStatus{"r1": {pending, processing}}}
	rep, _ := check{exchanges: erasing(), api: api, erasures: 300 * time.Millisecond}.run(t)
	wantProblem(t, rep, `erasure request "r1" (exchange 2)`, "still PROCESSING after 300ms")
}

func TestVerifyErasureNotFound(t *testing.T) {
	api := &fakeAPI{unknownRequests: true}
	rep, _ := check{exchanges: erasing(), api: api}.run(t)
	wantProblem(t, rep, `erasure request "r1" (exchange 2): not found`)
	// Hosted doesn't forget a request, so asking again can't find it.
	if n := count(readLog(api), "GetDeletionRequest r1"); n != 1 {
		t.Errorf("read r1 %d times, want 1", n)
	}
}

// An answer that asking again can't change is reported at once, not at the timeout: a bad key
// would otherwise cost every run the whole wait.
func TestVerifyErasureRefused(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeUnauthenticated, connect.CodePermissionDenied, connect.CodeInvalidArgument} {
		t.Run(code.String(), func(t *testing.T) {
			api := &fakeAPI{deletionCode: code}
			rep, _ := check{exchanges: erasing(), api: api}.run(t)
			wantProblem(t, rep, `erasure request "r1" (exchange 2): `+code.String()+": refused")
			if n := count(readLog(api), "GetDeletionRequest r1"); n != 1 {
				t.Errorf("read r1 %d times, want 1", n)
			}
		})
	}
}

// A read that fails is tried again until the timeout, since hosted can be unavailable for a moment
// during a wait of minutes.
func TestVerifyErasureReadFails(t *testing.T) {
	t.Run("for a while", func(t *testing.T) {
		api := &fakeAPI{unavailable: 2}
		rep, _ := check{exchanges: erasing(), api: api}.run(t)
		wantPassed(t, rep)
		if n := count(readLog(api), "GetDeletionRequest r1"); n != 3 {
			t.Errorf("read r1 %d times, want 3", n)
		}
	})
	t.Run("until the timeout", func(t *testing.T) {
		rep, _ := check{exchanges: erasing(), api: &fakeAPI{unavailable: 1000}, erasures: 300 * time.Millisecond}.run(t)
		wantProblem(t, rep, `erasure request "r1" (exchange 2): unread after 300ms`, "upstream connect error")
	})
	// A status read before the failures isn't the news: the erasure may have completed since.
	t.Run("after a status", func(t *testing.T) {
		api := &fakeAPI{deletions: map[string][]profilesv1.ComplianceRequestStatus{"r1": {pending}}, breakAfter: 1}
		rep, _ := check{exchanges: erasing(), api: api, erasures: 300 * time.Millisecond}.run(t)
		wantProblem(t, rep, `erasure request "r1" (exchange 2): unread after 300ms`, "upstream connect error", "(it last read PENDING)")
	})
}

// A read that stalls ends at its own deadline, and the wait goes on to read the other erasures and
// to read it again.
func TestVerifyErasureReadStalls(t *testing.T) {
	exchanges := append(erasing(),
		post(deleteDataSubject, `{"externalId":"run-erase-2"}`, `{"requestId":"r2","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`))
	api := &fakeAPI{stall: map[string]int{"r1": 1}}
	rep, _ := check{exchanges: exchanges, api: api}.run(t)
	wantPassed(t, rep)
	if r1, r2 := count(readLog(api), "GetDeletionRequest r1"), count(readLog(api), "GetDeletionRequest r2"); r1 != 2 || r2 != 1 {
		t.Errorf("read r1 %d times and r2 %d times, want 2 and 1", r1, r2)
	}
}

func TestVerifyErasedProfile(t *testing.T) {
	exchanges := erasing()
	t.Run("not found", func(t *testing.T) {
		rep, _ := check{exchanges: exchanges}.run(t)
		wantPassed(t, rep)
		wantNote(t, rep, "1 event", "erased")
	})
	t.Run("still found", func(t *testing.T) {
		rep, _ := check{
			exchanges: exchanges,
			api:       &fakeAPI{profiles: map[string]*profilesv1.Profile{"run-erase": profile("run-erase", nil)}},
			timeout:   300 * time.Millisecond,
		}.run(t)
		wantProblem(t, rep, `profile "run-erase"`, "erased", "still readable after 300ms")
	})
}

func TestVerifyMainRunMustNotErase(t *testing.T) {
	erased := post(deleteDataSubject, `{"externalId":"run-erase"}`, `{"requestId":"r1","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`)
	// What the proxy of a main run answers in upstream's place.
	refused := erased
	refused.Response = capture.Response{Status: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"code":"permission_denied","message":"sdkcheck: only release and backfill runs erase"}`)}
	api := func() *fakeAPI {
		return &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)}}
	}
	t.Run("refused by the proxy", func(t *testing.T) {
		rep, _ := check{exchanges: []capture.Exchange{sent(""), refused}, api: api(), mode: "main"}.run(t)
		wantProblem(t, rep, "a main run asked to erase", "exchange 1;")
	})
	// A proxy started for a release run lets it through, and the check still catches it. It doesn't
	// wait for the erasure, which could take the whole erasure timeout of a run already failed.
	t.Run("let through", func(t *testing.T) {
		a := api()
		rep, _ := check{exchanges: []capture.Exchange{sent(""), erased}, api: a, mode: "main"}.run(t)
		wantProblem(t, rep, "a main run asked to erase", "exchange 1;")
		if n := count(readLog(a), "GetDeletionRequest r1"); n != 0 {
			t.Errorf("read r1 %d times, want none", n)
		}
	})
	t.Run("backfill", func(t *testing.T) {
		rep, _ := check{exchanges: []capture.Exchange{sent(""), erased}, api: api(), mode: "backfill"}.run(t)
		wantPassed(t, rep)
	})
}

func TestVerifyFindsKeyInBody(t *testing.T) {
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = io.WriteString(w, `{"events":[{"eventId":"`+id1+`","kind":"page_view","distinctId":"run-u1",`+
		`"occurTime":"2026-12-08T10:00:00Z","customProperties":{"key":{"stringValue":"`+keys.Private+`"}}}]}`)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ex := post(batchCreate, "", `{"accepted":1}`)
	ex.Request.Body = gz.Bytes()
	ex.Request.Header.Set("Content-Encoding", "gzip")
	rep, dir := check{
		exchanges: []capture.Exchange{ex},
		// Read back otherwise, so a problem quotes the value sent.
		api: &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, map[string]any{"key": "other"})}},
	}.run(t)
	wantProblem(t, rep, "exchange 0 request body holds an API key")
	wantProblem(t, rep, `custom_properties["key"]`, capture.PrivateKeyPlaceholder)
	for _, s := range append(rep.Problems, rep.Notes...) {
		if strings.Contains(s, keys.Private) {
			t.Errorf("the report shows the key: %q", s)
		}
	}
	// The directory is uploaded whatever the result, so the files holding the key go.
	for _, name := range []string{"capture.json", "readable.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", name, err)
		}
	}
	wantNote(t, rep, "capture.json and readable.json were deleted, so the directory keeps no API key")
}

// A key outside capture.json and readable.json is still there once they go, so the report can't
// say the directory keeps none.
func TestVerifyKeyOutsideTheCapture(t *testing.T) {
	rep, _ := check{
		exchanges: []capture.Exchange{sent("")},
		api:       &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)}},
		extra:     map[string][]byte{"notes.txt": []byte(keys.Public)},
	}.run(t)
	wantProblem(t, rep, "notes.txt holds an API key")
	wantProblem(t, rep, "may still hold an API key outside capture.json and readable.json")
	wantNote(t, rep, "capture.json and readable.json were deleted")
	for _, n := range rep.Notes {
		if strings.Contains(n, "keeps no API key") {
			t.Errorf("a note says the directory keeps no key: %q", n)
		}
	}
}

func TestVerifyNamesCloudflareChallenge(t *testing.T) {
	t.Run("on the read-back", func(t *testing.T) {
		start := time.Now()
		rep, _ := check{exchanges: []capture.Exchange{sent("")}, api: &fakeAPI{challenge: true}, timeout: 10 * time.Second}.run(t)
		wantProblem(t, rep, "Cloudflare challenged the runner")
		// Waiting can't get past a challenge.
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("took %s to give up", took)
		}
	})
	// The read-back would be challenged too, so the challenge is reported once.
	t.Run("waiting for an erasure", func(t *testing.T) {
		start := time.Now()
		rep, _ := check{exchanges: erasing(), api: &fakeAPI{challenge: true}, timeout: 10 * time.Second, erasures: 10 * time.Second}.run(t)
		var challenged []string
		for _, p := range rep.Problems {
			if strings.Contains(p, "Cloudflare challenged the runner") {
				challenged = append(challenged, p)
			}
		}
		if len(challenged) != 1 {
			t.Errorf("%d problems name the challenge, want 1: %q", len(challenged), rep.Problems)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("took %s to give up", took)
		}
	})
	t.Run("in the capture", func(t *testing.T) {
		ex := sent("")
		ex.Response = capture.Response{Status: http.StatusForbidden,
			Header: http.Header{"Content-Type": {"text/html"}, "Cf-Mitigated": {"challenge"}}, Body: []byte("<html>")}
		rep, _ := check{exchanges: []capture.Exchange{ex, sent("")},
			api: &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)}}}.run(t)
		wantProblem(t, rep, "exchange 0", "Cloudflare challenged the runner")
	})
}

func TestVerifyRefusesAnEmptyCapture(t *testing.T) {
	rep, _ := check{exchanges: []capture.Exchange{
		post(getByExternalID, `{"externalId":"run-u1","includeBots":true}`, `{"profile":{"id":"p1","externalId":"run-u1"}}`),
	}}.run(t)
	wantProblem(t, rep, "no accepted event")
}

func TestRunRejectsBadOptions(t *testing.T) {
	for name, edit := range map[string]func(*verify.Options){
		"an unknown mode": func(o *verify.Options) { o.Mode = "nightly" },
		"no private key":  func(o *verify.Options) { o.Keys.Private = "" },
		"no read URL":     func(o *verify.Options) { o.ReadURL = "" },
	} {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)}}
			if _, _, err := (check{exchanges: []capture.Exchange{sent("")}, api: api, opts: edit}).runErr(t); err == nil {
				t.Error("Run accepted it")
			}
		})
	}
}

// The CLI renders whatever report Run returns with the capture's exchanges, so a report that
// stopped before checking anything still replaces the keys a path can hold, and so does the
// error, which may quote what it refused.
func TestRunKeysAReportThatStoppedEarly(t *testing.T) {
	ex := post("/v1/"+keys.Public+"/"+keys.Private, `{}`, `{}`)
	for name, edit := range map[string]func(*verify.Options){
		"an unknown mode":      func(o *verify.Options) { o.Mode = "nightly" },
		"a mode that is a key": func(o *verify.Options) { o.Mode = keys.Private },
		"no read URL":          func(o *verify.Options) { o.ReadURL = "" },
		"no capture to load":   func(o *verify.Options) { o.Dir = filepath.Join(o.Dir, "missing") },
	} {
		t.Run(name, func(t *testing.T) {
			rep, _, err := check{exchanges: []capture.Exchange{ex}, opts: edit}.runErr(t)
			if err == nil {
				t.Fatal("Run accepted it")
			}
			md := rep.Markdown(&capture.Capture{Exchanges: []capture.Exchange{ex}})
			for what, s := range map[string]string{"the error": err.Error(), "the Markdown": md} {
				if strings.Contains(s, keys.Public) || strings.Contains(s, keys.Private) {
					t.Errorf("%s shows a key: %s", what, s)
				}
			}
			if want := "/v1/" + capture.PublicKeyPlaceholder + "/" + capture.PrivateKeyPlaceholder; !strings.Contains(md, want) {
				t.Errorf("the Markdown doesn't show the path as %s:\n%s", want, md)
			}
		})
	}
}

// The read covers five minutes either side of the run's events and lasts until now: a stored
// time can be a fraction of a millisecond before the one sent.
func TestVerifyReadWindow(t *testing.T) {
	start := time.Now()
	past := time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC) // more than five minutes before now
	ex := sent("")
	ex.Request.Body = bytes.Replace(ex.Request.Body, []byte(`"2026-12-08T10:00:00Z"`), []byte(`"2020-01-01T10:00:00.0005Z"`), 1)
	api := &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", past, nil)}}
	rep, _ := check{exchanges: []capture.Exchange{ex}, api: api}.run(t)
	wantPassed(t, rep)
	api.mu.Lock()
	defer api.mu.Unlock()
	window := api.explorerReads[0].GetTimeRange()
	if from, want := window.GetFrom().AsTime(), past.Add(500*time.Microsecond-5*time.Minute); !from.Equal(want) {
		t.Errorf("the read starts at %s, want %s", from, want)
	}
	if to := window.GetTo().AsTime(); to.Before(start) {
		t.Errorf("the read ends at %s, before now", to)
	}
}

// The directory is kept whatever the result, so a check that can't finish still checks it, and
// nothing the check shows holds the key.
func TestVerifyChecksKeysWhenTheCheckFails(t *testing.T) {
	ex := post("/unknown.v1.UnknownService/"+keys.Private, `{}`, `{}`)
	rep, dir, err := check{exchanges: []capture.Exchange{ex}}.runErr(t)
	if err == nil {
		t.Fatal("Run checked a capture its descriptors can't decode")
	}
	wantProblem(t, rep, "exchange 0 request path holds an API key")
	if _, err := os.Stat(filepath.Join(dir, "capture.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("capture.json is still there: %v", err)
	}
	md := rep.Markdown(&capture.Capture{Exchanges: []capture.Exchange{ex}})
	for what, s := range map[string]string{"the error": err.Error(), "the Markdown": md} {
		if strings.Contains(s, keys.Private) {
			t.Errorf("%s shows the key: %s", what, s)
		}
	}
	if !strings.Contains(md, capture.PrivateKeyPlaceholder) {
		t.Errorf("the Markdown doesn't show the path's key as its placeholder:\n%s", md)
	}
}

func TestVerifyNamesTheReadError(t *testing.T) {
	rep, _ := check{
		exchanges: []capture.Exchange{sent("")},
		api:       &fakeAPI{deny: true, events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)}},
		timeout:   300 * time.Millisecond,
	}.run(t)
	wantProblem(t, rep, "exchange 0, event 0", "not readable after 300ms")
	wantProblem(t, rep, "reading back from", "unauthenticated")
}

func TestVerifyStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := check{exchanges: []capture.Exchange{sent("")}, api: &fakeAPI{hidden: 1 << 30}, ctx: ctx}.runErr(t)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestVerifyTraitValues(t *testing.T) {
	for _, tc := range []struct {
		name, traits string // the identify's traits, as JSON
		stored       map[string]any
		ok           bool
	}{
		{"the same instant in another zone", `{"at":"2026-12-08T15:30:00.123456+05:30"}`, map[string]any{"at": "2026-12-08T10:00:00.123Z"}, true},
		{"an instant a millisecond off", `{"at":"2026-12-08T15:30:00.123+05:30"}`, map[string]any{"at": "2026-12-08T10:00:00.124Z"}, false},
		{"a struct holding more", `{"address":{"city":"Pune"}}`, map[string]any{"address": map[string]any{"city": "Pune", "zip": "411001"}}, true},
		{"a struct missing a field", `{"address":{"city":"Pune","zip":"411001"}}`, map[string]any{"address": map[string]any{"city": "Pune"}}, false},
		{"a list as sent", `{"tags":["a","b"]}`, map[string]any{"tags": []any{"a", "b"}}, true},
		{"a list in another order", `{"tags":["a","b"]}`, map[string]any{"tags": []any{"b", "a"}}, false},
		{"a list holding more", `{"tags":["a"]}`, map[string]any{"tags": []any{"a", "b"}}, false},
		{"a null trait gone", `{"gone":null}`, map[string]any{}, true},
		{"a number shown as a string", `{"n":2}`, map[string]any{"n": "2"}, false},
		{"a bool changed", `{"beta":true}`, map[string]any{"beta": false}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep, _ := check{
				exchanges: []capture.Exchange{sent(""),
					post(batchIdentify, `{"identifies":[{"externalId":"run-u1","traits":`+tc.traits+`}]}`, `{"accepted":1}`)},
				api: &fakeAPI{events: []*activityv1.ActivityEvent{stored(id1, "page_view", "run-u1", occur, nil)},
					profiles: map[string]*profilesv1.Profile{"run-u1": profile("run-u1", tc.stored)}},
				// A profile that reads otherwise waits the whole limit out; one that reads as sent ends
				// the read-back at once. The limit covers the first read too, which a loaded runner
				// under -race has taken over 100ms to answer.
				timeout: time.Second,
			}.run(t)
			if tc.ok {
				wantPassed(t, rep)
			} else {
				wantProblem(t, rep, `profile "run-u1"`, "properties[")
			}
		})
	}
}

func TestReportMarkdown(t *testing.T) {
	c := &capture.Capture{SDK: "sdk-test", Version: "1.2.3", Exchanges: []capture.Exchange{
		sent(""),
		post(batchIdentify, `{}`, `{}`),
	}}
	c.Exchanges[1].Response = capture.Response{Status: http.StatusServiceUnavailable,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"code":"unavailable"}`)}
	md := (&verify.Report{Problems: []string{"the first problem"}, Notes: []string{"a note"}}).Markdown(c)
	order := []string{
		"sdk-test 1.2.3", "failed", "the first problem", "a note",
		"| 0 | POST | `" + batchCreate + "` | 200 | ok |",
		"| 1 | POST | `" + batchIdentify + "` | 503 | unavailable |",
	}
	at := 0
	for _, part := range order {
		i := strings.Index(md[at:], part)
		if i < 0 {
			t.Fatalf("%q missing, or out of order, in:\n%s", part, md)
		}
		at += i + len(part)
	}
	if md := (&verify.Report{}).Markdown(c); !strings.Contains(md, "passed") {
		t.Errorf("a clean report doesn't say passed:\n%s", md)
	}
}

// The JSON statuses of a package in a CheckCompatibility answer.
const (
	jsonServed   = `"PACKAGE_STATUS_SERVED"`
	jsonDisabled = `"PACKAGE_STATUS_DISABLED"`
	jsonRemoved  = `"PACKAGE_STATUS_REMOVED"`
)

// asked is a CheckCompatibility that required requires, a JSON object of package to minor, and
// hosted's JSON answer.
func asked(requires, answer string) capture.Exchange {
	return post(checkCompat, `{"sdk":"sdk-test","sdkVersion":"1.2.3","requiredMinors":`+requires+`}`, answer)
}

// answered is a CheckCompatibility answer listing pkgs, from a server of version, empty for none.
func answered(version string, pkgs ...string) string {
	s := `{"packages":[` + strings.Join(pkgs, ",") + `]`
	if version != "" {
		s += `,"serverVersion":"` + version + `"`
	}
	return s + "}"
}

// pkg is an answer's entry for a package; status is a JSON status, or a number.
func pkg(name string, minor int, status string) string {
	return `{"name":"` + name + `","minor":` + strconv.Itoa(minor) + `,"status":` + status + `}`
}

// refusedWith is ex answered with a Connect error of code, at status.
func refusedWith(ex capture.Exchange, status int, code string) capture.Exchange {
	ex.Response = capture.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"code":"` + code + `"}`)}
	return ex
}

// askedFirst is passing's check with exchanges before its own, as an SDK asks before it sends.
func askedFirst(exchanges ...capture.Exchange) check {
	c := passing()
	c.exchanges = slices.Concat(exchanges, c.exchanges)
	return c
}

// reads is how many reads the read API received.
func reads(f *fakeAPI) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.explorerReads) + len(f.profileReads) + len(f.deletionReads)
}

// readLog is every read the read API received, in order.
func readLog(f *fakeAPI) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func loadCapture(t *testing.T, dir string) *capture.Capture {
	t.Helper()
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A run that asked CheckCompatibility keeps what the SDK required and the version hosted
// answered, and is checked as any other.
func TestVerifyFillsRequiresAndServerVersion(t *testing.T) {
	c := askedFirst(asked(`{"sdk.events.v1":1,"sdk.profiles.v1":1}`,
		answered("0.0.81", pkg("sdk.events.v1", 1, jsonServed), pkg("sdk.profiles.v1", 1, jsonServed))))
	rep, dir := c.run(t)
	wantPassed(t, rep)
	got := loadCapture(t, dir)
	if want := map[string]uint32{"sdk.events.v1": 1, "sdk.profiles.v1": 1}; !maps.Equal(got.Requires, want) || got.Server.Version != "0.0.81" {
		t.Errorf("capture.json holds requires %v and server version %q, want %v and 0.0.81", got.Requires, got.Server.Version, want)
	}
	if rep.ServerVersion != "0.0.81" || rep.HostedBehind || len(rep.Warnings) != 0 {
		t.Errorf("the report has server version %q, hosted behind %v and warnings %q; want 0.0.81, false and none",
			rep.ServerVersion, rep.HostedBehind, rep.Warnings)
	}
	if reads(c.api) == 0 {
		t.Error("nothing was read back")
	}
}

// A browser's CORS preflight to CheckCompatibility asks nothing: what the SDK required comes from
// the call it cleared, a POST or a Connect GET, which carries its message in the query.
func TestVerifySkipsCheckCompatibilityPreflights(t *testing.T) {
	requires := `{"sdk.events.v1":1,"sdk.profiles.v1":1}`
	answer := answered("0.0.81", pkg("sdk.events.v1", 1, jsonServed), pkg("sdk.profiles.v1", 1, jsonServed))
	preflight := capture.Exchange{
		Request:  capture.Request{Method: http.MethodOptions, Path: checkCompat, Header: http.Header{"Origin": {"http://localhost:8080"}}},
		Response: capture.Response{Status: http.StatusNoContent, Header: http.Header{"Access-Control-Allow-Origin": {"*"}}},
	}
	get := asked(requires, answer)
	get.Request.Method, get.Request.Body = http.MethodGet, nil
	get.Request.Query = "connect=v1&encoding=json&message=" + url.QueryEscape(string(asked(requires, answer).Request.Body))
	get.Request.Header.Del("Content-Type")
	for _, tc := range []struct {
		name string
		ask  capture.Exchange
	}{
		{"POST", asked(requires, answer)},
		{"GET", get},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep, dir := askedFirst(preflight, tc.ask).run(t)
			wantPassed(t, rep)
			got := loadCapture(t, dir)
			if want := map[string]uint32{"sdk.events.v1": 1, "sdk.profiles.v1": 1}; !maps.Equal(got.Requires, want) || got.Server.Version != "0.0.81" {
				t.Errorf("capture.json holds requires %v and server version %q, want %v and 0.0.81", got.Requires, got.Server.Version, want)
			}
		})
	}
}

// An SDK that doesn't ask, as none did before CheckCompatibility, is checked as it was.
func TestVerifyWithoutCheckCompatibility(t *testing.T) {
	c := passing()
	rep, dir := c.run(t)
	wantPassed(t, rep)
	if got := loadCapture(t, dir); got.Requires != nil || got.Server.Version != "" {
		t.Errorf("capture.json holds requires %v and server version %q, want neither", got.Requires, got.Server.Version)
	}
	for _, n := range rep.Notes {
		if strings.Contains(n, "CheckCompatibility") {
			t.Errorf("a note about a CheckCompatibility the SDK never asked: %q", n)
		}
	}
	if rep.ServerVersion != "" || rep.HostedBehind || len(rep.Warnings) != 0 {
		t.Errorf("the report has server version %q, hosted behind %v and warnings %q; want none of them",
			rep.ServerVersion, rep.HostedBehind, rep.Warnings)
	}
	if reads(c.api) == 0 {
		t.Error("nothing was read back")
	}
}

// When hosted's answer makes the SDK hold a package it requires, the SDK sent nothing that needs
// it, so nothing is read back: a main run warns and passes, and any other fails with the same
// message.
func TestVerifyHostedBehind(t *testing.T) {
	const requires = `{"sdk.events.v1":4}`
	for _, tt := range []struct {
		name string
		ask  capture.Exchange
		want string
	}{
		{"an earlier minor", asked(requires, answered("0.0.69", pkg("sdk.events.v1", 3, jsonServed))),
			"sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69) serves 3"},
		{"not listed", asked(requires, answered("0.0.69", pkg("sdk.profiles.v1", 1, jsonServed))),
			"sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69) doesn't serve it"},
		{"turned off", asked(requires, answered("0.0.69", pkg("sdk.events.v1", 4, jsonDisabled))),
			"sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69) has it turned off"},
		{"no server version", asked(requires, answered("", pkg("sdk.events.v1", 3, jsonServed))),
			"sdk.events.v1 minor 4 needed, api.pugs.dev serves 3"},
		{"no CheckCompatibility", refusedWith(asked(requires, ""), http.StatusNotFound, "unimplemented"),
			"CheckCompatibility needed, api.pugs.dev doesn't serve it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := askedFirst(tt.ask, tt.ask) // asked again, as an SDK started twice does: still one warning
			c.mode = "main"
			rep, _ := c.run(t)
			wantPassed(t, rep)
			wantNote(t, rep, tt.want)
			if !rep.HostedBehind || !slices.Equal(rep.Warnings, []string{tt.want}) {
				t.Errorf("main run: hosted behind %v, warnings %q; want true and %q", rep.HostedBehind, rep.Warnings, tt.want)
			}
			if n := reads(c.api); n != 0 {
				t.Errorf("main run: %d reads back, want none", n)
			}

			// The SDK held everything: no "holds no accepted event" either.
			rep, _ = check{exchanges: []capture.Exchange{tt.ask}, mode: "main"}.run(t)
			wantPassed(t, rep)

			rep, _ = askedFirst(tt.ask).run(t) // a release run
			wantProblem(t, rep, tt.want)
			if !rep.HostedBehind || len(rep.Warnings) != 0 {
				t.Errorf("release run: hosted behind %v, warnings %q; want true and none", rep.HostedBehind, rep.Warnings)
			}
		})
	}
}

// The setting decides whatever the mode, and when empty the mode does: a main run warns.
func TestVerifyHostedBehindSetting(t *testing.T) {
	behind := asked(`{"sdk.events.v1":4}`, answered("0.0.69", pkg("sdk.events.v1", 3, jsonServed)))
	for _, tt := range []struct {
		mode, setting string
		warned        bool
	}{
		{"main", "", true},
		{"main", "fail", false},
		{"release", "", false},
		{"release", "warn", true},
		{"backfill", "", false},
	} {
		c := check{exchanges: []capture.Exchange{behind}, mode: tt.mode, opts: func(o *verify.Options) { o.HostedBehind = tt.setting }}
		rep, _ := c.run(t)
		if rep.Passed() != tt.warned || len(rep.Warnings) == 0 == tt.warned {
			t.Errorf("mode %s, hosted-behind %q: passed %v, warnings %q; want warned %v", tt.mode, tt.setting, rep.Passed(), rep.Warnings, tt.warned)
		}
	}
	c := check{exchanges: []capture.Exchange{behind}, opts: func(o *verify.Options) { o.HostedBehind = "maybe" }}
	if _, _, err := c.runErr(t); err == nil || !strings.Contains(err.Error(), "maybe") {
		t.Errorf("hosted-behind maybe: %v, want an error naming it", err)
	}
}

// A package hosted removed, a status the SDK doesn't know, or no answer the SDK acts on: the SDK
// holds, and waiting for hosted won't change that, so the check fails in a main run too.
func TestVerifyHostedHoldsForGood(t *testing.T) {
	const requires = `{"sdk.events.v1":4}`
	unavailable := refusedWith(asked(requires, ""), http.StatusServiceUnavailable, "unavailable")
	for _, tt := range []struct {
		name string
		asks []capture.Exchange
		want string
	}{
		{"removed", []capture.Exchange{asked(requires, answered("0.0.69", pkg("sdk.events.v1", 4, jsonRemoved)))},
			"api.pugs.dev (0.0.69) no longer serves sdk.events.v1, which sdk-test 1.2.3 requires at minor 4"},
		{"an unknown status", []capture.Exchange{asked(requires, answered("0.0.69", pkg("sdk.events.v1", 4, "7")))},
			"api.pugs.dev (0.0.69) marks sdk.events.v1 with status 7, which sdk-test 1.2.3 doesn't know"},
		{"only refusals the SDK retries", []capture.Exchange{unavailable, unavailable},
			"hosted never answered CheckCompatibility with a success (exchanges 0, 1), so the SDK held everything"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := askedFirst(tt.asks...)
			c.mode = "main"
			rep, _ := c.run(t)
			wantProblem(t, rep, tt.want)
			if rep.HostedBehind || len(rep.Warnings) != 0 {
				t.Errorf("hosted behind %v, warnings %q; want false and none", rep.HostedBehind, rep.Warnings)
			}
			if n := reads(c.api); n != 0 {
				t.Errorf("%d reads back, want none", n)
			}
		})
	}
}

func TestVerifyRequiresEdges(t *testing.T) {
	servedBoth := answered("0.0.81", pkg("sdk.events.v1", 2, jsonServed), pkg("sdk.profiles.v1", 1, jsonServed))

	t.Run("asked again for other minors", func(t *testing.T) {
		rep, dir := askedFirst(asked(`{"sdk.events.v1":1}`, servedBoth), asked(`{"sdk.events.v1":2}`, servedBoth)).run(t)
		wantPassed(t, rep)
		wantNote(t, rep, "exchange 0", "exchange 1")
		if got, want := loadCapture(t, dir).Requires, map[string]uint32{"sdk.events.v1": 1}; !maps.Equal(got, want) {
			t.Errorf("requires %v, want the first request's, %v", got, want)
		}
	})

	t.Run("a minor below 0", func(t *testing.T) {
		rep, dir := askedFirst(asked(`{"sdk.events.v1":1,"sdk.profiles.v1":-1}`, servedBoth)).run(t)
		wantPassed(t, rep)
		wantNote(t, rep, "sdk.profiles.v1", "-1")
		if got, want := loadCapture(t, dir).Requires, map[string]uint32{"sdk.events.v1": 1}; !maps.Equal(got, want) {
			t.Errorf("requires %v, want %v", got, want)
		}
	})

	// Every answer is judged, not only the last: the SDK held until hosted answered with a
	// success, so a mid-run deploy warns in a main run and fails a release run.
	t.Run("hosted deployed between two asks", func(t *testing.T) {
		deployed := func() check {
			return askedFirst(refusedWith(asked(`{"sdk.events.v1":1}`, ""), http.StatusNotFound, "unimplemented"),
				asked(`{"sdk.events.v1":1}`, servedBoth))
		}
		const want = "CheckCompatibility needed, api.pugs.dev doesn't serve it"
		c := deployed()
		c.mode = "main"
		rep, dir := c.run(t)
		wantPassed(t, rep)
		if got := loadCapture(t, dir).Server.Version; got != "0.0.81" || rep.ServerVersion != "0.0.81" {
			t.Errorf("server version %q in capture.json and %q in the report, want the answer's, 0.0.81", got, rep.ServerVersion)
		}
		if !rep.HostedBehind || !slices.Equal(rep.Warnings, []string{want}) {
			t.Errorf("main run: hosted behind %v, warnings %q; want true and %q", rep.HostedBehind, rep.Warnings, want)
		}
		if n := reads(c.api); n != 0 {
			t.Errorf("main run: %d reads back, want none", n)
		}

		rep, _ = deployed().run(t) // a release run
		wantProblem(t, rep, want)
	})

	t.Run("a package listed twice", func(t *testing.T) {
		rep, _ := check{mode: "main", exchanges: []capture.Exchange{asked(`{"sdk.events.v1":4}`,
			answered("0.0.69", pkg("sdk.events.v1", 3, jsonServed), pkg("sdk.events.v1", 4, jsonServed)))}}.run(t)
		if want := []string{"sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69) serves 3"}; !slices.Equal(rep.Warnings, want) {
			t.Errorf("warnings %q, want the first entry's: %q", rep.Warnings, want)
		}
	})
}

// A warning shows in the job summary and as a workflow command, so a key in one is replaced too,
// as it is in the server version.
func TestVerifyRedactsWarnings(t *testing.T) {
	rep, _ := check{mode: "main", exchanges: []capture.Exchange{asked(`{"sdk.events.v1":4}`,
		answered("0.0.69+"+keys.Public, pkg("sdk.events.v1", 3, jsonServed)))}}.run(t)
	want := "sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69+" + capture.PublicKeyPlaceholder + ") serves 3"
	if !slices.Equal(rep.Warnings, []string{want}) {
		t.Errorf("warnings %q, want %q", rep.Warnings, want)
	}
	if want := "0.0.69+" + capture.PublicKeyPlaceholder; rep.ServerVersion != want {
		t.Errorf("server version %q, want %q", rep.ServerVersion, want)
	}
}

// An SDK holds only what needs a package hosted is behind on, so what it sent for the others is
// checked as in any run, though nothing is read back.
func TestVerifyHeldRunChecksWhatWasSent(t *testing.T) {
	behind := asked(`{"sdk.events.v1":1,"sdk.profiles.v1":2}`,
		answered("0.0.69", pkg("sdk.events.v1", 1, jsonServed), pkg("sdk.profiles.v1", 1, jsonServed)))
	erased := post(deleteDataSubject, `{"externalId":"run-erase"}`, `{"requestId":"r1","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`)
	for _, tt := range []struct {
		name string
		sent capture.Exchange
		want []string
	}{
		{"a refused batch", refusedWith(sent(""), http.StatusInternalServerError, "internal"), []string{"exchange 1", "internal"}},
		{"an erasure in a main run", erased, []string{"a main run asked to erase", "exchange 1;"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := check{mode: "main", exchanges: []capture.Exchange{behind, tt.sent}, api: &fakeAPI{}}
			rep, _ := c.run(t)
			wantProblem(t, rep, tt.want...)
			if !rep.HostedBehind || len(rep.Warnings) != 1 {
				t.Errorf("hosted behind %v, warnings %q; want true and one", rep.HostedBehind, rep.Warnings)
			}
			if n := reads(c.api); n != 0 {
				t.Errorf("%d reads back, want none", n)
			}
		})
	}
}

// The SDK holds while it retries a refused CheckCompatibility, so the refusal loses nothing, and
// a run whose SDK went on to an answer it runs on passes.
func TestVerifyRetriedCheckCompatibility(t *testing.T) {
	const requires = `{"sdk.events.v1":1,"sdk.profiles.v1":1}`
	c := askedFirst(refusedWith(asked(requires, ""), http.StatusServiceUnavailable, "unavailable"),
		asked(requires, answered("0.0.81", pkg("sdk.events.v1", 1, jsonServed), pkg("sdk.profiles.v1", 1, jsonServed))))
	rep, _ := c.run(t)
	wantPassed(t, rep)
	if rep.HostedBehind || rep.ServerVersion != "0.0.81" {
		t.Errorf("hosted behind %v, server version %q; want false and 0.0.81", rep.HostedBehind, rep.ServerVersion)
	}
	if reads(c.api) == 0 {
		t.Error("nothing was read back")
	}
}

func TestReportMarkdownNamesTheServerVersion(t *testing.T) {
	c := &capture.Capture{SDK: "sdk-test", Version: "1.2.3", RunID: runID, Server: capture.Server{URL: "https://api.pugs.dev"}}
	if md, want := (&verify.Report{ServerVersion: "0.0.81"}).Markdown(c), "Run `"+runID+"` against https://api.pugs.dev (0.0.81).\n"; !strings.Contains(md, want) {
		t.Errorf("%q missing from:\n%s", want, md)
	}
	if md, want := (&verify.Report{}).Markdown(c), "Run `"+runID+"` against https://api.pugs.dev.\n"; !strings.Contains(md, want) {
		t.Errorf("%q missing from:\n%s", want, md)
	}
}
