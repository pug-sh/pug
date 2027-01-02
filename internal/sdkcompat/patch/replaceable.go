package patch

import (
	"slices"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// Replaceable lists, sorted and without repeats, the strings in a decoded message that a replay
// replaces when Patches.Strings names them: string fields, list items and map values, but no map
// key and nothing inside a well-known type other than Timestamp. It reads a decoded message by
// the rules Proto and JSON apply to the wire.
func Replaceable(m protoreflect.Message) []string {
	var out []string
	var visit func(protoreflect.Message)
	value := func(fd protoreflect.FieldDescriptor, v protoreflect.Value) {
		switch {
		case fd.Kind() == protoreflect.StringKind:
			out = append(out, v.String())
		case fd.Message() != nil && !leaveAlone(fd.Message()):
			visit(v.Message())
		}
	}
	visit = func(m protoreflect.Message) {
		fields := m.Descriptor().Fields()
		for i := range fields.Len() {
			fd := fields.Get(i)
			if !m.Has(fd) {
				continue
			}
			switch v := m.Get(fd); {
			case fd.IsMap():
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					value(fd.MapValue(), mv)
					return true
				})
			case fd.IsList():
				for j := range v.List().Len() {
					value(fd, v.List().Get(j))
				}
			default:
				value(fd, v)
			}
		}
	}
	visit(m)
	slices.Sort(out)
	return slices.Compact(out)
}
