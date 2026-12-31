package events

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// table prints a row for each batch of a restore, under a header that comes with the first.
type table struct {
	out   io.Writer
	width int // of a batch's number
	any   bool
}

func (t *table) add(b *batch, n tally) {
	if !t.any {
		t.any = true
		t.line("Batch", "Project", "Events", "To store", "Stored already", "Left out", "Can't store", "Why")
	}
	t.line(numberText(b.number), b.projectID, len(b.events), n[toStore], n[stored], n[leftOut], n[cantStore], short(b.why()))
}

func (t *table) line(batch, project string, events, toStore, stored, leftOut, cantStore any, why string) {
	line := fmt.Sprintf("%-*s  %-20s  %6v  %8v  %14v  %8v  %11v  %s", max(t.width, len("Batch")), batch, project,
		events, toStore, stored, leftOut, cantStore, why)
	fmt.Fprintln(t.out, strings.TrimRight(line, " "))
}

func (t *table) end() {
	if t.any {
		fmt.Fprintln(t.out)
	}
}

func (b *batch) why() string {
	var whys []string
	if b.broken != "" {
		whys = append(whys, b.broken)
	}
	for _, v := range b.verdicts {
		if v.why != "" && !slices.Contains(whys, v.why) {
			whys = append(whys, v.why)
		}
	}
	return strings.Join(whys, "; ")
}

// propertyValue is how the ClickHouse driver words the one error that quotes a property.
var propertyValue = regexp.MustCompile(`value .* cannot be stored in variant column`)

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s)
}

// oneLine takes the validator's introduction, and any property's value, out of a reason.
func oneLine(reason string) string {
	s := printable(reason)
	s = propertyValue.ReplaceAllString(s, "a value cannot be stored in variant column")
	s = strings.TrimPrefix(s, "validation error: ")
	if rules, ok := strings.CutPrefix(s, "validation errors:  - "); ok {
		s = strings.ReplaceAll(rules, "  - ", "; ")
	}
	return s
}

func short(s string) string {
	const most = 200
	if r := []rune(s); len(r) > most {
		return string(r[:most]) + "..."
	}
	return s
}

func num(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func batchCount(n int) string {
	if n == 1 {
		return "1 batch"
	}
	return num(n) + " batches"
}

func eventCount(n int) string {
	if n == 1 {
		return "1 event"
	}
	return num(n) + " events"
}

func numberText(n uint64) string {
	if n == 0 {
		return "?"
	}
	return strconv.FormatUint(n, 10)
}

func numberList(numbers []uint64) string {
	const most = 10
	var s []string
	for _, n := range numbers[:min(most, len(numbers))] {
		s = append(s, numberText(n))
	}
	list := strings.Join(s, ", ")
	if more := len(numbers) - most; more > 0 {
		list += fmt.Sprintf(" and %s more", num(more))
	}
	return list
}
