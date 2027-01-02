// Package patch changes a captured request just enough to replay it against a new server:
// every Timestamp moves forward by the time since the capture, and each value the captured
// server minted becomes the one the new server minted. Every other byte stays as the SDK sent
// it, so the replay still tests the SDK's own encoding.
package patch

import (
	"fmt"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const timestampName protoreflect.FullName = "google.protobuf.Timestamp"

// leaveAlone reports whether a replay sends every value of a message of type md as the SDK sent
// it: every well-known type but Timestamp. A Struct, Value or ListValue is the app's own data,
// not a field pug minted.
func leaveAlone(md protoreflect.MessageDescriptor) bool {
	return md.ParentFile().Package() == "google.protobuf" && md.FullName() != timestampName
}

// isMapKey reports whether fd is the key of a map entry: a name the app chose, never replaced.
func isMapKey(fd protoreflect.FieldDescriptor) bool {
	return fd.ContainingMessage().IsMapEntry() && fd.Number() == 1
}

// Proto patches one binary message of type md. A field the descriptor doesn't know, or whose
// wire type doesn't match, keeps its bytes; so does every field that needs no change, and a
// changed field keeps its tag bytes, so only a changed value and the lengths around it differ.
func Proto(b []byte, md protoreflect.MessageDescriptor, p Patches) ([]byte, error) {
	out, _, err := walk(b, md, p)
	return out, err
}

func walk(b []byte, md protoreflect.MessageDescriptor, p Patches) ([]byte, bool, error) {
	if md.FullName() == timestampName {
		return shiftTimestamp(b, p.Shift)
	}
	out := make([]byte, 0, len(b))
	changed := false
	for len(b) > 0 {
		num, typ, tagLen, field, rest, err := consumeField(b)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", md.FullName(), err)
		}
		b = rest
		fd := md.Fields().ByNumber(num)
		if fd == nil || typ != protowire.BytesType {
			out = append(out, field...)
			continue
		}
		val, _ := protowire.ConsumeBytes(field[tagLen:]) // consumeField checked its length
		var repl []byte
		replace := false
		switch {
		case fd.Kind() == protoreflect.MessageKind && !leaveAlone(fd.Message()):
			sub, subChanged, err := walk(val, fd.Message(), p)
			if err != nil {
				return nil, false, fmt.Errorf("%s: %w", fd.Name(), err)
			}
			repl, replace = sub, subChanged
		case fd.Kind() == protoreflect.StringKind && !isMapKey(fd):
			if s, ok := p.Strings[string(val)]; ok {
				repl, replace = []byte(s), true
			}
		}
		if !replace {
			out = append(out, field...)
			continue
		}
		out = append(out, field[:tagLen]...)
		out = protowire.AppendBytes(out, repl)
		changed = true
	}
	return out, changed, nil
}

// shiftTimestamp adds the shift's whole seconds to a Timestamp's seconds, field 1. A Timestamp
// without field 1 has zero seconds, which protobuf omits, so it gains a field 1 of the shift.
func shiftTimestamp(b []byte, shift time.Duration) ([]byte, bool, error) {
	secs := int64(shift / time.Second)
	if secs == 0 {
		return b, false, nil
	}
	out := make([]byte, 0, len(b)+4)
	changed := false
	for len(b) > 0 {
		num, typ, tagLen, field, rest, err := consumeField(b)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", timestampName, err)
		}
		b = rest
		if num != 1 || typ != protowire.VarintType {
			out = append(out, field...)
			continue
		}
		v, _ := protowire.ConsumeVarint(field[tagLen:]) // consumeField checked it
		out = append(out, field[:tagLen]...)
		out = protowire.AppendVarint(out, uint64(int64(v)+secs))
		changed = true
	}
	if !changed {
		out = append(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), uint64(secs)), out...)
	}
	return out, true, nil
}

// consumeField splits the first field off b: its number and wire type, the length of its tag,
// the whole field's bytes, and what follows it.
func consumeField(b []byte) (num protowire.Number, typ protowire.Type, tagLen int, field, rest []byte, err error) {
	num, typ, tagLen = protowire.ConsumeTag(b)
	if tagLen < 0 {
		return 0, 0, 0, nil, nil, protowire.ParseError(tagLen)
	}
	valLen := protowire.ConsumeFieldValue(num, typ, b[tagLen:])
	if valLen < 0 {
		return 0, 0, 0, nil, nil, fmt.Errorf("field %d: %w", num, protowire.ParseError(valLen))
	}
	return num, typ, tagLen, b[:tagLen+valLen], b[tagLen+valLen:], nil
}
