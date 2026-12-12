package compare

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// invalidReason is the drop reason whose items an answer lists one by one.
const invalidReason = "invalid_event"

// writes compares two answers to a batch write, BatchCreate's events or BatchIdentify's
// identifies. An item hosted accepted must stay accepted; one it refused may be accepted now,
// or else keeps its reason. Only an invalid item is named by its index, so the other reasons
// are compared as counts, which may only fall. The invalid count may rise only by the items newly
// named invalid, each already a problem of its own.
func writes(hosted, got protoreflect.Message, noun, invalidField string) []string {
	var problems []string
	hostedInvalid, gotInvalid := invalid(hosted, invalidField), invalid(got, invalidField)
	var newlyInvalid uint64
	for _, i := range slices.Sorted(maps.Keys(gotInvalid)) {
		if _, ok := hostedInvalid[i]; !ok {
			newlyInvalid++
			p := fmt.Sprintf("hosted answered %s %d as valid; the candidate answered it invalid", noun, i)
			if v := gotInvalid[i]; len(v) > 0 {
				p += ": " + strings.Join(v, "; ")
			}
			problems = append(problems, p)
		}
	}
	hostedDropped, gotDropped := counts(hosted, "dropped_by_reason"), counts(got, "dropped_by_reason")
	for _, reason := range slices.Sorted(maps.Keys(gotDropped)) {
		allowed := hostedDropped[reason]
		if reason == invalidReason {
			allowed += newlyInvalid
		}
		if gotDropped[reason] > allowed {
			problems = append(problems, fmt.Sprintf("hosted answered %d dropped as %s; the candidate answered %d",
				hostedDropped[reason], reason, gotDropped[reason]))
		}
	}
	if h, g := count(hosted, "accepted"), count(got, "accepted"); g < h {
		problems = append(problems, fmt.Sprintf("hosted answered %d accepted; the candidate answered %d", h, g))
	}
	return problems
}

// field finds a set field by name, so an answer decoded with an older capture's protos, which
// may lack it, reads as not having it.
func field(m protoreflect.Message, name string) (protoreflect.FieldDescriptor, bool) {
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	return fd, fd != nil && m.Has(fd)
}

func unsigned(fd protoreflect.FieldDescriptor) bool {
	k := fd.Kind()
	return k == protoreflect.Uint32Kind || k == protoreflect.Uint64Kind || k == protoreflect.Fixed32Kind || k == protoreflect.Fixed64Kind
}

// count reads an unsigned count, such as accepted.
func count(m protoreflect.Message, name string) uint64 {
	fd, ok := field(m, name)
	if !ok || fd.IsList() || fd.IsMap() || !unsigned(fd) {
		return 0
	}
	return m.Get(fd).Uint()
}

// counts reads a map of unsigned counts, such as dropped_by_reason.
func counts(m protoreflect.Message, name string) map[string]uint64 {
	out := map[string]uint64{}
	fd, ok := field(m, name)
	if !ok || !fd.IsMap() || !unsigned(fd.MapValue()) {
		return out
	}
	m.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		out[k.String()] = v.Uint()
		return true
	})
	return out
}

// invalid reads a list of invalid items, each an index and the rules it broke.
func invalid(m protoreflect.Message, name string) map[uint64][]string {
	out := map[uint64][]string{}
	fd, ok := field(m, name)
	if !ok || !fd.IsList() || fd.Message() == nil {
		return out
	}
	l := m.Get(fd).List()
	for i := range l.Len() {
		item := l.Get(i).Message()
		index := count(item, "index")
		var violations []string
		if vfd, ok := field(item, "violations"); ok && vfd.IsList() && vfd.Kind() == protoreflect.StringKind {
			vs := item.Get(vfd).List()
			for j := range vs.Len() {
				violations = append(violations, vs.Get(j).String())
			}
		}
		out[index] = violations
	}
	return out
}
