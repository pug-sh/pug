package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1/activityv1connect"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

const (
	publicKey  = "pub_0123456789abcdef0123"
	privateKey = "prv_0123456789abcdef0123"
	runID      = "sdkcheck-0123456789abcdef"
)

// env is a process environment holding both keys, plus extra.
func env(extra ...string) func(string) string {
	vars := map[string]string{"PUG_CHECK_PUBLIC_KEY": publicKey, "PUG_CHECK_PRIVATE_KEY": privateKey}
	for i := 0; i+1 < len(extra); i += 2 {
		vars[extra[i]] = extra[i+1]
	}
	return func(name string) string { return vars[name] }
}

func noEnv(string) string { return "" }

func TestRunID(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"runid"}, noEnv, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !regexp.MustCompile(`^sdkcheck-[0-9a-f]{16}\n$`).MatchString(out.String()) {
		t.Errorf("printed %q, want a run ID and a newline", out.String())
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"replay"}, {"proxy", "--nope"}, {"runid", "extra"}} {
		var out, errOut bytes.Buffer
		if code := run(t.Context(), args, env(), &out, &errOut); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
		if !strings.Contains(errOut.String(), "usage") {
			t.Errorf("%q: stderr %q doesn't show the usage", args, errOut.String())
		}
	}
}

// proxyArgs are a main run's; a later --mode replaces it.
func proxyArgs(dir, upstream, listen string) []string {
	return []string{"proxy", "--dir", dir, "--sdk", "sdk-go", "--version", "v1.2.3", "--proto-commit", "abc123",
		"--run-id", runID, "--mode", "main", "--upstream", upstream, "--listen", listen}
}

func TestProxyNeedsItsSettings(t *testing.T) {
	publicOnly := func(name string) string {
		if name == "PUG_CHECK_PUBLIC_KEY" {
			return publicKey
		}
		return ""
	}
	tests := []struct {
		name string
		args []string
		env  func(string) string
		want string
	}{
		{"flags", []string{"proxy", "--dir", t.TempDir()}, env(), "--sdk, --version, --proto-commit, --run-id and --mode"},
		{"mode", append(proxyArgs(t.TempDir(), "http://127.0.0.1:1", "127.0.0.1:0"), "--mode", "preview"), env(), "want main, release or backfill"},
		{"keys", proxyArgs(t.TempDir(), "http://127.0.0.1:1", "127.0.0.1:0"), noEnv, "PUG_CHECK_PUBLIC_KEY and PUG_CHECK_PRIVATE_KEY"},
		{"private key", proxyArgs(t.TempDir(), "http://127.0.0.1:1", "127.0.0.1:0"), publicOnly, "PUG_CHECK_PUBLIC_KEY and PUG_CHECK_PRIVATE_KEY"},
		{"upstream", proxyArgs(t.TempDir(), "ftp://example.com", "127.0.0.1:0"), env(), "ftp://example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Bounded, so a proxy that starts anyway stops and fails the test rather than hang it.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var errOut bytes.Buffer
			if code := run(ctx, tt.args, tt.env, io.Discard, &errOut); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
			if !strings.Contains(errOut.String(), tt.want) {
				t.Errorf("stderr %q doesn't name %q", errOut.String(), tt.want)
			}
		})
	}
}

// TestProxyWritesCaptureOnStop runs the proxy in front of a fake upstream, sends one request
// through it, and stops it the way a signal does: by ending its context.
func TestProxyWritesCaptureOnStop(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"accepted":1}`)
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "made-by-the-proxy")
	listen := freeAddr(t)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan int, 1)
	var errOut bytes.Buffer
	go func() { done <- run(ctx, proxyArgs(dir, upstream.URL, listen), env(), io.Discard, &errOut) }()
	waitListening(t, listen, done)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+listen+"/sdk.events.v1.EventsService/BatchCreate", strings.NewReader(`{"events":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", publicKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send through the proxy: %v", err)
	}
	_ = resp.Body.Close()

	stop()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the proxy didn't stop within 10s of its signal")
	}
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.SDK != "sdk-go" || c.Version != "1.2.3" || c.ProtoCommit != "abc123" || c.RunID != runID || c.Server.URL != upstream.URL {
		t.Errorf("capture is %s %s, proto %s, run %s, server %s", c.SDK, c.Version, c.ProtoCommit, c.RunID, c.Server.URL)
	}
	if len(c.Exchanges) != 1 || c.Exchanges[0].Response.Status != http.StatusOK {
		t.Fatalf("exchanges %+v, want the one request answered 200", c.Exchanges)
	}
	if got := c.Exchanges[0].Request.Header.Get("X-Api-Key"); got != capture.PublicKeyPlaceholder {
		t.Errorf("x-api-key %q, want the placeholder", got)
	}
}

