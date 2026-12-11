package protover

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

var fixture = map[string]string{
	"sdk/ev/v1/ev.proto": `edition = "2023";

package sdk.ev.v1;

import "buf/validate/validate.proto";
import "common/v1/opts.proto";
import "common/v1/value.proto";

service EventsService {
  rpc Send(SendRequest) returns (SendResponse);
}

message SendRequest {
  repeated Event events = 1 [(buf.validate.field).repeated.max_items = 100];
}

message SendResponse {}

message Event {
  string name = 1 [(buf.validate.field).string.min_len = 1, (buf.validate.field).string.max_len = 64];
  common.v1.Value value = 2;
  Kind kind = 3;
  repeated int64 counts = 4;
  int32 level = 5;
  map<string, string> tags = 6;
  string note = 7 [(common.v1.label) = "n", (common.v1.weight) = 2];
}

enum Kind {
  KIND_UNSPECIFIED = 0;
  KIND_CLICK = 1;
}

message Batch {
  repeated Event events = 1;
}
`,
	"common/v1/value.proto": `edition = "2023";

package common.v1;

message Value {
  oneof kind {
    string text = 1;
    int64 number = 2;
  }
}
`,
	"common/v1/opts.proto": `edition = "2023";

package common.v1;

import "google/protobuf/descriptor.proto";

extend google.protobuf.FieldOptions {
  string label = 50001;
  int32 weight = 50002;
}
`,
	"shared/other/v1/other.proto": `edition = "2023";

package shared.other.v1;

service OtherService {
  rpc Get(GetRequest) returns (GetResponse);
}

message GetRequest {}

message GetResponse {}
`,
}

const ev = "sdk/ev/v1/ev.proto"

type edit struct{ file, old, new string }

// edited returns a copy of the fixture with each edit applied in order. An edit
// whose old text isn't in its file exactly once fails the test, so a typo in a
// case can't pass by changing nothing.
func edited(t *testing.T, edits ...edit) map[string]string {
	t.Helper()
	out := maps.Clone(fixture)
	for _, e := range edits {
		if n := strings.Count(out[e.file], e.old); n != 1 {
			t.Fatalf("edit of %s: %q occurs %d times, want once", e.file, e.old, n)
		}
		out[e.file] = strings.Replace(out[e.file], e.old, e.new, 1)
	}
	return out
}

