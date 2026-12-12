// Package checkcompat reads a CheckCompatibility exchange as an SDK does: the minor of each
// package the SDK said it requires, what the server answered, and whether the SDK runs on that
// answer. It reads fields by name, so a message decoded with a capture's own descriptors reads as
// well as one of pug's generated types.
package checkcompat

import (
	"fmt"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// Path is the procedure an SDK asks before it sends anything else.
const Path = "/public.protocol.v1.ProtocolService/CheckCompatibility"

// The public.protocol.v1.PackageStatus values an SDK knows.
const (
	statusServed     = 1
	statusDeprecated = 2
	statusDisabled   = 3
	statusRemoved    = 4
)

// Package is a server's entry for one package: the minor it has, and its PackageStatus.
type Package struct{ Minor, Status int32 }

// Verdict is what an SDK does with a package it requires, given the server's answer.
type Verdict int

const (
	Runs     Verdict = iota // served or deprecated at the minor the SDK needs, or a later one
	Older                   // unlisted, or at an earlier minor: the server predates the SDK
	Disabled                // compiled in, and turned off by the server's configuration
	Removed                 // no longer served: the SDK is too old for the server
	Unknown                 // a status the SDK doesn't know, which it holds on
)

// Requires is the minor of each package a CheckCompatibility request says the SDK needs.
func Requires(req protoreflect.Message) (map[string]int32, error) {
	fd, err := field(req.Descriptor(), "required_minors", "map<string, int32>", func(fd protoreflect.FieldDescriptor) bool {
		return fd.IsMap() && fd.MapKey().Kind() == protoreflect.StringKind && fd.MapValue().Kind() == protoreflect.Int32Kind
	})
	if err != nil {
		return nil, err
	}
	requires := map[string]int32{}
	req.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		requires[k.String()] = int32(v.Int())
		return true
	})
	return requires, nil
}

// Answer is a CheckCompatibility answer's packages by name, and its server_version. A package
// listed twice keeps its first entry, as an SDK does.
func Answer(resp protoreflect.Message) (map[string]Package, string, error) {
	md := resp.Descriptor()
	packages, err := field(md, "packages", "repeated message", func(fd protoreflect.FieldDescriptor) bool {
		return fd.IsList() && fd.Kind() == protoreflect.MessageKind
	})
	if err != nil {
		return nil, "", err
	}
	version, err := field(md, "server_version", "string", singular(protoreflect.StringKind))
	if err != nil {
		return nil, "", err
	}
	pmd := packages.Message()
	name, err := field(pmd, "name", "string", singular(protoreflect.StringKind))
	if err != nil {
		return nil, "", err
	}
	minor, err := field(pmd, "minor", "int32", singular(protoreflect.Int32Kind))
	if err != nil {
		return nil, "", err
	}
	status, err := field(pmd, "status", "enum", singular(protoreflect.EnumKind))
	if err != nil {
		return nil, "", err
	}
	byName := map[string]Package{}
	list := resp.Get(packages).List()
	for i := range list.Len() {
		p := list.Get(i).Message()
		n := p.Get(name).String()
		if _, seen := byName[n]; seen {
			continue
		}
		byName[n] = Package{Minor: int32(p.Get(minor).Int()), Status: int32(p.Get(status).Enum())}
	}
	return byName, resp.Get(version).String(), nil
}

// Judge is what an SDK that needs minor need of a package does, given the server's entry for it
// and whether the server listed it at all.
func Judge(need int32, p Package, listed bool) Verdict {
	if !listed {
		return Older
	}
	switch p.Status {
	case statusServed, statusDeprecated:
		if p.Minor >= need {
			return Runs
		}
		return Older
	case statusDisabled:
		return Disabled
	case statusRemoved:
		return Removed
	}
	return Unknown
}

// field is md's field called name, when ok says it has the type want describes.
func field(md protoreflect.MessageDescriptor, name, want string, ok func(protoreflect.FieldDescriptor) bool) (protoreflect.FieldDescriptor, error) {
	fd := md.Fields().ByName(protoreflect.Name(name))
	if fd == nil || !ok(fd) {
		return nil, fmt.Errorf("%s has no %s field %s", md.FullName(), want, name)
	}
	return fd, nil
}

func singular(k protoreflect.Kind) func(protoreflect.FieldDescriptor) bool {
	return func(fd protoreflect.FieldDescriptor) bool { return !fd.IsList() && !fd.IsMap() && fd.Kind() == k }
}
