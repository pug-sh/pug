package formula_test

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/pug-sh/pug/internal/core/insights/formula"
)

func TestCheck(t *testing.T) {
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Expression string `json:"expression"`
		Rows       int    `json:"rows"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}

	for _, c := range cases {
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