// The mode reaches the proxy: it answers a main run's erasure itself, and sends a release or
// backfill run's upstream.
func TestProxyModeDecidesErasure(t *testing.T) {
	for mode, forwarded := range map[string]bool{"main": false, "release": true, "backfill": true} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var upstreamSaw []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				upstreamSaw = append(upstreamSaw, r.URL.Path)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"requestId":"r1"}`)
			}))
			defer upstream.Close()
			listen := freeAddr(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan int, 1)
			var errOut bytes.Buffer
			args := append(proxyArgs(t.TempDir(), upstream.URL, listen), "--mode", mode)
			go func() { done <- run(ctx, args, env(), io.Discard, &errOut) }()
			waitListening(t, listen, done)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				"http://"+listen+"/shared.profiles.v1.ProfilesService/DeleteDataSubject", strings.NewReader(`{"externalId":"x"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("send through the proxy: %v", err)
			}
			_ = resp.Body.Close()
			stop()
			if code := <-done; code != 0 {
				t.Fatalf("exit %d: %s", code, errOut.String())
			}

			want, wantSaw := http.StatusForbidden, 0
			if forwarded {
				want, wantSaw = http.StatusOK, 1
			}
			mu.Lock()
			defer mu.Unlock()
			if resp.StatusCode != want || len(upstreamSaw) != wantSaw {
				t.Errorf("the SDK got %d and upstream saw %q, want %d and %d requests", resp.StatusCode, upstreamSaw, want, wantSaw)
			}
		})
	}
}

func TestProxyRefusesABusyAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var errOut bytes.Buffer
	if code := run(t.Context(), proxyArgs(t.TempDir(), "http://127.0.0.1:1", ln.Addr().String()), env(), io.Discard, &errOut); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), ln.Addr().String()) {
		t.Errorf("stderr %q doesn't name the address", errOut.String())
	}
}

// fakeActivity answers the read-back with events it was given.
type fakeActivity struct {
	activityv1connect.UnimplementedActivityServiceHandler
	events []*activityv1.ActivityEvent
}

func (f *fakeActivity) GetEventExplorer(context.Context, *connect.Request[activityv1.GetEventExplorerRequest]) (*connect.Response[activityv1.GetEventExplorerResponse], error) {
	return connect.NewResponse(activityv1.GetEventExplorerResponse_builder{Events: f.events}.Build()), nil
}

