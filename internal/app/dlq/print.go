package dlq

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/nats-io/nats.go/jetstream"
)

// Row writes one line of a tabwriter's table.
func Row(w io.Writer, cells ...string) {
	fmt.Fprintln(w, strings.Join(cells, "\t"))
}

func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s)
}

// quoted is how the databases' drivers word the errors that quote a property or a trait.
// ClickHouse can cut a long value off, so its one has no end to look for.
var quoted = []struct {
	pattern *regexp.Regexp
	instead string
}{
	{regexp.MustCompile(`value .* cannot be stored in variant column`), "a value cannot be stored in variant column"},
	{regexp.MustCompile(`unable to encode .* into (text|binary) format`), "unable to encode a value into $1 format"},
	{regexp.MustCompile(`Cannot parse JSON object here: .*`), "Cannot parse JSON object"},
}

// Reason is why a worker gave up on a message in the DLQ.
func Reason(msg *jetstream.RawStreamMsg) string {
	return OneLine(msg.Header.Get("error_reason"))
}

// OneLine takes the validator's introduction, and any value of a property or trait, out of a reason.
func OneLine(reason string) string {
	s := Printable(reason)
	for _, q := range quoted {
		s = q.pattern.ReplaceAllString(s, q.instead)
	}
	s = strings.TrimPrefix(s, "validation error: ")
	if rules, ok := strings.CutPrefix(s, "validation errors:  - "); ok {
		s = strings.ReplaceAll(rules, "  - ", "; ")
	}
	return s
}

func Short(s string) string {
	const most = 200
	if r := []rune(s); len(r) > most {
		return string(r[:most]) + "..."
	}
	return s
}

func Num(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func Count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return Num(n) + " " + many
}

// NumberText is a message's number, which 0 stands in for if it isn't known.
func NumberText(n uint64) string {
	if n == 0 {
		return "?"
	}
	return strconv.FormatUint(n, 10)
}

func NumberList(numbers []uint64) string {
	const most = 10
	numbers = slices.Sorted(slices.Values(numbers))
	var s []string
	for _, n := range numbers[:min(most, len(numbers))] {
		s = append(s, NumberText(n))
	}
	list := strings.Join(s, ", ")
	if more := len(numbers) - most; more > 0 {
		list += fmt.Sprintf(" and %s more", Num(more))
	}
	return list
}

func OrUnknown(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

// Distinct leaves out an empty value, and one with a NUL in it: Postgres has none, and refuses to
// look for one.
func Distinct[T any](from []T, value func(T) string) []string {
	values := make([]string, 0, len(from))
	for _, f := range from {
		if v := value(f); v != "" && !strings.Contains(v, "\x00") {
			values = append(values, v)
		}
	}
	slices.Sort(values)
	return slices.Compact(values)
}
