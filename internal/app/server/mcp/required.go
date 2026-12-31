package mcp

import (
	"encoding/json"
	"slices"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"github.com/redpanda-data/protoc-gen-go-mcp/pkg/gen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// requestMessages maps each generated tool's name to its RPC's request message.
func requestMessages() map[string]protoreflect.MessageDescriptor {
	requests := make(map[string]protoreflect.MessageDescriptor)
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			methods := fd.Services().Get(i).Methods()
			for j := range methods.Len() {
				m := methods.Get(j)
				requests[gen.ToolNameForMethod(m)] = m.Input()
			}
		}
		return true
	})
	return requests
}

// requireValidated adds to an input schema, at every depth, the fields protovalidate
// requires of md, and takes out those it lets no request set. The generator requires a
// field only for google.api.field_behavior, which pug never sets, and of protovalidate's
// rules reads only (buf.validate.oneof).required. Output schemas are left alone, since
// clients check results against them and a response may leave out a field its request had
// to set.
func requireValidated(schema json.RawMessage, md protoreflect.MessageDescriptor) (json.RawMessage, error) {
	var root map[string]any
	if err := json.Unmarshal(schema, &root); err != nil {
		return nil, err
	}
	requireFields(root, md)
	return json.Marshal(root)
}

func requireFields(schema map[string]any, md protoreflect.MessageDescriptor) {
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		return
	}
	required, _ := schema["required"].([]any)
	fields := md.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		name := string(fd.Name())
		if oneof := fd.ContainingOneof(); oneof != nil && !oneof.IsSynthetic() {
			wrapper, _ := props[string(oneof.Name())].(map[string]any)
			members, _ := wrapper["properties"].(map[string]any)
			requireNested(members[name], fd)
			continue
		}
		if _, ok := props[name]; !ok {
			continue
		}
		if validatedEmpty(fd) {
			delete(props, name)
			continue
		}
		if validatedRequired(fd) && !slices.Contains(required, any(name)) {
			required = append(required, name)
		}
		requireNested(props[name], fd)
	}
	if len(required) > 0 {
		schema["required"] = required
	}
}

func requireNested(fieldSchema any, fd protoreflect.FieldDescriptor) {
	s, _ := fieldSchema.(map[string]any)
	switch {
	case s == nil:
	case fd.IsMap():
		requireNested(s["additionalProperties"], fd.MapValue())
	case fd.IsList():
		if fd.Message() != nil {
			items, _ := s["items"].(map[string]any)
			requireFields(items, fd.Message())
		}
	case fd.Message() != nil:
		requireFields(s, fd.Message())
	}
}

// validatedEmpty reports whether fd is the server's own, a list that may hold nothing in a request.
func validatedEmpty(fd protoreflect.FieldDescriptor) bool {
	rules, _ := proto.GetExtension(fd.Options(), validate.E_Field).(*validate.FieldRules)
	return rules.GetRepeated().HasMaxItems() && rules.GetRepeated().GetMaxItems() == 0
}

func validatedRequired(fd protoreflect.FieldDescriptor) bool {
	rules, _ := proto.GetExtension(fd.Options(), validate.E_Field).(*validate.FieldRules)
	return rules.GetRequired()
}
