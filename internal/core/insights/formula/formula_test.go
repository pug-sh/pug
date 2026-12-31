package formula_test

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/pug-sh/pug/internal/core/insights/formula"
)

type testCase struct {
	Expression string     `json:"expression"`
	Rows       int        `json:"rows"`
	Error      string     `json:"error"`
	Values     []*float64 `json:"values"` // one for each row, null for a row without a number
	Result     *float64   `json:"result"` // of Values, null for no number
}

func readCases(t *testing.T) []testCase {
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []testCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func TestCheck(t *testing.T) {
	for _, c := range readCases(t) {
		t.Run(c.Expression, func(t *testing.T) {
			err := formula.Check(c.Expression, c.Rows)
			if c.Error == "" {
				if err != nil {
					t.Fatalf("Check(%q, %d) = %v, want nil", c.Expression, c.Rows, err)
				}
				return
			}
			mistake, ok := errors.AsType[*formula.Error](err)
			if !ok {
				t.Fatalf("Check(%q, %d) = %v, want a *formula.Error", c.Expression, c.Rows, err)
			}
			if mistake.Message != c.Error {
				t.Errorf("Check(%q, %d) = %q, want %q", c.Expression, c.Rows, mistake.Message, c.Error)
			}
		})
	}
}

func TestReads(t *testing.T) {
	for expression, want := range map[string][]int{
		"B / A":                {0, 1},
		"c - c":                {2},
		"(A + b) / 2 ** (a%C)": {0, 1, 2},
		"100 * 1.5":            nil,
	} {
		if got, err := formula.Reads(expression, 3); err != nil || !slices.Equal(got, want) {
			t.Errorf("Reads(%q, 3) = %v, %v, want %v", expression, got, err, want)
		}
	}
	for _, expression := range []string{"A +", "D", ""} {
		if got, err := formula.Reads(expression, 3); err == nil || got != nil {
			t.Errorf("Reads(%q, 3) = %v, %v, want a mistake and no rows", expression, got, err)
		}
	}
}

func TestValue(t *testing.T) {
	ran := false
	for _, c := range readCases(t) {
		if c.Values == nil {
			continue
		}
		ran = true
		f, err := formula.Parse(c.Expression, c.Rows)
		if err != nil {
			t.Errorf("Parse(%q, %d): %v", c.Expression, c.Rows, err)
			continue
		}
		rows := make([]float64, len(c.Values))
		for i, v := range c.Values {
			rows[i] = math.NaN()
			if v != nil {
				rows[i] = *v
			}
		}
		switch got, ok := f.Value(rows); {
		case ok != (c.Result != nil):
			t.Errorf("%s of %v is a number: %t, want %t", c.Expression, rows, ok, !ok)
		case ok && got != *c.Result:
			t.Errorf("%s of %v = %v, want %v", c.Expression, rows, got, *c.Result)
		}
	}
	if !ran {
		t.Error("no case has values")
	}
}
