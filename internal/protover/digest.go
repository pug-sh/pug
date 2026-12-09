// Package protover keeps the minor of each SDK-facing proto package: it digests
// what a package sends and accepts, compares the digests with protocol.json at
// main, and writes protocol.json and the version table that CheckCompatibility serves
// (docs/architecture/protocol.md).
package protover

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Packages returns every package that has a file under sdk/ or shared/
// declaring a service: the packages an SDK calls. A package maps to true when
// one of its services is deprecated.
func Packages(files *protoregistry.Files) map[protoreflect.FullName]bool {
	out := map[protoreflect.FullName]bool{}
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		sdkFacing := strings.HasPrefix(fd.Path(), "sdk/") || strings.HasPrefix(fd.Path(), "shared/")
		if !sdkFacing || fd.Services().Len() == 0 {
			return true
		}
		deprecated := out[fd.Package()]
		for i := range fd.Services().Len() {
			opts, _ := fd.Services().Get(i).Options().(*descriptorpb.ServiceOptions)
			deprecated = deprecated || opts.GetDeprecated()
		}
		out[fd.Package()] = deprecated
		return true
	})
	return out
}

// Digest returns the contract digest of pkg: a sha256 over a canonical
// rendering of the package's files and the pug files they import. The
// rendering covers every message, field, enum, service and method with its
// resolved wire behavior and its options. It leaves out comments, file
// options, deprecated markers, edition features as written (their effect is
// rendered field by field), files under google/, buf/ and public/protocol/, and
// the messages in internal (fully qualified) with everything nested in them.
func Digest(files *protoregistry.Files, pkg protoreflect.FullName, internal map[protoreflect.FullName]bool) (string, error) {
	var roots []protoreflect.FileDescriptor
	files.RangeFilesByPackage(pkg, func(fd protoreflect.FileDescriptor) bool {
		roots = append(roots, fd)
		return true
	})
	if len(roots) == 0 {
		return "", fmt.Errorf("package %s has no files", pkg)
	}
	r := renderer{types: dynamicpb.NewTypes(files), internal: internal}
	seen := map[string]bool{}
	var walk func(protoreflect.FileDescriptor) error
	walk = func(fd protoreflect.FileDescriptor) error {
		if seen[fd.Path()] || leftOut(fd.Path()) {
			return nil
		}
		seen[fd.Path()] = true
		if err := r.file(fd); err != nil {
			return err
		}
		for i := range fd.Imports().Len() {
			if err := walk(fd.Imports().Get(i).FileDescriptor); err != nil {
				return err
			}
		}
		return nil
	}
	for _, fd := range roots {
		if err := walk(fd); err != nil {
			return "", err
		}
	}
	slices.Sort(r.lines)
	sum := sha256.Sum256([]byte(strings.Join(r.lines, "\n")))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// leftOut reports a file whose contents no package's digest covers: the
// well-known and protovalidate files, which change only with a dependency
// bump, and the version table, which changes with every minor.
func leftOut(path string) bool {
	return strings.HasPrefix(path, "google/") || strings.HasPrefix(path, "buf/") || strings.HasPrefix(path, "public/protocol/")
}

// CheckInternal checks the internal messages protocol.json lists, by package,
// and returns them fully qualified, as Digest takes them. Each must be a
// top-level message of its package that no method of any SDK-facing package
// takes or returns at any depth, nor anything nested in it: a message only the
// server and its workers exchange. Digests leave an internal message and
// everything in it out of every package, so one an SDK could reach would hide
// a change to its contract. A package with no files left, such as a removed
// one, has nothing to check.
func CheckInternal(files *protoregistry.Files, listed map[string][]string) (map[protoreflect.FullName]bool, error) {
	internal := map[protoreflect.FullName]bool{}
	for _, pkgName := range slices.Sorted(maps.Keys(listed)) {
		pkg := protoreflect.FullName(pkgName)
		if files.NumFilesByPackage(pkg) == 0 {
			continue
		}
		for _, name := range listed[pkgName] {
			d, err := files.FindDescriptorByName(pkg.Append(protoreflect.Name(name)))
			if err != nil {
				return nil, fmt.Errorf("internal message %s: package %s has no such message", name, pkg)
			}
			md, isMessage := d.(protoreflect.MessageDescriptor)
			if _, topLevel := d.Parent().(protoreflect.FileDescriptor); !isMessage || !topLevel {
				return nil, fmt.Errorf("internal message %s: not a top-level message of package %s", name, pkg)
			}
			internal[md.FullName()] = true
		}
	}
	if len(internal) == 0 {
		return internal, nil
	}
	// within names the listed message d is, or is nested in.
	within := func(d protoreflect.Descriptor) (protoreflect.FullName, bool) {
		for ; d != nil; d = d.Parent() {
			if internal[d.FullName()] {
				return d.FullName(), true
			}
		}
		return "", false
	}
	reached := func(d protoreflect.Descriptor, method protoreflect.FullName) error {
		if name, ok := within(d); ok {
			if name == d.FullName() {
				return fmt.Errorf("internal message %s is reached from method %s, so an SDK sends or receives it", name, method)
			}
			return fmt.Errorf("%s, in internal message %s, is reached from method %s, so an SDK sends or receives it", d.FullName(), name, method)
		}
		return nil
	}
	seen := map[protoreflect.FullName]bool{}
	var reach func(md protoreflect.MessageDescriptor, method protoreflect.FullName) error
	reach = func(md protoreflect.MessageDescriptor, method protoreflect.FullName) error {
		if err := reached(md, method); err != nil {
			return err
		}
		if seen[md.FullName()] {
			return nil
		}
		seen[md.FullName()] = true
		for i := range md.Fields().Len() {
			fd := md.Fields().Get(i)
			if ed := fd.Enum(); ed != nil {
				if err := reached(ed, method); err != nil {
					return err
				}
			}
			// A map field's message is its entry, whose value field the walk then reaches.
			if m := fd.Message(); m != nil {
				if err := reach(m, method); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, pkg := range slices.Sorted(maps.Keys(Packages(files))) {
		var err error
		files.RangeFilesByPackage(pkg, func(fd protoreflect.FileDescriptor) bool {
			for i := range fd.Services().Len() {
				methods := fd.Services().Get(i).Methods()
				for j := range methods.Len() {
					m := methods.Get(j)
					if err = reach(m.Input(), m.FullName()); err != nil {
						return false
					}
					if err = reach(m.Output(), m.FullName()); err != nil {
						return false
					}
				}
			}
			return true
		})
		if err != nil {
			return nil, err
		}
	}
	return internal, nil
}

// errUnresolved marks option bytes that no file of the build declares.
var errUnresolved = errors.New("an option field that no file in the build declares")

// renderer collects one line per element of the files it is given.
type renderer struct {
	types    *dynamicpb.Types
	internal map[protoreflect.FullName]bool
	lines    []string
}

func (r *renderer) file(fd protoreflect.FileDescriptor) error {
	if err := r.messages(fd.Messages()); err != nil {
		return err
	}
	if err := r.enums(fd.Enums()); err != nil {
		return err
	}
	if err := r.fields(fd.Extensions()); err != nil {
		return err
	}
	for i := range fd.Services().Len() {
		sd := fd.Services().Get(i)
		if err := r.add(sd, "S "+string(sd.FullName())); err != nil {
			return err
		}
		for j := range sd.Methods().Len() {
			md := sd.Methods().Get(j)
			line := fmt.Sprintf("R %s %s %s cs=%t ss=%t",
				md.FullName(), md.Input().FullName(), md.Output().FullName(), md.IsStreamingClient(), md.IsStreamingServer())
			if err := r.add(md, line); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *renderer) messages(mds protoreflect.MessageDescriptors) error {
	for i := range mds.Len() {
		md := mds.Get(i)
		// A map entry is rendered as its field's map= attribute.
		if md.IsMapEntry() || r.internal[md.FullName()] {
			continue
		}
		if err := r.add(md, "M "+string(md.FullName())); err != nil {
			return err
		}
		if err := r.fields(md.Fields()); err != nil {
			return err
		}
		// A field line names its oneof. The oneof's own line carries its options,
		// such as (buf.validate.oneof).required. A synthetic oneof is a field's
		// presence, which its field line already renders.
		for j := range md.Oneofs().Len() {
			od := md.Oneofs().Get(j)
			if od.IsSynthetic() {
				continue
			}
			if err := r.add(od, "O "+string(od.FullName())); err != nil {
				return err
			}
		}
		if err := r.messages(md.Messages()); err != nil {
			return err
		}
		if err := r.enums(md.Enums()); err != nil {
			return err
		}
		if err := r.fields(md.Extensions()); err != nil {
			return err
		}
	}
	return nil
}

func (r *renderer) enums(eds protoreflect.EnumDescriptors) error {
	for i := range eds.Len() {
		ed := eds.Get(i)
		if err := r.add(ed, fmt.Sprintf("E %s closed=%t", ed.FullName(), ed.IsClosed())); err != nil {
			return err
		}
		for j := range ed.Values().Len() {
			vd := ed.Values().Get(j)
			// A value's full name is scoped beside its enum, so the line names the
			// enum too: moving a value between two enums changes what it means.
			if err := r.add(vd, fmt.Sprintf("V %s %s %d", ed.FullName(), vd.Name(), vd.Number())); err != nil {
				return err
			}
		}
	}
	return nil
}

// fieldList is a message's fields or a scope's extensions.
type fieldList interface {
	Len() int
	Get(i int) protoreflect.FieldDescriptor
}

func (r *renderer) fields(fds fieldList) error {
	for i := range fds.Len() {
		fd := fds.Get(i)
		def := "-"
		if fd.HasDefault() {
			var b strings.Builder
			if err := writeSingular(&b, fd.Kind(), fd.Default()); err != nil {
				return fmt.Errorf("%s: %w", fd.FullName(), err)
			}
			def = b.String()
		}
		line := fmt.Sprintf("F %s %d %s %s %s %s presence=%t packed=%t utf8=%t oneof=%s default=%s map=%s",
			fd.FullName(), fd.Number(), fd.JSONName(), fd.Kind(), typeName(fd), fd.Cardinality(),
			fd.HasPresence(), fd.IsPacked(), enforceUTF8(fd), oneofName(fd), def, mapOf(fd))
		if fd.IsExtension() {
			line += " extendee=" + string(fd.ContainingMessage().FullName())
		}
		if err := r.add(fd, line); err != nil {
			return err
		}
	}
	return nil
}

// add appends an element's line, followed by its options.
func (r *renderer) add(d protoreflect.Descriptor, line string) error {
	opts, err := r.options(d)
	if err != nil {
		return fmt.Errorf("%s: %w", d.FullName(), err)
	}
	r.lines = append(r.lines, line+" "+opts)
	return nil
}

// options renders d's options as fields read through the build's own files, so
// custom options render alike whatever order the source set them in, and
// whether or not this binary links the Go package that declares them.
func (r *renderer) options(d protoreflect.Descriptor) (string, error) {
	opts := d.Options()
	b, err := proto.Marshal(opts)
	if err != nil {
		return "", err
	}
	read := opts.ProtoReflect().Type().New()
	if err := (proto.UnmarshalOptions{Resolver: r.types}).Unmarshal(b, read.Interface()); err != nil {
		return "", err
	}
	var sb strings.Builder
	if err := writeMessage(&sb, read, true); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// writeMessage renders m's set fields in field-number order as
// {number:value,...}. descriptorOptions marks a google.protobuf.*Options
// message, whose deprecated and features fields are left out: deprecation is
// not a contract change, and the features' effect is rendered field by field.
func writeMessage(b *strings.Builder, m protoreflect.Message, descriptorOptions bool) error {
	if len(m.GetUnknown()) > 0 {
		return errUnresolved
	}
	type set struct {
		fd protoreflect.FieldDescriptor
		v  protoreflect.Value
	}
	var fields []set
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if descriptorOptions && !fd.IsExtension() && (fd.Name() == "deprecated" || fd.Name() == "features") {
			return true
		}
		fields = append(fields, set{fd, v})
		return true
	})
	slices.SortFunc(fields, func(a, b set) int { return cmp.Compare(a.fd.Number(), b.fd.Number()) })
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(int(f.fd.Number())))
		b.WriteByte(':')
		if err := writeValue(b, f.fd, f.v); err != nil {
			return err
		}
	}
	b.WriteByte('}')
	return nil
}

// writeValue renders a field's value: a list in its own order, a map by key.
func writeValue(b *strings.Builder, fd protoreflect.FieldDescriptor, v protoreflect.Value) error {
	if fd.IsList() {
		b.WriteByte('[')
		for i := range v.List().Len() {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeSingular(b, fd.Kind(), v.List().Get(i)); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	}
	if fd.IsMap() {
		var keys []protoreflect.MapKey
		v.Map().Range(func(k protoreflect.MapKey, _ protoreflect.Value) bool {
			keys = append(keys, k)
			return true
		})
		slices.SortFunc(keys, func(a, b protoreflect.MapKey) int {
			return cmp.Compare(scalarString(fd.MapKey().Kind(), a.Value()), scalarString(fd.MapKey().Kind(), b.Value()))
		})
		b.WriteByte('<')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(scalarString(fd.MapKey().Kind(), k.Value()))
			b.WriteByte(':')
			if err := writeSingular(b, fd.MapValue().Kind(), v.Map().Get(k)); err != nil {
				return err
			}
		}
		b.WriteByte('>')
		return nil
	}
	return writeSingular(b, fd.Kind(), v)
}

func writeSingular(b *strings.Builder, k protoreflect.Kind, v protoreflect.Value) error {
	if k == protoreflect.MessageKind || k == protoreflect.GroupKind {
		return writeMessage(b, v.Message(), false)
	}
	b.WriteString(scalarString(k, v))
	return nil
}

// scalarString renders a non-message value: strings quoted, bytes in hex, enums
// by number, floats in their shortest exact form.
func scalarString(k protoreflect.Kind, v protoreflect.Value) string {
	switch k {
	case protoreflect.BoolKind:
		return strconv.FormatBool(v.Bool())
	case protoreflect.EnumKind:
		return strconv.FormatInt(int64(v.Enum()), 10)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return strconv.FormatInt(v.Int(), 10)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(v.Uint(), 10)
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64)
	case protoreflect.StringKind:
		return strconv.Quote(v.String())
	case protoreflect.BytesKind:
		return hex.EncodeToString(v.Bytes())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		// writeSingular renders messages; a message is never a scalar or a map key.
		return "-"
	}
	return "-"
}

func typeName(fd protoreflect.FieldDescriptor) string {
	if md := fd.Message(); md != nil {
		return string(md.FullName())
	}
	if ed := fd.Enum(); ed != nil {
		return string(ed.FullName())
	}
	return "-"
}

func oneofName(fd protoreflect.FieldDescriptor) string {
	if od := fd.ContainingOneof(); od != nil && !od.IsSynthetic() {
		return string(od.Name())
	}
	return "-"
}

func mapOf(fd protoreflect.FieldDescriptor) string {
	if !fd.IsMap() {
		return "-"
	}
	return fmt.Sprintf("%s/%s:%s", fd.MapKey().Kind(), fd.MapValue().Kind(), typeName(fd.MapValue()))
}

// enforceUTF8 reads the field's resolved utf8_validation, which protobuf-go's
// descriptors expose outside the protoreflect interface.
func enforceUTF8(fd protoreflect.FieldDescriptor) bool {
	u, ok := fd.(interface{ EnforceUTF8() bool })
	return ok && u.EnforceUTF8()
}
