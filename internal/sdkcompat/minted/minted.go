// Package minted finds the values a captured server minted that the SDK later sent back, such as
// a profile id read from one answer and asked for in the next request, and finds the same value
// in a new server's answer, so a replay sends what the new server minted instead.
package minted

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
	"github.com/pug-sh/pug/internal/sdkcompat/patch"
	"github.com/pug-sh/pug/internal/sdkcompat/protoset"
)

// Step is one step from an answer down to a value: a field, then which of its values.
type Step struct {
	Field protoreflect.FieldNumber
	// Index is the item a list step takes, and -1 when the field isn't repeated. At the root of a
	// streaming answer every field counts as repeated: its values across the frames are one list.
	Index int
	Key   string // the key a map step takes, "" otherwise
	// Anchor names a list item by strings a new server's answer carries unchanged: an
	// item-relative field path, such as external_id or properties.fields["email"].string_value,
	// to its value. It is empty when no such string tells the item from those before it; the step
	// then takes the item at Index.
	Anchor map[string]string
}

// Value is a string a captured server minted, which a later request carried.
type Value struct {
	Exchange int    // the exchange whose answer carried it first
	Path     []Step // where in that answer
	Captured string // what the captured server minted
	// PageToken marks a list's continuation token. A new server holding fewer items may answer
	// none, being on its last page: the later request then asks for the first page again.
	PageToken bool
}

// Find returns, in the order they were minted, the strings a success answer carried as a value
// before any request had sent them, as a value or a map key, that a later request then carried
// where a replay replaces strings (patch.Replaceable). An exchange whose procedure the registry
// doesn't know is skipped: nothing in it can be read or replaced.
func Find(c *capture.Capture, r *protoset.Registry) ([]Value, error) {
	f := finder{runID: c.RunID, firstSent: map[string]int{}, minted: map[string]*found{}, kept: map[string]bool{}}
	for i, ex := range c.Exchanges {
		m, err := r.Method(ex.Request.Path)
		if err != nil {
			continue
		}
		requests, err := r.Request(m, ex.Request)
		if err != nil {
			return nil, fmt.Errorf("exchange %d: request: %w", i, err)
		}
		for _, req := range requests {
			for _, s := range patch.Replaceable(req) {
				if f.minted[s] != nil {
					f.kept[s] = true
				}
			}
			eachString(req, func(s string) {
				if _, ok := f.firstSent[s]; !ok {
					f.firstSent[s] = i
				}
			})
		}
		answer, err := r.Response(m, ex.Response)
		if err != nil {
			return nil, fmt.Errorf("exchange %d: answer: %w", i, err)
		}
		visit(messages(answer), m.IsStreamingServer(), nil, func(trail []node, s string) {
			if _, sent := f.firstSent[s]; sent || f.minted[s] != nil {
				return
			}
			f.minted[s] = &found{exchange: i, trail: slices.Clone(trail)}
			f.order = append(f.order, s)
		})
	}
	var values []Value
	for _, s := range f.order {
		if f.kept[s] {
			values = append(values, f.value(s))
		}
	}
	return values, nil
}

type finder struct {
	runID     string
	firstSent map[string]int    // each string a request carried, to the first exchange that sent it
	minted    map[string]*found // each string an answer carried before any request sent it
	order     []string          // the minted strings, in the order found
	kept      map[string]bool   // the minted strings a later request carried
}

// found is where a minted string first appeared.
type found struct {
	exchange int
	trail    []node
}

// value builds minted string s's Value, anchoring each list item on its path.
func (f *finder) value(s string) Value {
	at := f.minted[s]
	v := Value{Exchange: at.exchange, Captured: s, Path: make([]Step, len(at.trail))}
	if n := len(at.trail); n > 0 {
		v.PageToken = strings.HasSuffix(string(at.trail[n-1].fd.Name()), "page_token")
	}
	for i, n := range at.trail {
		v.Path[i] = n.step
		if n.items == nil || n.fd.Message() == nil {
			continue
		}
		anchor := f.anchor(n.items[n.step.Index].Message(), at.exchange)
		// An anchor that an earlier item matches too would pick that item instead.
		if len(anchor) > 0 && firstMatch(n.items, anchor) == n.step.Index {
			v.Path[i].Anchor = anchor
		}
	}
	return v
}

