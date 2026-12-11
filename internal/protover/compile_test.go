package protover

import (
	"maps"
	"slices"
	"testing"

	"github.com/bufbuild/protocompile/experimental/incremental"
	"github.com/bufbuild/protocompile/experimental/incremental/queries"
	"github.com/bufbuild/protocompile/experimental/ir"
	"github.com/bufbuild/protocompile/experimental/report"
	"github.com/bufbuild/protocompile/experimental/source"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// validateStandIn stands in for protovalidate's buf/validate/validate.proto,
// with its real numbers for the rules the fixtures use. The compiler opens
// imports as source text only, and Digest never renders a file under buf/, so
// all the stand-in has to get right is what the options decode to.
const validateStandIn = `syntax = "proto2";

package buf.validate;

import "google/protobuf/descriptor.proto";

extend google.protobuf.FieldOptions {
  optional FieldRules field = 1159;
}

extend google.protobuf.OneofOptions {
  optional OneofRules oneof = 1159;
}

message OneofRules {
  optional bool required = 1;
}

message FieldRules {
  oneof type {
    StringRules string = 14;
    RepeatedRules repeated = 18;
  }
}

message StringRules {
  optional uint64 min_len = 2;
  optional uint64 max_len = 3;
}

message RepeatedRules {
  optional uint64 max_items = 2;
}
`

// compileSet compiles sources into what `buf build --as-file-descriptor-set`
// writes, with the compiler buf's image builder uses, and reads it back as
// cmd/protocol reads the image: every file with all its imports, each import
// ahead of the files that use it.
func compileSet(t *testing.T, sources map[string]string) *descriptorpb.FileDescriptorSet {
	t.Helper()
	files := map[string]*source.File{}
	for path, text := range sources {
		files[path] = source.NewFile(path, text)
	}
	opener := &source.Openers{
		source.NewMap(files),
		source.NewMap(map[string]*source.File{
			"buf/validate/validate.proto": source.NewFile("buf/validate/validate.proto", validateStandIn),
		}),
		source.WKTs(),
	}
	results, diagnostics, err := incremental.Run(t.Context(), incremental.New(), queries.FDS{
		Opener:    opener,
		Session:   new(ir.Session),
		Workspace: source.NewWorkspace(slices.Sorted(maps.Keys(sources))...),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diagnostics.Diagnostics {
		if d.Level() <= report.Error {
			t.Fatalf("compiling the fixture: %s: %s", d.Primary().Path(), d.Message())
		}
	}
	if results[0].Fatal != nil {
		t.Fatal(results[0].Fatal)
	}
	// The compiler keeps every option as unknown bytes. Parsing the set back, as
	// buf does before writing an image and cmd/protocol does reading one, turns
	// the descriptor options (features, deprecated) into the fields protodesc reads.
	b, err := proto.Marshal(results[0].Value)
	if err != nil {
		t.Fatal(err)
	}
	set := &descriptorpb.FileDescriptorSet{}
	if err := proto.Unmarshal(b, set); err != nil {
		t.Fatal(err)
	}
	return set
}

// compile is compileSet read back the way cmd/protocol reads buf's image.
func compile(t *testing.T, sources map[string]string) *protoregistry.Files {
	t.Helper()
	files, err := protodesc.NewFiles(compileSet(t, sources))
	if err != nil {
		t.Fatal(err)
	}
	return files
}
