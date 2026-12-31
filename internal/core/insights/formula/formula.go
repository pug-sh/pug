// Package formula reads the arithmetic a trend draws between its events. The
// app parses and evaluates formulas with the same grammar and runs a copy of
// testdata/cases.json, so a change to either goes to both.
package formula

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Error is a formula's mistake, worded for the person who wrote it.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

func fail(format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...)}
}

const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

type kind int

const (
	value kind = iota
	operator
	open
	closing
)

type token struct {
	kind kind
	text string
}

func (t token) String() string {
	if t.kind == value {
		return t.text
	}
	return `"` + t.text + `"`
}

// Check is Parse for a caller that only wants to know whether it can.
func Check(expression string, rows int) error {
	_, err := Parse(expression, rows)
	return err
}

// Reads is Parse for a caller that only wants the rows the formula reads.
func Reads(expression string, rows int) ([]int, error) {
	f, err := Parse(expression, rows)
	if err != nil {
		return nil, err
	}
	return f.Reads(), nil
}

// Formula is arithmetic between the numbers of a chart's rows.
type Formula struct {
	reads []int
	root  term
}

// Reads returns the rows f reads, in order: 0 for A.
func (f *Formula) Reads() []int { return f.reads }

// Value works f out. rows holds a number for each row of the chart, NaN for one
// without any. It returns false when that makes no number: a row that f reads
// has none, a division by 0, or a result too large.
func (f *Formula) Value(rows []float64) (float64, bool) {
	v := f.root(rows)
	return v, finite(v)
}

// term works out one part of a formula. Anything but a finite number is none.
type term func(rows []float64) float64

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// Parse reads expression for a chart of rows events, A the first, and refuses
// a letter past the last.
func Parse(expression string, rows int) (*Formula, error) {
	tokens, err := tokenize(expression, rows)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fail("Write a formula, like B / A.")
	}
	p := parser{tokens: tokens}
	root, err := p.sum()
	if err != nil {
		return nil, err
	}
	if p.pos < len(tokens) {
		if tokens[p.pos].kind == closing {
			return nil, fail(`There's a ")" with no "(" before it.`)
		}
		return nil, p.missingOperator()
	}
	var reads []int
	for _, t := range tokens {
		if row := strings.Index(letters, t.text); row >= 0 {
			reads = append(reads, row)
		}
	}
	slices.Sort(reads)
	return &Formula{reads: slices.Compact(reads), root: root}, nil
}