// anchor collects the strings of a list item, from the answer of the given exchange, that a new
// server's answer carries unchanged: those with the run ID in them, and those a request had sent
// by then that no server minted, which a replay sends again as they were. A kept value is never
// one: the new server mints its own.
func (f *finder) anchor(item protoreflect.Message, exchange int) map[string]string {
	var a map[string]string
	visit([]protoreflect.Message{item}, false, nil, func(trail []node, s string) {
		first, sent := f.firstSent[s]
		run := f.runID != "" && strings.Contains(s, f.runID) && !f.kept[s]
		if run || (sent && first <= exchange && f.minted[s] == nil) {
			if a == nil {
				a = map[string]string{}
			}
			a[render(trail)] = s
		}
	})
	return a
}

// Resolve finds v in a new server's answer to the same request. It follows v's path: a list step
// takes the first item that carries every anchor entry, or without an anchor the item at its
// index, and a streaming answer's frames count as one message whose fields hold every frame's
// values. It reports false when the answer holds no string there, but for a page token, which
// resolves to "", the first page.
func Resolve(v Value, answer []*dynamicpb.Message) (string, bool) {
	if s, ok := resolve(v, answer); ok || !v.PageToken {
		return s, ok
	}
	return "", true
}

func resolve(v Value, answer []*dynamicpb.Message) (string, bool) {
	msgs := messages(answer)
	var fd protoreflect.FieldDescriptor
	var cur protoreflect.Value
	for i, s := range v.Path {
		if i > 0 {
			if fd.Message() == nil {
				return "", false
			}
			msgs = []protoreflect.Message{cur.Message()}
		}
		if len(msgs) == 0 {
			return "", false
		}
		if fd = msgs[0].Descriptor().Fields().ByNumber(s.Field); fd == nil {
			return "", false
		}
		var ok bool
		switch {
		case fd.IsMap():
			cur, ok = mapValue(fd, msgs, s.Key)
			fd = fd.MapValue()
		case s.Index < 0:
			items := values(fd, msgs)
			if ok = !fd.IsList() && len(items) > 0; ok {
				cur = items[0]
			}
		default:
			cur, ok = pick(fd, values(fd, msgs), s)
		}
		if !ok {
			return "", false
		}
	}
	if fd == nil || fd.Kind() != protoreflect.StringKind {
		return "", false
	}
	return cur.String(), cur.String() != ""
}

// pick takes a list step's item: the first that carries every anchor entry, or without an anchor
// the one at the step's index.
func pick(fd protoreflect.FieldDescriptor, items []protoreflect.Value, s Step) (protoreflect.Value, bool) {
	if len(s.Anchor) == 0 {
		if s.Index >= len(items) {
			return protoreflect.Value{}, false
		}
		return items[s.Index], true
	}
	if fd.Message() == nil {
		return protoreflect.Value{}, false
	}
	if i := firstMatch(items, s.Anchor); i >= 0 {
		return items[i], true
	}
	return protoreflect.Value{}, false
}

// firstMatch is the index of the first item that carries every anchor entry, or -1.
func firstMatch(items []protoreflect.Value, anchor map[string]string) int {
	for i, item := range items {
		strs := map[string]string{}
		visit([]protoreflect.Message{item.Message()}, false, nil, func(trail []node, s string) {
			strs[render(trail)] = s
		})
		if matches(strs, anchor) {
			return i
		}
	}
	return -1
}

func matches(strs, anchor map[string]string) bool {
	for path, want := range anchor {
		if got, ok := strs[path]; !ok || got != want {
			return false
		}
	}
	return true
}

// node is one step of a walk down to a string.
type node struct {
	fd    protoreflect.FieldDescriptor
	step  Step
	items []protoreflect.Value // a list step's whole list, nil otherwise
}

// render names an item-relative path as an anchor does: field names joined by dots, a list
// index or a quoted map key in brackets, as in properties.fields["email"].string_value.
func render(trail []node) string {
	var b strings.Builder
	for i, n := range trail {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(string(n.fd.Name()))
		switch {
		case n.fd.IsMap():
			b.WriteString("[" + strconv.Quote(n.step.Key) + "]")
		case n.step.Index >= 0:
			b.WriteString("[" + strconv.Itoa(n.step.Index) + "]")
		}
	}
	return b.String()
}

