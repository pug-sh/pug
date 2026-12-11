package protover

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A package's status in protocol.json. A server reports a configurable package
// it doesn't serve as disabled, which depends on its configuration, so no
// status here says it.
const (
	StatusServed     = "served"
	StatusDeprecated = "deprecated"
	StatusRemoved    = "removed"
)

// Entry is one package of protocol.json. Minor, Digest and a status of served
// or deprecated are the tool's; Sunset, Configurable, Internal and a status of
// removed are written by hand, and the tool keeps them.
type Entry struct {
	Minor        uint32   `json:"minor"`
	Status       string   `json:"status"`
	Sunset       string   `json:"sunset"`
	Configurable string   `json:"configurable"`
	Internal     []string `json:"internal"`
	Digest       string   `json:"digest"`
}

// Lock is protocol.json: the versioned packages, and the hand-kept list of
// packages compiled into pug that no server serves, which have no version.
type Lock struct {
	Unserved []string
	Packages map[string]Entry
}

// Contract is what the protos say about a package: its digest, and whether one
// of its services is deprecated.
type Contract struct {
	Digest     string
	Deprecated bool
}

var internalName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseLock reads protocol.json. It refuses anything this pug can't vouch for:
// another format, an unknown key, a malformed hand-written value, or a package
// both unserved and versioned. A seed holding only hand-written fields parses.
func ParseLock(b []byte) (Lock, error) {
	var doc struct {
		Format   *int             `json:"format"`
		Unserved []string         `json:"unserved"`
		Packages map[string]Entry `json:"packages"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return Lock{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Lock{}, errors.New("text after the JSON object")
	}
	switch {
	case doc.Format == nil:
		return Lock{}, errors.New(`no "format"`)
	case *doc.Format != 1:
		return Lock{}, fmt.Errorf("format %d; this pug reads format 1", *doc.Format)
	}
	for _, name := range slices.Sorted(maps.Keys(doc.Packages)) {
		if err := checkEntry(doc.Packages[name]); err != nil {
			return Lock{}, fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, name := range doc.Unserved {
		if _, ok := doc.Packages[name]; ok {
			return Lock{}, fmt.Errorf("%s is both unserved and in packages", name)
		}
	}
	return Lock{Unserved: doc.Unserved, Packages: doc.Packages}, nil
}

// checkEntry checks an entry's hand-written values. Configurable goes into
// table.proto as is, so it is printable ASCII without quotes or backslashes.
func checkEntry(e Entry) error {
	switch e.Status {
	case "", StatusServed, StatusDeprecated, StatusRemoved:
	default:
		return fmt.Errorf("status %q; want %s, %s or %s", e.Status, StatusServed, StatusDeprecated, StatusRemoved)
	}
	if e.Sunset != "" {
		if _, err := time.Parse(time.DateOnly, e.Sunset); err != nil {
			return fmt.Errorf("sunset %q; want YYYY-MM-DD", e.Sunset)
		}
	}
	for _, c := range []byte(e.Configurable) {
		if c < ' ' || c > '~' || c == '"' || c == '\\' {
			return fmt.Errorf("configurable %q; want printable ASCII without quotes or backslashes", e.Configurable)
		}
	}
	for _, name := range e.Internal {
		if !internalName.MatchString(name) {
			return fmt.Errorf("internal %q; want a message name", name)
		}
	}
	return nil
}

// Marshal writes protocol.json: one line per package, sorted by name, with
// each entry's fields in a fixed order and empty ones left out.
func (l Lock) Marshal() []byte {
	var b bytes.Buffer
	b.WriteString(`{"format": 1, `)
	if len(l.Unserved) > 0 {
		b.WriteString(`"unserved": `)
		b.WriteString(jsonList(l.Unserved))
		b.WriteString(", ")
	}
	b.WriteString("\"packages\": {\n")
	names := slices.Sorted(maps.Keys(l.Packages))
	for i, name := range names {
		e := l.Packages[name]
		var fields []string
		if e.Minor != 0 {
			fields = append(fields, `"minor": `+strconv.FormatUint(uint64(e.Minor), 10))
		}
		for _, f := range []struct{ key, value string }{
			{"status", e.Status}, {"sunset", e.Sunset}, {"configurable", e.Configurable},
		} {
			if f.value != "" {
				fields = append(fields, jsonString(f.key)+": "+jsonString(f.value))
			}
		}
		if len(e.Internal) > 0 {
			fields = append(fields, `"internal": `+jsonList(e.Internal))
		}
		if e.Digest != "" {
			fields = append(fields, `"digest": `+jsonString(e.Digest))
		}
		b.WriteString(jsonString(name))
		b.WriteString(": {")
		b.WriteString(strings.Join(fields, ", "))
		b.WriteByte('}')
		if i < len(names)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}}\n")
	return b.Bytes()
}

// jsonString encodes s as a JSON string, leaving <, > and & as they are: people
// write protocol.json's hand-written values, and read them back.
func jsonString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		// Encoding a Go string to JSON cannot fail.
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func jsonList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = jsonString(item)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// Update returns protocol.json as it should be: each package in found at the
// minor its digest earns against base (main's protocol.json), with the
// hand-written fields of current (this checkout's) kept. found holds every
// package the protos declare an SDK can call, unserved ones included.
func Update(base, current Lock, found map[string]Contract) (Lock, error) {
	unserved := map[string]bool{}
	for _, name := range current.Unserved {
		if _, ok := found[name]; !ok {
			return Lock{}, fmt.Errorf("unserved lists %s, which no proto package under sdk/ or shared/ declares with a service", name)
		}
		// CheckCompatibility leaves an unserved package out, which tells an SDK the server is
		// behind, so a package SDKs may have called never goes back to unserved.
		if b, ok := base.Packages[name]; ok {
			fix := "removing a major is a decision, so mark it removed rather than unserved"
			if b.Status == StatusRemoved {
				fix = "keep its removed entry rather than listing it unserved"
			}
			return Lock{}, fmt.Errorf("%s has a version on main, so SDKs may have called it, and it leaves only as removed: %s (docs/architecture/protocol.md)", name, fix)
		}
		unserved[name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(current.Packages)) {
		_, inFound := found[name]
		_, inBase := base.Packages[name]
		if !inFound && !inBase {
			return Lock{}, fmt.Errorf("protocol.json has an entry for %s, which no proto package under sdk/ or shared/ declares with a service", name)
		}
	}
	out := Lock{Unserved: slices.Clone(current.Unserved), Packages: map[string]Entry{}}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		if unserved[name] {
			continue
		}
		contract, cur := found[name], current.Packages[name]
		e := Entry{
			Sunset:       cur.Sunset,
			Configurable: cur.Configurable,
			Internal:     slices.Clone(cur.Internal),
			Digest:       contract.Digest,
		}
		switch b, ok := base.Packages[name]; {
		case !ok:
			e.Minor = 1
		case cur.Status == StatusRemoved:
			// A removed package keeps the last minor and digest it was served at,
			// however its protos or their imports change afterwards.
			e.Minor, e.Digest = b.Minor, b.Digest
		case b.Digest == contract.Digest:
			e.Minor = b.Minor
		default:
			e.Minor = b.Minor + 1
		}
		switch {
		case cur.Status == StatusRemoved:
			e.Status = StatusRemoved
		case contract.Deprecated:
			e.Status = StatusDeprecated
		default:
			e.Status = StatusServed
		}
		out.Packages[name] = e
	}
	for _, name := range slices.Sorted(maps.Keys(base.Packages)) {
		if _, ok := found[name]; ok {
			continue
		}
		cur, ok := current.Packages[name]
		if !ok || cur.Status != StatusRemoved {
			return Lock{}, fmt.Errorf("%s is versioned on main but gone from proto/. SDKs may still call it, and removing a major is a decision: mark it removed in protocol.json (docs/architecture/protocol.md)", name)
		}
		// A removed package keeps the last minor and digest it was served at.
		b := base.Packages[name]
		if cur.Minor == 0 {
			cur.Minor = b.Minor
		}
		if cur.Digest == "" {
			cur.Digest = b.Digest
		}
		out.Packages[name] = cur
	}
	for _, name := range slices.Sorted(maps.Keys(out.Packages)) {
		if e := out.Packages[name]; e.Sunset != "" && e.Status != StatusDeprecated {
			return Lock{}, fmt.Errorf("%s has a sunset but is %s: a sunset goes only on a deprecated package, so drop it, or deprecate the package's services (option deprecated = true)", name, e.Status)
		}
	}
	return out, nil
}