// verifyDir writes a capture, made against server, of one BatchCreate whose answer accepted its
// one event, and the descriptors it needs. It returns the directory, the descriptors file, and
// the event as the read API shows it.
func verifyDir(t *testing.T, server string) (dir, descriptors string, stored *activityv1.ActivityEvent) {
	t.Helper()
	id, at := uuid.NewString(), time.Now().UTC().Truncate(time.Millisecond)
	sent, err := proto.Marshal(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{eventsv1.Event_builder{
		EventId:    proto.String(id),
		Kind:       proto.String("page_view"),
		DistinctId: proto.String(runID + "-user-1"),
		SessionId:  proto.String(uuid.NewString()),
		OccurTime:  timestamppb.New(at),
		CustomProperties: map[string]*commonv1.PropertyValue{
			capture.RunProperty: commonv1.PropertyValue_builder{StringValue: proto.String(runID)}.Build(),
		},
	}.Build()}}.Build())
	if err != nil {
		t.Fatal(err)
	}
	answer, err := proto.Marshal(eventsv1.BatchCreateResponse_builder{Accepted: proto.Uint32(1)}.Build())
	if err != nil {
		t.Fatal(err)
	}
	protoHeader := http.Header{"Content-Type": {"application/proto"}}
	c := &capture.Capture{
		Format: capture.Format, SDK: "sdk-go", Version: "1.2.3", ProtoCommit: "abc123", RunID: runID,
		Server: capture.Server{URL: server},
		Exchanges: []capture.Exchange{{
			Request: capture.Request{Method: http.MethodPost, Path: "/sdk.events.v1.EventsService/BatchCreate",
				Header: http.Header{"Content-Type": {"application/proto"}, "X-Api-Key": {capture.PublicKeyPlaceholder}}, Body: sent},
			Response: capture.Response{Status: http.StatusOK, Header: protoHeader, Body: answer},
		}},
	}
	dir = t.TempDir()
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	set, err := proto.Marshal(protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto, activityv1.File_shared_activity_v1_activity_proto))
	if err != nil {
		t.Fatal(err)
	}
	descriptors = filepath.Join(t.TempDir(), "sdk-protos.binpb")
	if err := os.WriteFile(descriptors, set, 0o600); err != nil {
		t.Fatal(err)
	}
	props, err := structpb.NewStruct(map[string]any{capture.RunProperty: runID})
	if err != nil {
		t.Fatal(err)
	}
	return dir, descriptors, activityv1.ActivityEvent_builder{
		EventId: proto.String(id), Kind: proto.String("page_view"), DistinctId: proto.String(runID + "-user-1"),
		OccurTime: timestamppb.New(at), CustomProperties: props,
	}.Build()
}

// readAPI serves fake as hosted's read API.
func readAPI(t *testing.T, fake *fakeActivity) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(activityv1connect.NewActivityServiceHandler(fake))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// stuckErasures is hosted's profiles API while its erasures never finish: each one reads as still
// processing, and every profile as not found.
type stuckErasures struct {
	profilesv1connect.UnimplementedProfilesServiceHandler
}

func (stuckErasures) GetDeletionRequest(_ context.Context, req *connect.Request[profilesv1.GetDeletionRequestRequest]) (*connect.Response[profilesv1.GetDeletionRequestResponse], error) {
	return connect.NewResponse(profilesv1.GetDeletionRequestResponse_builder{RequestId: proto.String(req.Msg.GetRequestId()),
		Status: profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PROCESSING.Enum()}.Build()), nil
}

func (stuckErasures) GetByExternalId(context.Context, *connect.Request[profilesv1.GetByExternalIdRequest]) (*connect.Response[profilesv1.GetByExternalIdResponse], error) {
	return nil, connect.NewError(connect.CodeNotFound, errors.New("profile not found"))
}

