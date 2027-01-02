package compare

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const structName protoreflect.FullName = "google.protobuf.Struct"

// reads compares two answers to a read, both decoded with the capture's protos, so a field the
// server added since is ignored. Only this run's data counts, since the project hosted answered
// from keeps every run's: each list item that carries the run ID must come back with the
// values the run wrote, and so must each message outside a list that carries it. What the
// server derives, such as IDs, times and geo, is ignored.
func reads(hosted, got protoreflect.Message, run Run) []string {
	c := checker{run: run}
	c.pair(hosted, got, "")
	return c.problems
}

type checker struct {
	run      Run
	problems []string
}

func (c *checker) problemf(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// pair compares a message hosted answered with the candidate's in its place: the strings the
// run wrote must be equal, Struct entries under the keys it sent must keep kind and value, and
// the run items of each list must come back.
func (c *checker) pair(h, g protoreflect.Message, path string) {
	if h.Descriptor().FullName() == structName {
		c.structs(h, g, path)
		return
	}
	fields := h.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if !h.Has(fd) {
			continue
		}
		p := join(path, string(fd.Name()))
		v := h.Get(fd)
		switch {
		case fd.IsMap():
			c.maps(fd, v.Map(), g.Get(fd).Map(), p)
		case fd.IsList() && fd.Message() != nil:
			c.items(v.List(), g.Get(fd).List(), p)
		case fd.IsList():
			c.scalars(fd, v.List(), g.Get(fd).List(), p)
		case fd.Message() != nil:
			var gm protoreflect.Message
			if g.Has(fd) {
				gm = g.Get(fd).Message()
			}
			c.message(v.Message(), gm, p)
		case fd.Kind() == protoreflect.StringKind:
			c.str(v.String(), g.Get(fd).String(), g.Has(fd), p)
		}
	}
}

// str compares a string outside a Struct: one the run wrote must come back equal.
func (c *checker) str(h, g string, has bool, path string) {
	if !c.written(leaf{value: h}) || (has && g == c.run.swapped(h)) {
		return
	}
	if !has {
		c.problemf("hosted answered %s %q; the candidate answered none", path, h)
		return
	}
	c.problemf("hosted answered %s %q; the candidate answered %q", path, h, g)
}

// message compares a singular message, g being nil when the candidate's answer lacks it. A
// Struct is compared by its entries; any other message only when it carries the run ID, since
// another run's data, or what the server derives, needn't match.
func (c *checker) message(h, g protoreflect.Message, path string) {
	if h.Descriptor().FullName() == structName {
		c.structs(h, g, path)
		return
	}
	if !c.carries(h) {
		return
	}
	if g == nil {
		c.problemf("hosted answered %s with %s; the candidate answered none", path, describe(c.key(h)))
		return
	}
	c.pair(h, g, path)
}

func (c *checker) maps(fd protoreflect.FieldDescriptor, hm, gm protoreflect.Map, path string) {
	vd := fd.MapValue()
	for _, k := range sortedKeys(hm) {
		p := path + bracket(k.String())
		has := gm.Has(k)
		switch {
		case vd.Message() != nil:
			var g protoreflect.Message
			if has {
				g = gm.Get(k).Message()
			}
			c.message(hm.Get(k).Message(), g, p)
		case vd.Kind() == protoreflect.StringKind:
			var g string
			if has {
				g = gm.Get(k).String()
			}
			c.str(hm.Get(k).String(), g, has, p)
		}
	}
}

