package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/gofeaturespb"
	"google.golang.org/protobuf/types/pluginpb"
)

func TestUseOpaqueAPIForPugDescriptors(t *testing.T) {
	t.Parallel()

	features := &descriptorpb.FeatureSet{
		Utf8Validation: descriptorpb.FeatureSet_NONE.Enum(),
	}
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 10000, protowire.VarintType), 1)
	features.ProtoReflect().SetUnknown(unknown)
	goFeatures := &gofeaturespb.GoFeatures{
		ApiLevel:                gofeaturespb.GoFeatures_API_OPEN.Enum(),
		LegacyUnmarshalJsonEnum: proto.Bool(false),
	}
	goFeatures.ProtoReflect().SetUnknown(unknown)
	proto.SetExtension(features, gofeaturespb.E_Go, goFeatures)

	pugFile := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("sdk/events/v1/events.proto"),
		Syntax:  proto.String("editions"),
		Edition: descriptorpb.Edition_EDITION_2024.Enum(),
		Options: &descriptorpb.FileOptions{
			GoPackage: proto.String("github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1;eventsv1"),
			Features:  features,
		},
	}
	pugDependency := proto.CloneOf(pugFile)
	pugDependency.Name = proto.String("common/v1/property_value.proto")
	pugDependency.Options.GoPackage = proto.String("github.com/pug-sh/pug/internal/gen/proto/common/v1;commonv1")
	pugDependency.Options.Features = nil
	pugFile.Dependency = []string{pugDependency.GetName()}

	external := proto.CloneOf(pugFile)
	external.Name = proto.String("vendor/external.proto")
	external.Options.GoPackage = proto.String("example.com/project/vendor")
	wkt := &descriptorpb.FileDescriptorProto{
		Name:   proto.String("google/protobuf/timestamp.proto"),
		Syntax: proto.String("proto3"),
		Options: &descriptorpb.FileOptions{
			GoPackage: proto.String("google.golang.org/protobuf/types/known/timestamppb"),
		},
	}
	legacyPug := proto.CloneOf(pugDependency)
	legacyPug.Name = proto.String("common/v1/legacy.proto")
	legacyPug.Syntax = proto.String("proto3")
	legacyPug.Edition = nil

	request := &pluginpb.CodeGeneratorRequest{
		FileToGenerate:        []string{pugFile.GetName()},
		Parameter:             proto.String("paths=source_relative"),
		ProtoFile:             []*descriptorpb.FileDescriptorProto{wkt, external, legacyPug, pugDependency, pugFile},
		SourceFileDescriptors: []*descriptorpb.FileDescriptorProto{proto.CloneOf(pugFile)},
	}
	want := proto.CloneOf(request)
	wantFeatures := proto.CloneOf(goFeatures)
	wantFeatures.ApiLevel = gofeaturespb.GoFeatures_API_OPAQUE.Enum()
	for _, file := range []*descriptorpb.FileDescriptorProto{want.ProtoFile[4], want.SourceFileDescriptors[0]} {
		proto.SetExtension(file.Options.Features, gofeaturespb.E_Go, wantFeatures)
	}
	want.ProtoFile[3].Options.Features = &descriptorpb.FeatureSet{}
	proto.SetExtension(want.ProtoFile[3].Options.Features, gofeaturespb.E_Go, &gofeaturespb.GoFeatures{
		ApiLevel: gofeaturespb.GoFeatures_API_OPAQUE.Enum(),
	})

	useOpaqueAPIForPugDescriptors(request)
	if diff := cmp.Diff(want, request, protocmp.Transform()); diff != "" {
		t.Fatalf("generator request mismatch (-want +got):\n%s", diff)
	}
}
