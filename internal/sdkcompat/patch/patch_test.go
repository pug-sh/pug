package patch_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/patch"
)

var (
	eventMD       = eventsv1.File_sdk_events_v1_events_proto.Messages().ByName("Event")
	batchCreate   = eventsv1.File_sdk_events_v1_events_proto.Services().ByName("EventsService").Methods().ByName("BatchCreate")
	identifyMD    = sdkprofilesv1.File_sdk_profiles_v1_profiles_proto.Messages().ByName("IdentifyRequest")
	getProfile    = profilesv1.File_shared_profiles_v1_profiles_proto.Services().ByName("ProfilesService").Methods().ByName("Get")
	shift49h      = patch.Patches{Shift: 49 * time.Hour}
	shift49hInSec = int64(49 * 3600)
)

// Wire builders, so expected bytes are written out field by field rather than by the patcher.
func str(b []byte, num protowire.Number, s string) []byte {
	return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), s)
}

func msg(b []byte, num protowire.Number, sub []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), sub)
}

func varint(b []byte, num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), v)
}

// timestamp encodes a Timestamp or Duration; a zero field is left out, as proto3 does.
func timestamp(seconds int64, nanos int32) []byte {
	var b []byte
	if seconds != 0 {
		b = varint(b, 1, uint64(seconds))
	}
	if nanos != 0 {
		b = varint(b, 2, uint64(nanos))
	}
	return b
}