// items finds each run item of a list hosted answered among the candidate's items in the same
// place: the first not yet taken that holds every value the run wrote in the item, where it
// was, a Struct's string as value compares it. An item that doesn't carry the run ID is another
// run's, which hosted's project keeps.
func (c *checker) items(hl, gl protoreflect.List, path string) {
	taken := make([]bool, gl.Len())
	strs := make([]map[string]string, gl.Len())
	for i := range hl.Len() {
		item := hl.Get(i).Message()
		if !c.carries(item) {
			continue
		}
		want := c.key(item)
		found := -1
		for j := range gl.Len() {
			if taken[j] {
				continue
			}
			if strs[j] == nil {
				strs[j] = leaves(gl.Get(j).Message())
			}
			if holds(strs[j], want, c.run) {
				found = j
				break
			}
		}
		p := fmt.Sprintf("%s[%d]", path, i)
		if found < 0 {
			c.problemf("hosted answered %s with %s; the candidate answered no item of %s with those values", p, describe(want), path)
			continue
		}
		taken[found] = true
		c.pair(item, gl.Get(found).Message(), p)
	}
}

// scalars compares a list of strings: each the run wrote must come back, as often.
func (c *checker) scalars(fd protoreflect.FieldDescriptor, hl, gl protoreflect.List, path string) {
	if fd.Kind() != protoreflect.StringKind {
		return
	}
	left := map[string]int{}
	for i := range gl.Len() {
		left[gl.Get(i).String()]++
	}
	for i := range hl.Len() {
		h := hl.Get(i).String()
		s := c.run.swapped(h)
		switch {
		case !c.written(leaf{value: h}):
		case left[s] > 0:
			left[s]--
		default:
			c.problemf("hosted answered %s[%d] %q; the candidate answered no such item", path, i, h)
		}
	}
}

// structs compares a Struct's entries under the properties the run sent in that field; the
// other entries are the server's. g is nil when the candidate's answer lacks the Struct.
func (c *checker) structs(h, g protoreflect.Message, path string) {
	hf, gf := structFields(h), structFields(g)
	field := fieldOf(path)
	for _, k := range slices.Sorted(maps.Keys(hf)) {
		if p := (Prop{field, k}); c.run.PropertyKeys[p] {
			gv, ok := gf[k]
			c.value(path+bracket(k), p, hf[k], gv, ok)
		}
	}
}

// fieldOf is the field a path ends in: the Struct field of a path to a Struct.
func fieldOf(path string) string {
	f := path[strings.LastIndexByte(path, '.')+1:]
	if i := strings.IndexByte(f, '['); i >= 0 {
		f = f[:i]
	}
	return f
}

// value compares a google.protobuf.Value: it must come back with its kind and value, and a
// timestamp moved by the replay's shift.
func (c *checker) value(path string, p Prop, h, g protoreflect.Message, ok bool) {
	if !ok {
		c.problemf("hosted answered %s %s; the candidate answered none", path, jsonOf(h))
		return
	}
	hk, hv := kindOf(h)
	gk, gv := kindOf(g)
	differ := hk != gk
	if !differ {
		switch hk {
		case "number_value":
			differ = hv.Float() != gv.Float()
		case "bool_value":
			differ = hv.Bool() != gv.Bool()
		case "string_value":
			differ = !c.run.sameString(p, c.run.swappedIn(p, hv.String()), gv.String())
		case "struct_value":
			hs, gs := structFields(hv.Message()), structFields(gv.Message())
			for _, k := range slices.Sorted(maps.Keys(hs)) {
				gk, ok := gs[k]
				c.value(path+bracket(k), p, hs[k], gk, ok)
			}
			return
		case "list_value":
			hl, gl := listValues(hv.Message()), listValues(gv.Message())
			if differ = len(hl) != len(gl); !differ {
				for i := range hl {
					c.value(path+"["+strconv.Itoa(i)+"]", p, hl[i], gl[i], true)
				}
				return
			}
		}
	}
	if differ {
		c.problemf("hosted answered %s %s; the candidate answered %s", path, jsonOf(h), jsonOf(g))
	}
}