// visit calls f with each non-empty string the messages hold as a value, and the trail down to
// it, fields in number order and map keys sorted. The messages are one message, or with asList
// the frames of a streaming answer, whose fields' values then count as one list each.
func visit(msgs []protoreflect.Message, asList bool, trail []node, f func([]node, string)) {
	if len(msgs) == 0 {
		return
	}
	fields := msgs[0].Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if fd.IsMap() {
			for _, k := range mapKeys(fd, msgs) {
				v, _ := mapValue(fd, msgs, k)
				visitValue(fd.MapValue(), v, append(trail, node{fd: fd, step: Step{Field: fd.Number(), Index: -1, Key: k}}), f)
			}
			continue
		}
		items := values(fd, msgs)
		if fd.IsList() || asList {
			for j, item := range items {
				visitValue(fd, item, append(trail, node{fd: fd, step: Step{Field: fd.Number(), Index: j}, items: items}), f)
			}
		} else if len(items) > 0 {
			visitValue(fd, items[0], append(trail, node{fd: fd, step: Step{Field: fd.Number(), Index: -1}}), f)
		}
	}
}

func visitValue(fd protoreflect.FieldDescriptor, v protoreflect.Value, trail []node, f func([]node, string)) {
	switch {
	case fd.Kind() == protoreflect.StringKind:
		if s := v.String(); s != "" {
			f(trail, s)
		}
	case fd.Message() != nil:
		visit([]protoreflect.Message{v.Message()}, false, trail, f)
	}
}

// values is field fd's values across msgs: a repeated field's items, or a singular field's value
// in each message that sets it.
func values(fd protoreflect.FieldDescriptor, msgs []protoreflect.Message) []protoreflect.Value {
	var out []protoreflect.Value
	for _, m := range msgs {
		switch {
		case !m.Has(fd):
		case fd.IsList():
			l := m.Get(fd).List()
			for j := range l.Len() {
				out = append(out, l.Get(j))
			}
		default:
			out = append(out, m.Get(fd))
		}
	}
	return out
}

// mapKeys is map field fd's keys across msgs, sorted, each once.
func mapKeys(fd protoreflect.FieldDescriptor, msgs []protoreflect.Message) []string {
	var keys []string
	for _, m := range msgs {
		if m.Has(fd) {
			m.Get(fd).Map().Range(func(k protoreflect.MapKey, _ protoreflect.Value) bool {
				keys = append(keys, k.String())
				return true
			})
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// mapValue is the value under key in map field fd, from the first of msgs that holds one.
func mapValue(fd protoreflect.FieldDescriptor, msgs []protoreflect.Message, key string) (protoreflect.Value, bool) {
	for _, m := range msgs {
		if !m.Has(fd) {
			continue
		}
		var v protoreflect.Value
		ok := false
		m.Get(fd).Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
			if k.String() == key {
				v, ok = mv, true
			}
			return !ok
		})
		if ok {
			return v, true
		}
	}
	return protoreflect.Value{}, false
}

// eachString calls f with each non-empty string m holds at any depth, as a value or a map key.
func eachString(m protoreflect.Message, f func(string)) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				if fd.MapKey().Kind() == protoreflect.StringKind && k.String() != "" {
					f(k.String())
				}
				eachValue(fd.MapValue(), mv, f)
				return true
			})
		case fd.IsList():
			for i := range v.List().Len() {
				eachValue(fd, v.List().Get(i), f)
			}
		default:
			eachValue(fd, v, f)
		}
		return true
	})
}

func eachValue(fd protoreflect.FieldDescriptor, v protoreflect.Value, f func(string)) {
	switch {
	case fd.Kind() == protoreflect.StringKind:
		if v.String() != "" {
			f(v.String())
		}
	case fd.Message() != nil:
		eachString(v.Message(), f)
	}
}

func messages(answer []*dynamicpb.Message) []protoreflect.Message {
	msgs := make([]protoreflect.Message, len(answer))
	for i, m := range answer {
		msgs[i] = m
	}
	return msgs
}
