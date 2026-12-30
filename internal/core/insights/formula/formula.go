// Package formula checks the arithmetic a trend draws between its events. The
// app parses and evaluates formulas with the same grammar and runs a copy of
// testdata/cases.json, so a change to either goes to both.
package formula

import (
	"fmt"
	"slices"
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

// Check parses expression for a chart of rows events, A the first, and refuses
// a letter past the last.
func Check(expression string, rows int) error {
	_, err := Reads(expression, rows)
	return err
}

// Reads is Check, and returns the rows the formula reads, in order: 0 for A.
func Reads(expression string, rows int) ([]int, error) {
	tokens, err := tokenize(expression, rows)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fail("Write a formula, like B / A.")
	}
	p := parser{tokens: tokens}
	if err := p.sum(); err != nil {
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
	return slices.Compact(reads), nil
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

func (p *parser) sum() error {
	if err := p.product(); err != nil {
		return err
	}
	for p.at("+", "-") {
		p.pos++
		if err := p.product(); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) product() error {
	if err := p.unary(); err != nil {
		return err
	}
	for p.at("*", "/", "%") {
		p.pos++
		if err := p.unary(); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) unary() error {
	if p.at("-") {
		p.pos++
		return p.unary()
	}
	if err := p.atom(); err != nil {
		return err
	}
	if p.at("**") {
		p.pos++
		return p.unary()
	}
	return nil
}

func (p *parser) atom() error {
	if p.pos == len(p.tokens) {
		return fail("Add a row or a number after %s.", p.tokens[p.pos-1])
	}
	t := p.tokens[p.pos]
	switch t.kind {
	case value:
		p.pos++
		return nil
	case open:
		p.pos++
		p.depth++
		if err := p.sum(); err != nil {
			return err
		}
		if p.pos == len(p.tokens) {
			return fail(`Close every "(" with a ")".`)
		}
		if p.tokens[p.pos].kind != closing {
			return p.missingOperator()
		}
		p.pos++
		p.depth--
		return nil
	case closing:
		if p.depth == 0 {
			return fail(`There's a ")" with no "(" before it.`)
		}
		if p.tokens[p.pos-1].kind == open {
			return fail("Put a row or a number inside the parentheses.")
		}
	case operator:
		if p.pos == 0 {
			return fail("Start with a row or a number, not %s.", t)
		}
	}
	return fail("Add a row or a number after %s.", p.tokens[p.pos-1])
}

func (p *parser) missingOperator() error {
	return fail("Put an operator between %s and %s.", p.tokens[p.pos-1], p.tokens[p.pos])
}