// --erasure-timeout bounds how long verify waits for the run's erasures to finish.
func TestVerifyErasureTimeout(t *testing.T) {
	fake := &fakeActivity{}
	mux := http.NewServeMux()
	mux.Handle(activityv1connect.NewActivityServiceHandler(fake))
	mux.Handle(profilesv1connect.NewProfilesServiceHandler(stuckErasures{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir, _, stored := verifyDir(t, srv.URL)
	fake.events = []*activityv1.ActivityEvent{stored}
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.Exchanges = append(c.Exchanges, capture.Exchange{
		Request: capture.Request{Method: http.MethodPost, Path: "/shared.profiles.v1.ProfilesService/DeleteDataSubject",
			Header: http.Header{"Content-Type": {"application/json"}, "X-Api-Key": {capture.PrivateKeyPlaceholder}},
			Body:   []byte(`{"externalId":"` + runID + `-gone"}`)},
		Response: capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"requestId":"r1","status":"COMPLIANCE_REQUEST_STATUS_PENDING"}`)},
	})
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	set, err := proto.Marshal(protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto,
		profilesv1.File_shared_profiles_v1_profiles_proto, activityv1.File_shared_activity_v1_activity_proto))
	if err != nil {
		t.Fatal(err)
	}
	descriptors := filepath.Join(t.TempDir(), "sdk-protos.binpb")
	if err := os.WriteFile(descriptors, set, 0o600); err != nil {
		t.Fatal(err)
	}

	// Bounded, so a flag that doesn't reach the wait fails the test rather than hang it.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	code := run(ctx, []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", "release",
		"--timeout", "5s", "--erasure-timeout", "300ms"}, env(), &out, &errOut)
	if code != exitFailed || !strings.Contains(out.String(), `erasure request "r1" (exchange 1): still PROCESSING after 300ms`) {
		t.Errorf("exit %d, want 1 with the erasure still processing after 300ms\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
}

// TestVerifyPassesAndWritesTheSummary reads back, by default, from the server the capture was
// made against.
func TestVerifyPassesAndWritesTheSummary(t *testing.T) {
	fake := &fakeActivity{}
	dir, descriptors, stored := verifyDir(t, readAPI(t, fake))
	fake.events = []*activityv1.ActivityEvent{stored}
	summary := filepath.Join(t.TempDir(), "summary.md")
	if err := os.WriteFile(summary, []byte("an earlier step's summary\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "output")

	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", "main",
		"--timeout", "5s"}, env("GITHUB_STEP_SUMMARY", summary, "GITHUB_OUTPUT", output), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "## sdk-go 1.2.3: passed") {
		t.Errorf("stdout %q doesn't report the pass", out.String())
	}
	b, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	if want := "an earlier step's summary\n" + out.String(); string(b) != want {
		t.Errorf("summary:\n%s\nwant:\n%s", b, want)
	}
	if b, err := os.ReadFile(output); err != nil || string(b) != "hosted-behind=false\n" {
		t.Errorf("GITHUB_OUTPUT holds %q (%v), want hosted-behind=false", b, err)
	}
}

func TestVerifyReadURLOverridesTheCapturedServer(t *testing.T) {
	fake := &fakeActivity{}
	dir, descriptors, stored := verifyDir(t, "http://127.0.0.1:1")
	fake.events = []*activityv1.ActivityEvent{stored}

	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", "main",
		"--read-url", readAPI(t, fake), "--timeout", "5s"}, env(), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
}

func TestVerifyFailsOnAProblem(t *testing.T) {
	dir, descriptors, _ := verifyDir(t, readAPI(t, &fakeActivity{})) // the event never reads back

	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", "main",
		"--timeout", "100ms"}, env(), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "## sdk-go 1.2.3: failed") || !strings.Contains(out.String(), "not readable after 100ms") {
		t.Errorf("stdout %q doesn't report the event that didn't read back", out.String())
	}
}

func TestVerifyReportsWhatStoppedIt(t *testing.T) {
	dir, _, _ := verifyDir(t, "http://127.0.0.1:1")
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", filepath.Join(t.TempDir(), "missing.binpb"),
		"--mode", "main", "--read-url", "http://127.0.0.1:1"}, env(), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), "## sdk-go 1.2.3: failed") || !strings.Contains(out.String(), "missing.binpb") {
		t.Errorf("stdout %q doesn't say why the check stopped", out.String())
	}
}

func TestReadable(t *testing.T) {
	dir, descriptors, _ := verifyDir(t, "https://api.pugs.dev")
	b, err := os.ReadFile(descriptors)
	if err != nil {
		t.Fatal(err)
	}
	var full descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(b, &full); err != nil {
		t.Fatal(err)
	}
	if err := protoset.Save(dir, &full); err != nil {
		t.Fatal(err)
	}

	var errOut bytes.Buffer
	if code := run(t.Context(), []string{"readable", "--dir", dir}, noEnv, io.Discard, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := protoset.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := protoset.Readable(c, reg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "readable.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("readable.json:\n%s\nwant:\n%s", got, want)
	}
}

// The finish action runs scrub before keeping the directory, whatever came before it, a verify
// step that never ran included: a run's directory then holds capture.json just as the proxy left
// it, and the proxy redacts the keys only in a request's header and query.
func TestScrub(t *testing.T) {
	tests := []struct {
		name      string
		body      string            // the capture's one request body; no directory at all when empty
		method    string            // the request's method, POST when empty
		query     string            // the request's query, as the proxy recorded it
		encoding  string            // the answer's Content-Encoding
		extra     map[string]string // files beside capture.json
		noCapture bool              // capture.json deleted, as a verify step that found a key leaves it
		wantCode  int
		wantLog   []string // in stderr
		notLog    []string // not in stderr
		wantGone  []string
		wantKept  []string
	}{
		{
			name:     "clean",
			body:     `{"note":"nothing"}`,
			wantKept: []string{"capture.json"},
		},
		{
			name:     "a key in a body",
			body:     `{"note":"` + publicKey + `"}`,
			wantLog:  []string{"capture.json: exchange 0 request body holds an API key", "deleted=capture.json"},
			wantGone: []string{"capture.json"},
		},
		{
			name:     "a key that stays",
			body:     `{}`,
			extra:    map[string]string{"notes.txt": privateKey},
			wantCode: 1,
			wantLog:  []string{"notes.txt holds an API key", "may still hold an API key", "keep none of it"},
			wantGone: []string{"capture.json"},
			wantKept: []string{"notes.txt"},
		},
		{
			// The decoder's error quotes an encoding it can't undo.
			name:     "a key in an encoding",
			body:     `{}`,
			encoding: `x"` + privateKey + `"`,
			wantLog:  []string{"capture.json: exchange 0 response body can't be scanned for keys", "deleted=capture.json"},
			wantGone: []string{"capture.json"},
		},
		{
			// The server decodes the query before it reads api_key, and the proxy redacts only
			// a key written as it is.
			name:     "a percent-encoded key in a query",
			body:     `{}`,
			query:    "api_key=" + strings.Replace(privateKey, "_", "%5F", 1),
			wantLog:  []string{"capture.json: exchange 0 request query holds a percent-encoded API key", "deleted=capture.json"},
			notLog:   []string{strings.Replace(privateKey, "_", "%5F", 1)},
			wantGone: []string{"capture.json"},
		},
		{
			// Go's server takes any token as a method, and the proxy records it as sent.
			name:     "a key as the method",
			body:     `{}`,
			method:   privateKey,
			wantLog:  []string{"capture.json: exchange 0 request method holds an API key", "deleted=capture.json"},
			notLog:   []string{privateKey},
			wantGone: []string{"capture.json"},
		},
		{
			name:      "after verify deleted a key",
			body:      `{"note":"` + publicKey + `"}`,
			extra:     map[string]string{"descriptors.binpb.gz": "protos"},
			noCapture: true,
			notLog:    []string{"may hold an API key", "deleted what"},
			wantKept:  []string{"descriptors.binpb.gz"},
		},
		{
			name: "no directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "sdk-check")
			if tt.body != "" {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				c := &capture.Capture{Format: capture.Format, SDK: "sdk-go", Version: "1.2.3", RunID: runID,
					Exchanges: []capture.Exchange{{
						Request: capture.Request{Method: cmp.Or(tt.method, http.MethodPost), Path: "/sdk.events.v1.EventsService/BatchCreate",
							Query:  tt.query,
							Header: http.Header{"Content-Type": {"application/json"}, "X-Api-Key": {capture.PublicKeyPlaceholder}},
							Body:   []byte(tt.body)},
						Response: capture.Response{Status: http.StatusOK, Header: http.Header{}, Body: []byte(`{"accepted":1}`)},
					}}}
				if tt.encoding != "" {
					c.Exchanges[0].Response.Header.Set("Content-Encoding", tt.encoding)
				}
				if err := c.Write(dir); err != nil {
					t.Fatal(err)
				}
			}
			for name, s := range tt.extra {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.noCapture {
				if err := os.Remove(filepath.Join(dir, "capture.json")); err != nil {
					t.Fatal(err)
				}
			}
			var errOut bytes.Buffer
			if code := run(t.Context(), []string{"scrub", "--dir", dir}, env(), io.Discard, &errOut); code != tt.wantCode {
				t.Errorf("exit %d, want %d: %s", code, tt.wantCode, errOut.String())
			}
			for _, w := range tt.wantLog {
				if !strings.Contains(errOut.String(), w) {
					t.Errorf("stderr doesn't hold %q: %s", w, errOut.String())
				}
			}
			for _, w := range tt.notLog {
				if strings.Contains(errOut.String(), w) {
					t.Errorf("stderr holds %q: %s", w, errOut.String())
				}
			}
			for _, key := range []string{publicKey, privateKey} {
				if strings.Contains(errOut.String(), key) {
					t.Errorf("stderr shows a key: %s", errOut.String())
				}
			}
			for _, name := range tt.wantGone {
				if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: %v, want it deleted", name, err)
				}
			}
			for _, name := range tt.wantKept {
				if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
					t.Errorf("%s: %v, want it kept", name, err)
				}
			}
		})
	}
}

// A scrub that can't look for the keys can't say the directory is safe to keep.
func TestScrubNeedsItsSettings(t *testing.T) {
	for _, tt := range []struct {
		args    []string
		getenv  func(string) string
		wantLog string
	}{
		{args: []string{"scrub"}, getenv: env(), wantLog: "scrub needs --dir"},
		{args: []string{"scrub", "--dir", t.TempDir()}, getenv: env("PUG_CHECK_PRIVATE_KEY", ""), wantLog: "PUG_CHECK_PUBLIC_KEY and PUG_CHECK_PRIVATE_KEY"},
	} {
		var errOut bytes.Buffer
		if code := run(t.Context(), tt.args, tt.getenv, io.Discard, &errOut); code != 2 {
			t.Errorf("%q: exit %d, want 2", tt.args, code)
		}
		if !strings.Contains(errOut.String(), tt.wantLog) {
			t.Errorf("%q: stderr doesn't hold %q: %s", tt.args, tt.wantLog, errOut.String())
		}
	}
}

// freeAddr returns a loopback address with a port nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// waitListening waits up to 10s for addr to accept a connection, failing if run exits first.
func waitListening(t *testing.T, addr string, done <-chan int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if conn, err := net.Dial("tcp", addr); err == nil {
			_ = conn.Close()
			return
		}
		select {
		case code := <-done:
			t.Fatalf("the proxy exited %d before it listened", code)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing listens on %s after 10s", addr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// behindDir writes a capture, made against api.pugs.dev, of one CheckCompatibility that required
// sdk.events.v1 at minor 4 and was answered with minor 3 by a server of version, and the
// descriptors it needs.
func behindDir(t *testing.T, version string) (dir, descriptors string) {
	t.Helper()
	req, err := proto.Marshal(protocolv1.CheckCompatibilityRequest_builder{Sdk: proto.String("sdk-go"), SdkVersion: proto.String("1.2.3"),
		RequiredMinors: map[string]int32{"sdk.events.v1": 4}}.Build())
	if err != nil {
		t.Fatal(err)
	}
	answer, err := proto.Marshal(protocolv1.CheckCompatibilityResponse_builder{
		Packages: []*protocolv1.Package{protocolv1.Package_builder{Name: proto.String("sdk.events.v1"), Minor: proto.Int32(3),
			Status: protocolv1.PackageStatus_PACKAGE_STATUS_SERVED.Enum()}.Build()},
		ServerVersion: proto.String(version),
	}.Build())
	if err != nil {
		t.Fatal(err)
	}
	protoHeader := http.Header{"Content-Type": {"application/proto"}}
	c := &capture.Capture{
		Format: capture.Format, SDK: "sdk-go", Version: "1.2.3", ProtoCommit: "abc123", RunID: runID,
		Server: capture.Server{URL: "https://api.pugs.dev"},
		Exchanges: []capture.Exchange{{
			Request:  capture.Request{Method: http.MethodPost, Path: "/public.protocol.v1.ProtocolService/CheckCompatibility", Header: protoHeader, Body: req},
			Response: capture.Response{Status: http.StatusOK, Header: protoHeader, Body: answer},
		}},
	}
	dir = t.TempDir()
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	set, err := proto.Marshal(protoset.FromFiles(protocolv1.File_public_protocol_v1_protocol_proto))
	if err != nil {
		t.Fatal(err)
	}
	descriptors = filepath.Join(t.TempDir(), "sdk-protos.binpb")
	if err := os.WriteFile(descriptors, set, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, descriptors
}

// A main run whose hosted is behind passes with a warning the job shows, and tells the steps
// after it, so the finish action can excuse the check script that failed for it.
func TestVerifyWarnsWhenHostedIsBehind(t *testing.T) {
	dir, descriptors := behindDir(t, "0.0.69")
	output := filepath.Join(t.TempDir(), "output")
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", "main",
		"--read-url", "http://127.0.0.1:1"}, env("GITHUB_OUTPUT", output), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
	if want := "\n::warning::sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69) serves 3\n"; !strings.Contains(out.String(), want) {
		t.Errorf("stdout %q doesn't hold %q", out.String(), want)
	}
	if b, err := os.ReadFile(output); err != nil || string(b) != "hosted-behind=true\n" {
		t.Errorf("GITHUB_OUTPUT holds %q (%v), want hosted-behind=true", b, err)
	}
}

// --hosted-behind overrides the mode, and empty, as the finish action passes it when its input
// is unset, leaves it to the mode.
func TestVerifyHostedBehindSetting(t *testing.T) {
	for _, tt := range []struct {
		mode, setting string
		want          int
	}{
		{"main", "", 0},
		{"main", "fail", 1},
		{"release", "", 1},
		{"release", "warn", 0},
		{"main", "maybe", 2},
	} {
		dir, descriptors := behindDir(t, "0.0.69")
		var out, errOut bytes.Buffer
		code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", tt.mode,
			"--read-url", "http://127.0.0.1:1", "--hosted-behind", tt.setting}, env(), &out, &errOut)
		if code != tt.want {
			t.Errorf("mode %s, --hosted-behind %q: exit %d, want %d\nstdout: %s\nstderr: %s", tt.mode, tt.setting, code, tt.want, out.String(), errOut.String())
		}
		if warned := strings.Contains(out.String(), "::warning::"); warned != (tt.want == 0) {
			t.Errorf("mode %s, --hosted-behind %q: warned %v, want %v\n%s", tt.mode, tt.setting, warned, tt.want == 0, out.String())
		}
	}
}

// A warning is one workflow command, whatever hosted's version holds, and under Actions the report
// runs none: it prints with commands stopped, and only the run's own token, which hosted can't
// know, starts them again.
func TestVerifyWarningIsOneCommand(t *testing.T) {
	// A version that ends its line, guesses a token to start commands again, then runs one.
	const guess = "::0123456789abcdef0123456789abcdef::"
	dir, descriptors := behindDir(t, "0.0.69%\r\n"+guess+"\n::warning::injected\nfake")
	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"verify", "--dir", dir, "--descriptors", descriptors, "--mode", "main",
		"--read-url", "http://127.0.0.1:1"}, env("GITHUB_ACTIONS", "true"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	token, ok := strings.CutPrefix(lines[0], "::stop-commands::")
	if !ok || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(token) {
		t.Fatalf("stdout starts %q, want ::stop-commands:: and 32 hex digits\n%s", lines[0], out.String())
	}
	end := slices.Index(lines, "::"+token+"::")
	if end < 0 {
		t.Fatalf("stdout never starts commands again with its token\n%s", out.String())
	}
	if !slices.Contains(lines[1:end], guess) || !slices.Contains(lines[1:end], "::warning::injected") {
		t.Errorf("the report, with commands stopped, doesn't hold hosted's version on lines of its own\n%s", out.String())
	}
	want := "::warning::sdk.events.v1 minor 4 needed, api.pugs.dev (0.0.69%25%0D%0A" + guess + "%0A::warning::injected%0Afake) serves 3"
	if got := lines[end+1:]; !slices.Equal(got, []string{want}) {
		t.Errorf("after the report, stdout holds %q, want only %q", got, want)
	}
}
