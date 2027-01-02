package sdkcompat

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1/eventsv1connect"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/checkcompat"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

// The replay tests replay testdata/fixture, which TestToolRoundTrip stores with -update, against
// the stack this commit builds. The exchanges they name are fixtureExchanges'.

func TestReplayFixture(t *testing.T) {
	if problems := replayed(t, fixtureDir); len(problems) > 0 {
		t.Errorf("the fixture replayed with %d problems:\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

// A candidate that answers worse than hosted did is caught at the exchange, with the link to the
// SDK's row on the compatibility page. Of the two packages the SDK requires, it serves
// sdk.profiles.v1 as asked and sdk.events.v1 at too early a minor.
func TestReplayCatchesABreak(t *testing.T) {
	dir := copyFixture(t)
	rewrite(t, dir, 1, true, &eventsv1.BatchCreateResponse{}, func(r *eventsv1.BatchCreateResponse) {
		r.SetAccepted(r.GetAccepted() + 1)
	})
	askCompatibility(t, dir)
	problems := replayed(t, dir)
	wantProblem(t, problems, "sdk-fixture 0.0.0, exchange 1 (POST /sdk.events.v1.EventsService/BatchCreate): "+
		"hosted answered 8 accepted; the candidate answered 7\n  https://compat.pugs.dev/#sdk-fixture")
	wantProblem(t, problems, "(GET /public.protocol.v1.ProtocolService/CheckCompatibility): hosted answered sdk.events.v1 at minor 1000000, "+
		"which the SDK needs at minor 1000000 or later; the candidate answered sdk.events.v1 at minor ")
	if len(problems) != 2 {
		t.Errorf("replayed with %d problems, want those 2:\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

// A capture replays the same however long ago it was made: every Timestamp it sent moves forward
// by that long, so its cookieless event still lands today or yesterday, which is all ingest keeps.
func TestReplayOldCapture(t *testing.T) {
	dir := copyFixture(t)
	ageCapture(t, dir, 30*24*time.Hour)
	if problems := replayed(t, dir); len(problems) > 0 {
		t.Errorf("a capture made 30 days ago replayed with %d problems:\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

// A capture hosted accepted no event from says nothing a replay could check. It is refused before
// the replay touches a stack.
func TestReplayRefusesEmptyCapture(t *testing.T) {
	dir := copyFixture(t)
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.Exchanges = c.Exchanges[:1] // the preflight
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	problems, err := replayCapture(t, nil, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "sdk-fixture 0.0.0, the capture asserts nothing") {
		t.Errorf("problems = %q, want one saying the capture asserts nothing", problems)
	}
}

// A read is held to what the run wrote, though neither value here carries the run ID: a trait's
// value under a key the run sent, and a string the run sent that names an item, a kind.
func TestReplayHoldsReadsToWhatTheRunWrote(t *testing.T) {
	dir := copyFixture(t)
	// Hosted answered each with another value the run sent, which the candidate answers otherwise.
	rewrite(t, dir, 4, true, &profilesv1.GetByExternalIdResponse{}, func(r *profilesv1.GetByExternalIdResponse) {
		r.GetProfile().GetProperties().Fields["plan"] = structpb.NewStringValue("team")
	})
	rewrite(t, dir, 6, true, &activityv1.GetEventExplorerResponse{}, func(r *activityv1.GetEventExplorerResponse) {
		kind := "sdkcheck_string"
		if r.GetEvents()[0].GetKind() == kind {
			kind = "sdkcheck_int"
		}
		r.GetEvents()[0].SetKind(kind)
	})
	problems := replayed(t, dir)
	wantProblem(t, problems, `exchange 4 (POST /shared.profiles.v1.ProfilesService/GetByExternalId): `+
		`hosted answered profile.properties["plan"] "team"; the candidate answered "pro"`)
	wantProblem(t, problems, "exchange 6 (POST /shared.activity.v1.ActivityService/GetEventExplorer): hosted answered events[0] with",
		"the candidate answered no item of events with those values")
}

// What the candidate doesn't store is found in its stores: here an event hosted accepted, which
// the candidate refuses.
func TestReplayReadsTheStoresBack(t *testing.T) {
	shortLimits(t)
	dir := copyFixture(t)
	refuseFirstEvent(t, dir)
	wantProblem(t, replayed(t, dir), "sdk-fixture 0.0.0, exchange 1, event 0 (",
		"): not stored after 2s\n  https://compat.pugs.dev/#sdk-fixture")
}

// Before each read the replay waits, up to settleLimit, for the stores to show what the exchanges
// before it wrote, and then goes ahead. Here they never do, since the candidate refuses an event
// hosted accepted, so every read waits the limit out, and the read-back its own.
func TestReplayWaitsBeforeEachRead(t *testing.T) {
	shortLimits(t)
	dir := copyFixture(t)
	refuseFirstEvent(t, dir)
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	for _, ex := range c.Exchanges {
		if strings.HasPrefix(ex.Request.Path, "/shared.") {
			reads++
		}
	}
	st := startStack(t)
	start := time.Now()
	if _, err := replayCapture(t, st, dir); err != nil {
		t.Fatal(err)
	}
	if took, least := time.Since(start), time.Duration(reads)*settleLimit+readBackLimit; took < least {
		t.Errorf("the replay took %s; waiting %s before each of its %d reads and %s for the read-back takes %s",
			took, settleLimit, reads, readBackLimit, least)
	}
}

// A value hosted minted that a later request sends back must be in the candidate's answer: here
// the profile ID, which the candidate can't mint for an external ID nothing identified.
func TestReplayCatchesAMissingMintedValue(t *testing.T) {
	dir := copyFixture(t)
	rewrite(t, dir, 4, false, &profilesv1.GetByExternalIdRequest{}, func(r *profilesv1.GetByExternalIdRequest) {
		r.SetExternalId(r.GetExternalId() + "-nobody")
	})
	wantProblem(t, replayed(t, dir), `exchange 4 (POST /shared.profiles.v1.ProfilesService/GetByExternalId): hosted answered "`,
		`", which a later request sends back; the candidate answered none in its place`)
}

// replayed replays dir against a stack of its own and returns the problems.
func replayed(t *testing.T, dir string) []string {
	t.Helper()
	problems, err := replayCapture(t, startStack(t), dir)
	if err != nil {
		t.Fatal(err)
	}
	return problems
}

// wantProblem fails t unless one of problems holds every part.
func wantProblem(t *testing.T, problems []string, parts ...string) {
	t.Helper()
	for _, p := range problems {
		holds := true
		for _, part := range parts {
			holds = holds && strings.Contains(p, part)
		}
		if holds {
			return
		}
	}
	t.Errorf("no problem holds %q:\n%s", parts, strings.Join(problems, "\n"))
}

// shortLimits shortens a replay's waits, for a test whose stores never settle.
func shortLimits(t *testing.T) {
	settle, readBack := settleLimit, readBackLimit
	settleLimit, readBackLimit = time.Second, 2*time.Second
	t.Cleanup(func() { settleLimit, readBackLimit = settle, readBack })
}

// refuseFirstEvent gives the first event of dir's exchange 1, which hosted accepted, a property
// over the limit, so the candidate refuses it and its stores never show it.
func refuseFirstEvent(t *testing.T, dir string) {
	t.Helper()
	rewrite(t, dir, 1, false, &eventsv1.BatchCreateRequest{}, func(r *eventsv1.BatchCreateRequest) {
		r.GetEvents()[0].GetCustomProperties()["plan"] = stringValue(strings.Repeat("x", 1025))
	})
}

// askCompatibility adds to dir's capture, last, a CheckCompatibility asked by GET, which hosted
// answered with sdk.events.v1 at a minor no pug has.
func askCompatibility(t *testing.T, dir string) {
	t.Helper()
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.Exchanges = append(c.Exchanges, capture.Exchange{
		Request: capture.Request{Method: http.MethodGet, Path: checkcompat.Path, Header: http.Header{}, Query: "connect=v1&encoding=json&message=" +
			url.QueryEscape(`{"sdk":"sdk-fixture","requiredMinors":{"sdk.events.v1":1000000,"sdk.profiles.v1":1}}`)},
		Response: capture.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"packages":[` +
			`{"name":"sdk.events.v1","minor":1000000,"status":"PACKAGE_STATUS_SERVED"},{"name":"sdk.profiles.v1","minor":1,"status":"PACKAGE_STATUS_SERVED"}]}`)},
	})
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	// The fixture's descriptors are of what it calls, which CheckCompatibility isn't.
	if err := protoset.Save(dir, protoset.FromFiles(eventsv1.File_sdk_events_v1_events_proto, sdkprofilesv1.File_sdk_profiles_v1_profiles_proto,
		profilesv1.File_shared_profiles_v1_profiles_proto, activityv1.File_shared_activity_v1_activity_proto,
		protocolv1.File_public_protocol_v1_protocol_proto)); err != nil {
		t.Fatal(err)
	}
}

// copyFixture copies testdata/fixture into a directory of the test's own.
func copyFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"capture.json", "descriptors.binpb.gz", "readable.json"} {
		b, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// rewrite decodes the body of exchange i's request, or with answer its answer, into msg, lets
// edit change it, and stores it encoded as it was: binary or JSON, gzip-compressed or not.
func rewrite[M proto.Message](t *testing.T, dir string, i int, answer bool, msg M, edit func(M)) {
	t.Helper()
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	header, body := c.Exchanges[i].Request.Header, &c.Exchanges[i].Request.Body
	if answer {
		header, body = c.Exchanges[i].Response.Header, &c.Exchanges[i].Response.Body
	}
	b := *body
	gzipped := header.Get("Content-Encoding") == "gzip"
	if gzipped {
		b = gunzip(t, b)
	}
	unmarshal, marshal := proto.Unmarshal, proto.Marshal
	if strings.HasPrefix(header.Get("Content-Type"), "application/json") {
		unmarshal, marshal = protojson.Unmarshal, protojson.Marshal
	}
	if err := unmarshal(b, msg); err != nil {
		t.Fatalf("decode exchange %d: %v", i, err)
	}
	edit(msg)
	if b, err = marshal(msg); err != nil {
		t.Fatalf("encode exchange %d: %v", i, err)
	}
	if gzipped {
		b = gzipBytes(t, b)
	}
	*body = b
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
}

// ageCapture makes dir's capture one made earlier by: it stopped that much earlier, and every
// event it sent occurred that much earlier. A Timestamp property is the app's, whenever the
// capture was made, so it stays, as do hosted's answers.
func ageCapture(t *testing.T, dir string, by time.Duration) {
	t.Helper()
	c, err := capture.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.CapturedAt = c.CapturedAt.Add(-by)
	if err := c.Write(dir); err != nil {
		t.Fatal(err)
	}
	for i, ex := range c.Exchanges {
		if ex.Request.Method != http.MethodPost || ex.Request.Path != eventsv1connect.EventsServiceBatchCreateProcedure {
			continue
		}
		rewrite(t, dir, i, false, &eventsv1.BatchCreateRequest{}, func(r *eventsv1.BatchCreateRequest) {
			for _, e := range r.GetEvents() {
				e.SetOccurTime(timestamppb.New(e.GetOccurTime().AsTime().Add(-by)))
			}
		})
	}
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return out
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