// sameString reports whether a Struct's string came back as hosted answered it or, for a
// timestamp the replay moved, moved by its shift, to the millisecond: the read API answers a
// Timestamp property as an RFC 3339 string. A string sent under property p is sent again
// unmoved, and must come back equal, unless the run also sent a Timestamp at that instant under p.
func (r Run) sameString(p Prop, h, g string) bool {
	if h == g {
		return true
	}
	ht, err := time.Parse(time.RFC3339Nano, h)
	if err != nil || !r.Shifted[p][ht.UnixMilli()] {
		return false
	}
	gt, err := time.Parse(time.RFC3339Nano, g)
	if err != nil {
		return false
	}
	return gt.Truncate(time.Millisecond).Equal(ht.Add(r.Shift).Truncate(time.Millisecond))
}

// leaf is a string in a message, with its path from the message: field names joined by dots,
// and a list index or a quoted map or Struct key in brackets.
type leaf struct {
	path, value string
	inStruct    bool
	prop        Prop // the property a string inside a Struct sits under: its field and top key
}

// written reports whether a string is one the run wrote: one with the run ID in it, or one a
// request sent. Inside a Struct only an entry under a key the run sent counts; the others are
// the server's, such as $browser.
func (c *checker) written(l leaf) bool {
	if l.value == "" || (l.inStruct && !c.run.PropertyKeys[l.prop]) {
		return false
	}
	s := c.run.swappedIn(l.prop, l.value)
	return c.hasRunID(s) || c.run.Sent[s]
}

func (c *checker) hasRunID(s string) bool {
	return c.run.ID != "" && strings.Contains(s, c.run.ID)
}

// carries reports whether m holds the run ID in any string, Struct values included.
func (c *checker) carries(m protoreflect.Message) bool {
	found := false
	walk(m, "", func(l leaf) { found = found || c.hasRunID(l.value) })
	return found
}

// key is what names a run item: every string the run wrote in it, by path. An item whose only
// strings with the run ID are the server's is named by those instead.
func (c *checker) key(m protoreflect.Message) map[string]leaf {
	key, run := map[string]leaf{}, map[string]leaf{}
	walk(m, "", func(l leaf) {
		if c.written(l) {
			key[l.path] = l
		}
		if c.hasRunID(l.value) {
			run[l.path] = l
		}
	})
	if len(key) == 0 {
		return run
	}
	return key
}

func leaves(m protoreflect.Message) map[string]string {
	out := map[string]string{}
	walk(m, "", func(l leaf) { out[l.path] = l.value })
	return out
}

// holds reports whether an item's strings hold every string of want where want has it: equal,
// or inside a Struct the same by sameString, so that a timestamp the replay moved still names
// the item it is in.
func holds(have map[string]string, want map[string]leaf, run Run) bool {
	for p, l := range want {
		got, ok := have[p]
		v := run.swappedIn(l.prop, l.value)
		if !ok || got != v && (!l.inStruct || !run.sameString(l.prop, v, got)) {
			return false
		}
	}
	return true
}

// describe lists a run item's key, sorted by path, at most eight entries.
func describe(key map[string]leaf) string {
	const most = 8
	paths := slices.Sorted(maps.Keys(key))
	var parts []string
	for _, p := range paths[:min(len(paths), most)] {
		parts = append(parts, fmt.Sprintf("%s=%q", p, key[p].value))
	}
	if len(paths) > most {
		parts = append(parts, fmt.Sprintf("and %d more", len(paths)-most))
	}
	return strings.Join(parts, ", ")
}

// walk calls f with each non-empty string in m, fields in number order and keys sorted.
func walk(m protoreflect.Message, path string, f func(leaf)) {
	if m.Descriptor().FullName() == structName {
		walkStruct(m, path, Prop{Field: fieldOf(path)}, false, f)
		return
	}
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if !m.Has(fd) {
			continue
		}
		p := join(path, string(fd.Name()))
		v := m.Get(fd)
		switch {
		case fd.IsMap():
			for _, k := range sortedKeys(v.Map()) {
				walkField(fd.MapValue(), v.Map().Get(k), p+bracket(k.String()), f)
			}
		case fd.IsList():
			for j := range v.List().Len() {
				walkField(fd, v.List().Get(j), p+"["+strconv.Itoa(j)+"]", f)
			}
		default:
			walkField(fd, v, p, f)
		}
	}
}