func digestOf(t *testing.T, sources map[string]string, pkg protoreflect.FullName) string {
	t.Helper()
	got, err := Digest(compile(t, sources), pkg, map[protoreflect.FullName]bool{"sdk.ev.v1.Batch": true})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

var to2024 = []edit{
	{ev, `edition = "2023";`, `edition = "2024";`},
	{"common/v1/value.proto", `edition = "2023";`, `edition = "2024";`},
	{"common/v1/opts.proto", `edition = "2023";`, `edition = "2024";`},
}

// Each case writes the same wire contract differently, so none may raise a minor.
func TestDigestIgnores(t *testing.T) {
	base := digestOf(t, fixture, "sdk.ev.v1")
	cases := []struct {
		name  string
		edits []edit
	}{
		{"comments", []edit{{ev, "message SendResponse {}", "// SendResponse is empty.\nmessage SendResponse {}"}}},
		{"file options", []edit{{ev, "package sdk.ev.v1;", "package sdk.ev.v1;\n\noption go_package = \"example.com/ev\";"}}},
		{"deprecated field", []edit{{ev, "Kind kind = 3;", "Kind kind = 3 [deprecated = true];"}}},
		{"deprecated method", []edit{{ev, "rpc Send(SendRequest) returns (SendResponse);", "rpc Send(SendRequest) returns (SendResponse) {\n    option deprecated = true;\n  }"}}},
		{"deprecated service", []edit{{ev, "service EventsService {", "service EventsService {\n  option deprecated = true;"}}},
		{"deprecated message", []edit{{ev, "message SendResponse {}", "message SendResponse {\n  option deprecated = true;\n}"}}},
		{"deprecated value", []edit{{ev, "KIND_CLICK = 1;", "KIND_CLICK = 1 [deprecated = true];"}}},
		{"declaration order", []edit{
			{ev, "message SendResponse {}\n", ""},
			{ev, "message Batch {", "message SendResponse {}\n\nmessage Batch {"},
		}},
		{"rule order", []edit{{ev,
			"(buf.validate.field).string.min_len = 1, (buf.validate.field).string.max_len = 64",
			"(buf.validate.field).string.max_len = 64, (buf.validate.field).string.min_len = 1",
		}}},
		{"custom option order", []edit{{ev, `(common.v1.label) = "n", (common.v1.weight) = 2`, `(common.v1.weight) = 2, (common.v1.label) = "n"`}}},
		// Only Batch's body ends this way; Batch is internal.
		{"internal message", []edit{{ev, "repeated Event events = 1;\n}\n", "repeated Event events = 1;\n  string source = 2;\n}\n"}}},
		{"edition 2024", to2024},
		// #254 sets this feature on TimeRangePreset; it checks names, not the wire.
		{"2024 with a naming-style feature", append(slices.Clone(to2024),
			edit{ev, "enum Kind {", "enum Kind {\n  option features.enforce_naming_style = STYLE_LEGACY;"})},
		// #254 also adds these keywords; they decide what other files may import.
		{"2024 with visibility keywords", append(slices.Clone(to2024),
			edit{ev, "message Event {", "export message Event {"},
			edit{ev, "enum Kind {", "export enum Kind {"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := digestOf(t, edited(t, c.edits...), "sdk.ev.v1"); got != base {
				t.Errorf("digest changed:\n got %s\nwant %s", got, base)
			}
		})
	}
}

// Each case changes what goes over the wire or what the server accepts, so each
// must raise the minor.
func TestDigestCounts(t *testing.T) {
	base := digestOf(t, fixture, "sdk.ev.v1")
	cases := []struct {
		name  string
		edits []edit
	}{
		{"field added", []edit{{ev, "int32 level = 5;", "int32 level = 5;\n  string extra = 8;"}}},
		{"field renamed", []edit{{ev, "int32 level = 5;", "int32 depth = 5;"}}},
		{"field number", []edit{{ev, "int32 level = 5;", "int32 level = 9;"}}},
		{"JSON name", []edit{{ev, "int32 level = 5;", `int32 level = 5 [json_name = "lvl"];`}}},
		{"type", []edit{{ev, "int32 level = 5;", "int64 level = 5;"}}},
		{"cardinality", []edit{{ev, "int32 level = 5;", "repeated int32 level = 5;"}}},
		{"presence", []edit{{ev, "int32 level = 5;", "int32 level = 5 [features.field_presence = IMPLICIT];"}}},
		{"default", []edit{{ev, "int32 level = 5;", "int32 level = 5 [default = 3];"}}},
		{"packing", []edit{{ev, "repeated int64 counts = 4;", "repeated int64 counts = 4 [features.repeated_field_encoding = EXPANDED];"}}},
		{"map value", []edit{{ev, "map<string, string> tags = 6;", "map<string, int64> tags = 6;"}}},
		{"delimited", []edit{{ev, "common.v1.Value value = 2;", "common.v1.Value value = 2 [features.message_encoding = DELIMITED];"}}},
		{"utf8", []edit{{"common/v1/value.proto", "string text = 1;", "string text = 1 [features.utf8_validation = NONE];"}}},
		{"oneof", []edit{{"common/v1/value.proto", "    int64 number = 2;\n  }", "  }\n  int64 number = 2;"}}},
		{"enum value", []edit{{ev, "KIND_CLICK = 1;", "KIND_CLICK = 1;\n  KIND_VIEW = 2;"}}},
		{"closed enum", []edit{{ev, "enum Kind {", "enum Kind {\n  option features.enum_type = CLOSED;"}}},
		{"method added", []edit{{ev, "rpc Send(SendRequest) returns (SendResponse);", "rpc Send(SendRequest) returns (SendResponse);\n  rpc Ping(SendResponse) returns (SendResponse);"}}},
		{"streaming", []edit{{ev, "returns (SendResponse);", "returns (stream SendResponse);"}}},
		{"idempotency", []edit{{ev, "rpc Send(SendRequest) returns (SendResponse);", "rpc Send(SendRequest) returns (SendResponse) {\n    option idempotency_level = NO_SIDE_EFFECTS;\n  }"}}},
		{"validation rule", []edit{{ev, "string.max_len = 64", "string.max_len = 65"}}},
		{"custom option value", []edit{{ev, "(common.v1.weight) = 2", "(common.v1.weight) = 3"}}},
		// The import alone renders nothing, so only the option can change the digest.
		{"oneof option", []edit{
			{"common/v1/value.proto", "package common.v1;\n", "package common.v1;\n\nimport \"buf/validate/validate.proto\";\n"},
			{"common/v1/value.proto", "  oneof kind {\n", "  oneof kind {\n    option (buf.validate.oneof).required = true;\n"},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := digestOf(t, edited(t, c.edits...), "sdk.ev.v1"); got == base {
				t.Errorf("digest unchanged: %s", got)
			}
		})
	}
}

func TestDigestFollowsImports(t *testing.T) {
	changed := edited(t, edit{"common/v1/value.proto", "int64 number = 2;", "int64 number = 2;\n    bool flag = 3;"})
	if digestOf(t, changed, "sdk.ev.v1") == digestOf(t, fixture, "sdk.ev.v1") {
		t.Error("sdk.ev.v1 imports common/v1/value.proto, yet changing that file left its digest alone")
	}
	if digestOf(t, changed, "shared.other.v1") != digestOf(t, fixture, "shared.other.v1") {
		t.Error("shared.other.v1 doesn't import common/v1/value.proto, yet changing that file moved its digest")
	}
}

// The version table lives in public/protocol/ and changes with every minor, so a
// package importing it must not have its digest follow it.
func TestDigestLeavesOutPublicProtocol(t *testing.T) {
	variant := func(body string) map[string]string {
		sources := edited(t, edit{ev, `import "common/v1/value.proto";`, "import \"common/v1/value.proto\";\nimport \"public/protocol/v1/p.proto\";"})
		sources["public/protocol/v1/p.proto"] = "edition = \"2023\";\n\npackage public.protocol.v1;\n\nmessage P {" + body + "}\n"
		return sources
	}
	if a, b := digestOf(t, variant(""), "sdk.ev.v1"), digestOf(t, variant(" string x = 1; "), "sdk.ev.v1"); a != b {
		t.Errorf("a change under public/protocol/ moved the digest: %s, then %s", a, b)
	}
}

func TestDigestFormat(t *testing.T) {
	got := digestOf(t, fixture, "sdk.ev.v1")
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(got) {
		t.Errorf("digest %q, want sha256: and 64 lowercase hex digits", got)
	}
}

func TestDigestGolden(t *testing.T) {
	const want = "sha256:923a113fe544df3303c8646a96d8b70c2b6a9e51780bb442bea8e79210bb7885"
	if got := digestOf(t, fixture, "sdk.ev.v1"); got != want {
		t.Errorf("the canonical form changed: got %s, want %s.\n"+
			"Every package's minor rises with it at the next make rpc, so change the form only on purpose, then update want.", got, want)
	}
}

// An option the build can't resolve would be digested as opaque bytes, whose
// order isn't stable, so Digest refuses it and names the element.
func TestDigestRefusesUnresolvedOption(t *testing.T) {
	set := compileSet(t, fixture)
	var field *descriptorpb.FieldDescriptorProto
	for _, f := range set.GetFile() {
		if f.GetName() != ev {
			continue
		}
		for _, m := range f.GetMessageType() {
			if m.GetName() == "Event" {
				field = m.GetField()[0]
			}
		}
	}
	if field.GetName() != "name" {
		t.Fatalf("Event's field 0 is %q, want name", field.GetName())
	}
	opts := field.GetOptions().ProtoReflect()
	extra := protowire.AppendVarint(protowire.AppendTag(nil, 59999, protowire.VarintType), 1)
	opts.SetUnknown(append(opts.GetUnknown(), extra...))
	files, err := protodesc.NewFiles(set)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Digest(files, "sdk.ev.v1", nil); err == nil || !strings.Contains(err.Error(), "sdk.ev.v1.Event.name") {
		t.Errorf("Digest = %v, want an error naming sdk.ev.v1.Event.name", err)
	}
}

func TestPackages(t *testing.T) {
	sources := edited(t, edit{"shared/other/v1/other.proto", "service OtherService {", "service OtherService {\n  option deprecated = true;"})
	sources["public/thing/v1/thing.proto"] = "edition = \"2023\";\n\npackage public.thing.v1;\n\nservice ThingService {}\n"
	sources["dashboard/board/v1/board.proto"] = "edition = \"2023\";\n\npackage dashboard.board.v1;\n\nservice BoardService {}\n"
	got := Packages(compile(t, sources))
	want := map[protoreflect.FullName]bool{"sdk.ev.v1": false, "shared.other.v1": true}
	if !maps.Equal(got, want) {
		t.Errorf("Packages = %v, want %v", got, want)
	}
}

func TestCheckInternal(t *testing.T) {
	files := compile(t, fixture)
	got, err := CheckInternal(files, map[string][]string{"sdk.ev.v1": {"Batch"}})
	if err != nil {
		t.Fatalf("Batch: %v", err)
	}
	if want := map[protoreflect.FullName]bool{"sdk.ev.v1.Batch": true}; !maps.Equal(got, want) {
		t.Errorf("CheckInternal = %v, want %v", got, want)
	}
	for _, name := range []string{
		"Event",        // reached through SendRequest.events
		"SendResponse", // a method's output
		"Missing",      // no such message
		"Kind",         // an enum
	} {
		if _, err := CheckInternal(files, map[string][]string{"sdk.ev.v1": {name}}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("CheckInternal(%s) = %v, want an error naming it", name, err)
		}
	}
}

// Digest leaves a listed message out of every package's digest, so the check
// covers every SDK-facing package's methods, and everything nested in a listed
// message.
func TestCheckInternalReach(t *testing.T) {
	nested := edit{ev, "message Batch {\n  repeated Event events = 1;", "message Batch {\n  repeated Event events = 1;\n  message Inner { string s = 1; }\n  enum Mode { MODE_UNSPECIFIED = 0; }"}
	cases := []struct {
		name, method string
		edits        []edit
	}{
		{"another package's method", "shared.other.v1.OtherService.Get", []edit{
			{"shared/other/v1/other.proto", "service OtherService {", "import \"sdk/ev/v1/ev.proto\";\n\nservice OtherService {"},
			{"shared/other/v1/other.proto", "message GetResponse {}", "message GetResponse {\n  sdk.ev.v1.Batch batch = 1;\n}"},
		}},
		{"a nested message", "sdk.ev.v1.EventsService.Send", []edit{nested, {ev, "message SendResponse {}", "message SendResponse {\n  Batch.Inner inner = 1;\n}"}}},
		{"a nested enum", "sdk.ev.v1.EventsService.Send", []edit{nested, {ev, "message SendResponse {}", "message SendResponse {\n  Batch.Mode mode = 1;\n}"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := CheckInternal(compile(t, edited(t, c.edits...)), map[string][]string{"sdk.ev.v1": {"Batch"}})
			if err == nil || !strings.Contains(err.Error(), "sdk.ev.v1.Batch") || !strings.Contains(err.Error(), c.method) {
				t.Errorf("CheckInternal = %v, want an error naming sdk.ev.v1.Batch and %s", err, c.method)
			}
		})
	}
}