// entry encodes one map entry.
func entry(key string, value []byte) []byte {
	return msg(str(nil, 1, key), 2, value)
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

// event is an Event with its fields in reverse number order, an unknown field, two map entries
// and occur_time last. seconds is small enough that the shift lengthens its varint, so every
// length around it has to change.
func event(seconds int64) []byte {
	var b []byte
	b = msg(b, 9, str(str(nil, 2, "pug-go/0.1.0"), 1, "203.0.113.9"))
	b = varint(b, 8, 1)
	b = str(b, 7, "8b1f5e2a-3c4d-4e5f-8a9b-0c1d2e3f4a5b")
	b = str(b, 5, "$pageview")
	b = str(b, 4, "u_1")
	b = msg(b, 3, entry("plan", str(nil, 1, "pro")))
	b = msg(b, 3, entry("seats", varint(nil, 2, 3)))
	b = str(b, 1, "0d9b7a8e-1c1f-4c55-9a0e-5f1d6c2b3a41")
	b = varint(b, 999, 42)
	b = msg(b, 6, timestamp(seconds, 123000000))
	return b
}

func TestProtoPreservesUntouchedBytes(t *testing.T) {
	in := msg(msg(nil, 1, event(100)), 1, event(200))
	want := msg(msg(nil, 1, event(100+shift49hInSec)), 1, event(200+shift49hInSec))
	got, err := patch.Proto(in, batchCreate.Input(), shift49h)
	if err != nil {
		t.Fatalf("Proto: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("Proto changed more than the seconds and their lengths:\n got %x\nwant %x", got, want)
	}
}

func TestProtoShiftsEveryTimestamp(t *testing.T) {
	const occur, at = int64(1_796_687_999), int64(1_796_637_600) // 2026-12-07T23:59:59Z, 10:00:00Z
	build := func(occurSec, atSec, halfSec int64) []byte {
		var b []byte
		b = msg(b, 6, timestamp(occurSec, 123000000))
		b = msg(b, 3, entry("at", msg(nil, 5, timestamp(atSec, 5))))
		b = msg(b, 3, entry("took", msg(nil, 6, timestamp(7, 9))))         // a Duration: untouched
		b = msg(b, 3, entry("half", msg(nil, 5, timestamp(halfSec, 500)))) // seconds 0: field 1 omitted
		return b
	}
	got, err := patch.Proto(build(occur, at, 0), eventMD, shift49h)
	if err != nil {
		t.Fatalf("Proto: %v", err)
	}
	if want := build(occur+shift49hInSec, at+shift49hInSec, shift49hInSec); !bytes.Equal(got, want) {
		t.Errorf("Proto:\n got %x\nwant %x", got, want)
	}
}

func TestProtoSubstitutesStrings(t *testing.T) {
	p := patch.Patches{Strings: map[string]string{"p_123": "p_9876543"}}

	got, err := patch.Proto(varint(str(nil, 1, "p_123"), 2, 1), getProfile.Input(), p)
	if err != nil {
		t.Fatalf("Proto: %v", err)
	}
	if want := varint(str(nil, 1, "p_9876543"), 2, 1); !bytes.Equal(got, want) {
		t.Errorf("Proto(GetRequest):\n got %x\nwant %x", got, want)
	}

	inside := str(str(nil, 4, "user p_123"), 5, "p_123x")
	got, err = patch.Proto(inside, eventMD, p)
	if err != nil {
		t.Fatalf("Proto: %v", err)
	}
	if !bytes.Equal(got, inside) {
		t.Errorf("Proto replaced a minted value inside a longer string: %q", got)
	}

	// A Struct is the app's own data, left alone as the JSON patcher leaves it.
	traits := msg(str(nil, 1, "u_1"), 2, msg(nil, 1, entry("id", str(nil, 3, "p_123"))))
	got, err = patch.Proto(traits, identifyMD, p)
	if err != nil {
		t.Fatalf("Proto: %v", err)
	}
	if !bytes.Equal(got, traits) {
		t.Errorf("Proto changed a Struct: %x", got)
	}
}

// A map key is a name the app chose, never a value a server minted, so neither encoding replaces
// one; the value beside it is replaced.
func TestMapKeysStay(t *testing.T) {
	p := patch.Patches{Strings: map[string]string{"p_123": "p_9"}}

	in := msg(nil, 3, entry("p_123", str(nil, 1, "p_123")))
	got, err := patch.Proto(in, eventMD, p)
	if err != nil {
		t.Fatalf("Proto: %v", err)
	}
	if want := msg(nil, 3, entry("p_123", str(nil, 1, "p_9"))); !bytes.Equal(got, want) {
		t.Errorf("Proto:\n got %x\nwant %x", got, want)
	}

	got, err = patch.JSON([]byte(`{"customProperties":{"p_123":{"stringValue":"p_123"}}}`), eventMD, p)
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if want := `{"customProperties":{"p_123":{"stringValue":"p_9"}}}`; string(got) != want {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}

// Replaceable reads a decoded message by the rules Proto applies to the wire, so for every string
// a message holds, Replaceable lists it exactly when Proto would replace it.
func TestReplaceableIsWhatProtoReplaces(t *testing.T) {
	identify := str(nil, 1, "u_1")
	identify = msg(identify, 2, msg(nil, 1, entry("email", str(nil, 3, "a@example.com")))) // a Struct
	identify = str(identify, 3, "anon-1")
	cases := []struct {
		name    string
		md      protoreflect.MessageDescriptor
		wire    []byte
		strs    []string // every string in wire
		replace []string // the ones Proto replaces
	}{{
		name:    "events",
		md:      batchCreate.Input(),
		wire:    msg(nil, 1, event(100)),
		strs:    []string{"203.0.113.9", "pug-go/0.1.0", "8b1f5e2a-3c4d-4e5f-8a9b-0c1d2e3f4a5b", "$pageview", "u_1", "plan", "pro", "seats", "0d9b7a8e-1c1f-4c55-9a0e-5f1d6c2b3a41"},
		replace: []string{"$pageview", "0d9b7a8e-1c1f-4c55-9a0e-5f1d6c2b3a41", "203.0.113.9", "8b1f5e2a-3c4d-4e5f-8a9b-0c1d2e3f4a5b", "pro", "pug-go/0.1.0", "u_1"},
	}, {
		name:    "identify",
		md:      identifyMD,
		wire:    identify,
		strs:    []string{"u_1", "email", "a@example.com", "anon-1"},
		replace: []string{"anon-1", "u_1"},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := dynamicpb.NewMessage(tc.md)
			if err := proto.Unmarshal(tc.wire, m); err != nil {
				t.Fatal(err)
			}
			if got := patch.Replaceable(m); !slices.Equal(got, tc.replace) {
				t.Errorf("Replaceable = %q, want %q", got, tc.replace)
			}
			for _, s := range tc.strs {
				patched, err := patch.Proto(tc.wire, tc.md, patch.Patches{Strings: map[string]string{s: s + "!"}})
				if err != nil {
					t.Fatal(err)
				}
				if replaced := !bytes.Equal(patched, tc.wire); replaced != slices.Contains(tc.replace, s) {
					t.Errorf("Proto replaces %q: %v, want %v", s, replaced, !replaced)
				}
			}
		})
	}
}

func TestProtoRefusesBadWire(t *testing.T) {
	if _, err := patch.Proto([]byte{0x0a, 0x05, 'a'}, eventMD, shift49h); err == nil {
		t.Error("Proto accepted a field longer than its message")
	}
}

func TestJSONShift(t *testing.T) {
	in := `{ "events": [ {"eventId": null, "unknown": {"a": [1, {"b": "2026-01-01T00:00:00Z"}]},
	  "occurTime": "2026-12-07T23:59:59.123Z",
	  "customProperties": {"at": {"timestampValue": "2026-12-07T10:00:00+05:30"},
	    "took": {"durationValue": "7.5s"}, "plan": {"stringValue": "2026-12-07T23:59:59Z"}},
	  "kind": "$pageview"} ] }`
	want := `{ "events": [ {"eventId": null, "unknown": {"a": [1, {"b": "2026-01-01T00:00:00Z"}]},
	  "occurTime": "2026-12-10T00:59:59.123Z",
	  "customProperties": {"at": {"timestampValue": "2026-12-09T11:00:00+05:30"},
	    "took": {"durationValue": "7.5s"}, "plan": {"stringValue": "2026-12-07T23:59:59Z"}},
	  "kind": "$pageview"} ] }`
	got, err := patch.JSON([]byte(in), batchCreate.Input(), shift49h)
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if string(got) != want {
		t.Errorf("JSON:\n got %s\nwant %s", got, want)
	}
}

func TestJSONMatchesProtoNames(t *testing.T) {
	got, err := patch.JSON([]byte(`{"event_id":"e1","occur_time":"2026-12-07T23:59:59Z"}`), eventMD, shift49h)
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if want := `{"event_id":"e1","occur_time":"2026-12-10T00:59:59Z"}`; string(got) != want {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}

func TestJSONSubstitutesStrings(t *testing.T) {
	p := patch.Patches{Shift: 49 * time.Hour, Strings: map[string]string{"p_123": `p_"9"`}}
	got, err := patch.JSON([]byte(`{"id":"p_123","includeBots":true}`), getProfile.Input(), p)
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if want := `{"id":"p_\"9\"","includeBots":true}`; string(got) != want {
		t.Errorf("JSON = %s, want %s", got, want)
	}

	// A Struct is the app's own JSON: none of it is a field the patcher knows.
	traits := `{"externalId":"u_1","traits":{"id":"p_123","at":"2026-12-07T23:59:59Z","n":[{"occurTime":"2026-12-07T23:59:59Z"}]}}`
	got, err = patch.JSON([]byte(traits), identifyMD, p)
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if string(got) != traits {
		t.Errorf("JSON changed a Struct: %s", got)
	}
}

func TestRequestGzipAndStreaming(t *testing.T) {
	in := msg(nil, 1, event(100))
	want := msg(nil, 1, event(100+shift49hInSec))
	post := func(header http.Header, body []byte) capture.Request {
		return capture.Request{Method: http.MethodPost, Path: "/sdk.events.v1.EventsService/BatchCreate", Header: header, Body: body}
	}

	t.Run("gzip body", func(t *testing.T) {
		h := http.Header{"Content-Type": {"application/proto"}, "Content-Encoding": {"gzip"}}
		got, err := patch.Request(post(h, gzipBytes(t, in)), batchCreate, shift49h)
		if err != nil {
			t.Fatalf("Request: %v", err)
		}
		if !bytes.Equal(gunzip(t, got.Body), want) {
			t.Errorf("patched body = %x, want %x", gunzip(t, got.Body), want)
		}
	})
	t.Run("stream frames", func(t *testing.T) {
		h := http.Header{"Content-Type": {"application/connect+proto"}, "Connect-Content-Encoding": {"gzip"}}
		body := capture.JoinEnvelopes([]capture.Envelope{{Data: in}, {Flags: 1, Data: gzipBytes(t, in)}})
		got, err := patch.Request(post(h, body), batchCreate, shift49h)
		if err != nil {
			t.Fatalf("Request: %v", err)
		}
		frames, err := capture.SplitEnvelopes(got.Body)
		if err != nil {
			t.Fatalf("the patched stream doesn't split: %v", err)
		}
		if len(frames) != 2 || frames[0].Flags != 0 || frames[1].Flags != 1 {
			t.Fatalf("patched frames = %+v", frames)
		}
		if !bytes.Equal(frames[0].Data, want) || !bytes.Equal(gunzip(t, frames[1].Data), want) {
			t.Errorf("patched frames hold %x and %x, want %x", frames[0].Data, gunzip(t, frames[1].Data), want)
		}
	})
	t.Run("no change keeps the bytes", func(t *testing.T) {
		h := http.Header{"Content-Type": {"application/proto"}, "Content-Encoding": {"gzip"}}
		original := gzipBytes(t, in)
		got, err := patch.Request(post(h, original), batchCreate, patch.Patches{})
		if err != nil {
			t.Fatalf("Request: %v", err)
		}
		if !bytes.Equal(got.Body, original) {
			t.Error("a request needing no change was recompressed")
		}
	})
	t.Run("preflight", func(t *testing.T) {
		req := capture.Request{Method: http.MethodOptions, Path: "/sdk.events.v1.EventsService/BatchCreate", Header: http.Header{}}
		got, err := patch.Request(req, batchCreate, shift49h)
		if err != nil || got.Body != nil || got.Method != http.MethodOptions {
			t.Errorf("Request(OPTIONS) = %+v, %v", got, err)
		}
	})
}

func TestRequestRefusesGETChange(t *testing.T) {
	get := func(id string) capture.Request {
		q := "connect=v1&encoding=proto&base64=1&message=" + base64.RawURLEncoding.EncodeToString(str(nil, 1, id))
		return capture.Request{Method: http.MethodGet, Path: "/shared.profiles.v1.ProfilesService/Get", Query: q, Header: http.Header{}}
	}
	p := patch.Patches{Shift: time.Hour, Strings: map[string]string{"p_123": "p_9"}}

	if _, err := patch.Request(get("p_123"), getProfile, p); err == nil || !strings.Contains(err.Error(), "can't patch a Connect GET request") {
		t.Errorf("Request of a GET needing a change: error = %v", err)
	}
	untouched := get("p_456")
	got, err := patch.Request(untouched, getProfile, p)
	if err != nil || got.Query != untouched.Query {
		t.Errorf("Request of a GET needing no change = %q, %v", got.Query, err)
	}
}

func TestShiftForKeepsCookielessWindow(t *testing.T) {
	captured := time.Date(2026, 12, 7, 23, 59, 59, 0, time.UTC)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	shift := patch.ShiftFor(captured, now)
	if shift%time.Second != 0 {
		t.Errorf("ShiftFor = %v, want whole seconds", shift)
	}
	occurred := time.Date(2026, 12, 7, 23, 59, 58, 0, time.UTC) // a second before the capture stopped
	if got := occurred.Add(shift).UTC(); got.Format(time.DateOnly) != "2026-12-11" {
		t.Errorf("an event from just before the capture lands on %v, want today, 2026-12-11", got)
	}
	if got := patch.ShiftFor(captured, captured.Add(1500*time.Millisecond)); got != time.Second {
		t.Errorf("ShiftFor 1.5s later = %v, want 1s", got)
	}
}
