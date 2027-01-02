package main

import (
	"slices"
	"testing"
)

func TestMessageNumbers(t *testing.T) {
	got, err := messageNumbers([]string{"48211", "1"}, aMessageNumber)
	if err != nil || !slices.Equal(got, []uint64{48211, 1}) {
		t.Errorf("messageNumbers = %v, %v", got, err)
	}
	for _, arg := range []string{"0", "-1", "48,211", "", "all"} {
		if got, err := messageNumbers([]string{"48211", arg}, aMessageNumber); err == nil {
			t.Errorf("%q: got %v, want an error", arg, got)
		}
	}
}
