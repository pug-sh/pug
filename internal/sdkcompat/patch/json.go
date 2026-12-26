package patch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// JSON patches one protojson message of type md. It follows the descriptor through the JSON,
// matching fields by JSON name or proto name, and splices new text in only where a value
// changes, so whitespace and every other byte stay as they were. A shifted Timestamp keeps its
// count of fractional digits and its offset.
func JSON(b []byte, md protoreflect.MessageDescriptor, p Patches) ([]byte, error) {
	j := &jsonPatcher{src: b, dec: json.NewDecoder(bytes.NewReader(b)), p: p}
	j.dec.UseNumber()
	if err := j.message(md); err != nil {
		return nil, err
	}
	if _, err := j.dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: data after the message", md.FullName())
	}
	var out []byte
	last := 0
	for _, e := range j.edits {
		out = append(out, b[last:e.start]...)
		out = append(out, e.text...)
		last = e.end
	}
	return append(out, b[last:]...), nil
}

type jsonEdit struct {
	start, end int
	text       []byte
}

type jsonPatcher struct {
	src   []byte
	dec   *json.Decoder
	p     Patches
	edits []jsonEdit // in document order
}

// next reads one token and the span of its bytes in src.
func (j *jsonPatcher) next() (tok json.Token, start, end int, err error) {
	start = int(j.dec.InputOffset()) // where the previous token ended
	if tok, err = j.dec.Token(); err != nil {
		return nil, 0, 0, err
	}
	end = int(j.dec.InputOffset())
	for start < end && strings.IndexByte(" \t\r\n:,", j.src[start]) >= 0 {
		start++
	}
	return tok, start, end, nil
}

func (j *jsonPatcher) message(md protoreflect.MessageDescriptor) error {
	tok, _, _, err := j.next()
	if err != nil {
		return err
	}
	if tok == nil {
		return nil
	}
	if tok != json.Delim('{') {
		return fmt.Errorf("%s: want an object, got %v", md.FullName(), tok)
	}
	for j.dec.More() {
		tok, _, _, err := j.next()
		if err != nil {
			return err
		}
		key, _ := tok.(string)
		fd := md.Fields().ByJSONName(key)
		if fd == nil {
			fd = md.Fields().ByName(protoreflect.Name(key))
		}
		if fd == nil {
			err = j.skip()
		} else {
			err = j.field(fd)
		}
		if err != nil {
			return err
		}
	}
	_, _, _, err = j.next() // '}'
	return err
}

func (j *jsonPatcher) field(fd protoreflect.FieldDescriptor) error {
	if !fd.IsMap() && !fd.IsList() {
		return j.singular(fd)
	}
	tok, _, _, err := j.next()
	if err != nil || tok == nil {
		return err
	}
	if tok != json.Delim('{') && tok != json.Delim('[') {
		return fmt.Errorf("%s: want an object or a list, got %v", fd.FullName(), tok)
	}
	for j.dec.More() {
		if fd.IsMap() {
			if _, _, _, err := j.next(); err != nil { // the key
				return err
			}
			err = j.singular(fd.MapValue())
		} else {
			err = j.singular(fd)
		}
		if err != nil {
			return err
		}
	}
	_, _, _, err = j.next() // '}' or ']'
	return err
}

func (j *jsonPatcher) singular(fd protoreflect.FieldDescriptor) error {
	if md := fd.Message(); md != nil {
		switch {
		case md.FullName() == timestampName:
			return j.timestamp()
		case leaveAlone(md):
			return j.skip()
		default:
			return j.message(md)
		}
	}
	if fd.Kind() != protoreflect.StringKind {
		return j.skip()
	}
	tok, start, end, err := j.next()
	if err != nil {
		return err
	}
	if s, ok := tok.(string); ok {
		if repl, ok := j.p.Strings[s]; ok {
			text, err := json.Marshal(repl)
			if err != nil {
				return err
			}
			j.edits = append(j.edits, jsonEdit{start, end, text})
		}
	}
	return j.skipAfter(tok)
}

func (j *jsonPatcher) timestamp() error {
	tok, start, end, err := j.next()
	if err != nil {
		return err
	}
	s, ok := tok.(string)
	if !ok || j.p.Shift == 0 {
		return j.skipAfter(tok)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("timestamp %q: %w", s, err)
	}
	layout := "2006-01-02T15:04:05"
	if i := strings.IndexByte(s, '.'); i >= 0 {
		digits := 0
		for i+1+digits < len(s) && s[i+1+digits] >= '0' && s[i+1+digits] <= '9' {
			digits++
		}
		layout += "." + strings.Repeat("0", digits)
	}
	text, err := json.Marshal(t.Add(j.p.Shift).Format(layout + "Z07:00"))
	if err != nil {
		return err
	}
	j.edits = append(j.edits, jsonEdit{start, end, text})
	return nil
}

// skip reads past one whole value.
func (j *jsonPatcher) skip() error {
	tok, _, _, err := j.next()
	if err != nil {
		return err
	}
	return j.skipAfter(tok)
}

// skipAfter reads past the rest of the value tok began: nothing for a scalar, up to the
// matching close for an object or a list.
func (j *jsonPatcher) skipAfter(tok json.Token) error {
	depth := 0
	for {
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
		var err error
		if tok, _, _, err = j.next(); err != nil {
			return err
		}
	}
}