func walkField(fd protoreflect.FieldDescriptor, v protoreflect.Value, path string, f func(leaf)) {
	switch {
	case fd.Kind() == protoreflect.StringKind:
		if s := v.String(); s != "" {
			f(leaf{path: path, value: s})
		}
	case fd.Message() != nil:
		walk(v.Message(), path, f)
	}
}

// walkStruct walks a Struct's entries; at the top, each entry's key is the prop its strings
// sit under.
func walkStruct(s protoreflect.Message, path string, prop Prop, nested bool, f func(leaf)) {
	fields := structFields(s)
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		p := prop
		if !nested {
			p.Key = k
		}
		walkValue(fields[k], path+bracket(k), p, f)
	}
}

func walkValue(v protoreflect.Message, path string, prop Prop, f func(leaf)) {
	kind, val := kindOf(v)
	switch kind {
	case "string_value":
		if s := val.String(); s != "" {
			f(leaf{path: path, value: s, inStruct: true, prop: prop})
		}
	case "struct_value":
		walkStruct(val.Message(), path, prop, true, f)
	case "list_value":
		for i, item := range listValues(val.Message()) {
			walkValue(item, path+"["+strconv.Itoa(i)+"]", prop, f)
		}
	}
}

// structFields reads a Struct's entries; a nil Struct has none.
func structFields(s protoreflect.Message) map[string]protoreflect.Message {
	out := map[string]protoreflect.Message{}
	if s == nil {
		return out
	}
	fd := s.Descriptor().Fields().ByName("fields")
	if fd == nil || !fd.IsMap() {
		return out
	}
	s.Get(fd).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		out[k.String()] = v.Message()
		return true
	})
	return out
}

func listValues(l protoreflect.Message) []protoreflect.Message {
	fd := l.Descriptor().Fields().ByName("values")
	if fd == nil || !fd.IsList() {
		return nil
	}
	list := l.Get(fd).List()
	out := make([]protoreflect.Message, list.Len())
	for i := range out {
		out[i] = list.Get(i).Message()
	}
	return out
}

// kindOf is a google.protobuf.Value's kind, as the name of the oneof field set, and its value.
func kindOf(v protoreflect.Message) (protoreflect.Name, protoreflect.Value) {
	od := v.Descriptor().Oneofs().ByName("kind")
	if od == nil {
		return "", protoreflect.Value{}
	}
	fd := v.WhichOneof(od)
	if fd == nil {
		return "", protoreflect.Value{}
	}
	return fd.Name(), v.Get(fd)
}

// jsonOf writes a google.protobuf.Value as compact JSON, as the read API answered it.
func jsonOf(v protoreflect.Message) string {
	b, err := protojson.Marshal(v.Interface())
	if err != nil {
		return fmt.Sprintf("(%v)", err)
	}
	var out bytes.Buffer
	if json.Compact(&out, b) != nil {
		return string(b)
	}
	return out.String()
}

func sortedKeys(m protoreflect.Map) []protoreflect.MapKey {
	var keys []protoreflect.MapKey
	m.Range(func(k protoreflect.MapKey, _ protoreflect.Value) bool {
		keys = append(keys, k)
		return true
	})
	slices.SortFunc(keys, func(a, b protoreflect.MapKey) int { return strings.Compare(a.String(), b.String()) })
	return keys
}

func bracket(key string) string { return "[" + strconv.Quote(key) + "]" }

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// swapped is s as the candidate's answer should carry it: a value hosted minted that the replay
// sent back is the candidate's in its place, and any other string is itself.
func (r Run) swapped(s string) string {
	if c, ok := r.Swap[s]; ok {
		return c
	}
	return s
}

// swappedIn is swapped for a string under property p, the zero Prop outside a Struct: a profile's
// trait went as captured, so it is itself.
func (r Run) swappedIn(p Prop, s string) string {
	if p.Field == Traits {
		return s
	}
	return r.swapped(s)
}