func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isLetter(c byte) bool { return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') }

func tokenize(expression string, rows int) ([]token, error) {
	var tokens []token
	for i := 0; i < len(expression); {
		c := expression[i]
		switch {
		case c == ' ':
			i++
		case isDigit(c) || c == '.':
			j := i
			for j < len(expression) && (isDigit(expression[j]) || expression[j] == '.') {
				j++
			}
			text := expression[i:j]
			if strings.Count(text, ".") > 1 || text == "." {
				return nil, fail(`"%s" isn't a number.`, text)
			}
			tokens = append(tokens, token{value, text})
			i = j
		case isLetter(c):
			j := i
			for j < len(expression) && isLetter(expression[j]) {
				j++
			}
			if j-i > 1 {
				return nil, fail("Formulas only do arithmetic between rows, like (A + B) / 2. To total or average a row, change its aggregation.")
			}
			letter := strings.ToUpper(expression[i:j])
			if err := checkRow(letter, rows); err != nil {
				return nil, err
			}
			tokens = append(tokens, token{value, letter})
			i = j
		case strings.HasPrefix(expression[i:], "**"):
			tokens = append(tokens, token{operator, "**"})
			i += 2
		case strings.IndexByte("+-*/%", c) >= 0:
			tokens = append(tokens, token{operator, string(c)})
			i++
		case c == '(':
			tokens = append(tokens, token{open, "("})
			i++
		case c == ')':
			tokens = append(tokens, token{closing, ")"})
			i++
		default:
			r, _ := utf8.DecodeRuneInString(expression[i:])
			if r == '^' {
				return nil, fail(`Formulas can't use "^". For a power, write **, like A ** 2.`)
			}
			return nil, fail(`Formulas can't use "%c". They take rows, numbers, + - * / %% ** and parentheses.`, r)
		}
	}
	return tokens, nil
}

func checkRow(letter string, rows int) error {
	if strings.Index(letters, letter) < rows {
		return nil
	}
	switch rows {
	case 0:
		return fail("There's no row %s. This chart has no rows yet.", letter)
	case 1:
		return fail("There's no row %s. This chart has only row A.", letter)
	case 2:
		return fail("There's no row %s. This chart has rows A and B.", letter)
	default:
		return fail("There's no row %s. This chart has rows A to %c.", letter, letters[rows-1])
	}
}

// parser follows Python's precedence: ** binds tighter than a unary minus on
// its left and looser than one on its right, so -A ** 2 is -(A ** 2).
type parser struct {
	tokens []token
	pos    int
	depth  int
}

func (p *parser) at(ops ...string) bool {
	return p.pos < len(p.tokens) && p.tokens[p.pos].kind == operator && slices.Contains(ops, p.tokens[p.pos].text)
}

func (p *parser) sum() (term, error) {
	left, err := p.product()
	for err == nil && p.at("+", "-") {
		left, err = p.binary(left, p.product)
	}
	return left, err
}

func (p *parser) product() (term, error) {
	left, err := p.unary()
	for err == nil && p.at("*", "/", "%") {
		left, err = p.binary(left, p.unary)
	}
	return left, err
}

func (p *parser) unary() (term, error) {
	if p.at("-") {
		p.pos++
		operand, err := p.unary()
		if err != nil {
			return nil, err
		}
		return func(rows []float64) float64 { return -operand(rows) }, nil
	}
	base, err := p.atom()
	if err == nil && p.at("**") {
		return p.binary(base, p.unary)
	}
	return base, err
}

var operators = map[string]func(a, b float64) float64{
	"+":  func(a, b float64) float64 { return a + b },
	"-":  func(a, b float64) float64 { return a - b },
	"*":  func(a, b float64) float64 { return a * b },
	"/":  func(a, b float64) float64 { return a / b },
	"%":  math.Mod,
	"**": math.Pow,
}

// binary goes on from left: it takes the operator p is at, and what next reads.
func (p *parser) binary(left term, next func() (term, error)) (term, error) {
	operate := operators[p.tokens[p.pos].text]
	p.pos++
	right, err := next()
	if err != nil {
		return nil, err
	}
	return func(rows []float64) float64 {
		a, b := left(rows), right(rows)
		// Or no number ** 0 would be 1, and 1 / (A / 0) would be 0.
		if !finite(a) || !finite(b) {
			return math.NaN()
		}
		return operate(a, b)
	}, nil
}

func (p *parser) atom() (term, error) {
	if p.pos == len(p.tokens) {
		return nil, fail("Add a row or a number after %s.", p.tokens[p.pos-1])
	}
	t := p.tokens[p.pos]
	switch t.kind {
	case value:
		p.pos++
		if row := strings.Index(letters, t.text); row >= 0 {
			return func(rows []float64) float64 { return rows[row] }, nil
		}
		number, _ := strconv.ParseFloat(t.text, 64) // one too large for it is infinite, so none
		return func([]float64) float64 { return number }, nil
	case open:
		p.pos++
		p.depth++
		inner, err := p.sum()
		if err != nil {
			return nil, err
		}
		if p.pos == len(p.tokens) {
			return nil, fail(`Close every "(" with a ")".`)
		}
		if p.tokens[p.pos].kind != closing {
			return nil, p.missingOperator()
		}
		p.pos++
		p.depth--
		return inner, nil
	case closing:
		if p.depth == 0 {
			return nil, fail(`There's a ")" with no "(" before it.`)
		}
		if p.tokens[p.pos-1].kind == open {
			return nil, fail("Put a row or a number inside the parentheses.")
		}
	case operator:
		if p.pos == 0 {
			return nil, fail("Start with a row or a number, not %s.", t)
		}
	}
	return nil, fail("Add a row or a number after %s.", p.tokens[p.pos-1])
}

func (p *parser) missingOperator() error {
	return fail("Put an operator between %s and %s.", p.tokens[p.pos-1], p.tokens[p.pos])
}
