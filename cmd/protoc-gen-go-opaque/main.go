// Command protoc-gen-go-opaque generates Pug's internal Go protobuf types with
// the Opaque API while the published schemas retain the Open Struct API.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/gofeaturespb"
	"google.golang.org/protobuf/types/pluginpb"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "protoc-gen-go-opaque: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("read generator request: %w", err)
	}

	req := &pluginpb.CodeGeneratorRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		return fmt.Errorf("decode generator request: %w", err)
	}
	useOpaqueAPIForPugDescriptors(req)

	data, err = proto.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode generator request: %w", err)
	}

	cmd := exec.CommandContext(context.Background(), "go", "tool", "protoc-gen-go")
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func useOpaqueAPIForPugDescriptors(req *pluginpb.CodeGeneratorRequest) {
	// File-level features take precedence over protoc-gen-go's API level flags.
	// Apply the override to imported Pug files too, since the generator resolves
	// their Go types even when the current invocation doesn't generate them.
	for _, files := range [][]*descriptorpb.FileDescriptorProto{req.GetProtoFile(), req.GetSourceFileDescriptors()} {
		for _, file := range files {
			opts := file.GetOptions()
			if file.GetSyntax() != "editions" ||
				!strings.HasPrefix(opts.GetGoPackage(), "github.com/pug-sh/pug/internal/gen/proto/") {
				continue
			}

			if opts.Features == nil {
				opts.Features = &descriptorpb.FeatureSet{}
			}
			features := proto.GetExtension(opts.Features, gofeaturespb.E_Go).(*gofeaturespb.GoFeatures)
			if features == nil {
				features = &gofeaturespb.GoFeatures{}
			}
			features.ApiLevel = gofeaturespb.GoFeatures_API_OPAQUE.Enum()
			proto.SetExtension(opts.Features, gofeaturespb.E_Go, features)
		}
	}
}
