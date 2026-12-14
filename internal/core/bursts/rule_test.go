package bursts

import (
	"slices"
	"testing"
)

func TestHolds(t *testing.T) {
	cases := []struct {
		name                     string
		newV, peak, proj, median int64
		want                     bool
	}{
		{"one setup carries the jump", 200, 1, 202, 2, true},
		{"below the size bar", 60, 20, 60, 0, false},
		{"exactly at the size bar", 70, 20, 70, 60, true},
		{"a launch spread over setups", 400, 30, 5000, 200, false},
		{"a burst in steady traffic", 300, 20, 2300, 2000, true},
		{"no jump: size alone decides", 120, 10, 900, 1000, true},
		{"excess exactly half the jump", 150, 50, 400, 200, true},
		{"excess just under half", 150, 50, 401, 200, false},
	}
	for _, tc := range cases {
		if got := holds(tc.newV, tc.peak, tc.proj, tc.median); got != tc.want {
			t.Errorf("%s: holds = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestUpperMedian(t *testing.T) {
	quiet := make([]int64, 300, 336)
	for range 36 {
		quiet = append(quiet, 5)
	}
	cases := []struct {
		name   string
		counts []int64
		want   int64
	}{
		{"none", nil, 0},
		{"one", []int64{3}, 3},
		{"two take the upper", []int64{1, 2}, 2},
		{"unsorted", []int64{5, 1, 3}, 3},
		{"mostly quiet half hours", quiet, 0},
	}
	for _, tc := range cases {
		before := slices.Clone(tc.counts)
		if got := upperMedian(tc.counts); got != tc.want {
			t.Errorf("%s: upperMedian = %d, want %d", tc.name, got, tc.want)
		}
		if !slices.Equal(tc.counts, before) {
			t.Errorf("%s: upperMedian reordered its input to %v", tc.name, tc.counts)
		}
	}
}

func TestSetupKey(t *testing.T) {
	if (Setup{Hostname: "ab"}).Key() == (Setup{Hostname: "a", Browser: "b"}).Key() {
		t.Error(`Setup{Hostname: "ab"} and Setup{Hostname: "a", Browser: "b"} share a key`)
	}
	if (Setup{}).Key() == (Setup{TimeZone: " "}).Key() {
		t.Error(`the empty setup and Setup{TimeZone: " "} share a key`)
	}
	// A client can send its own $browser, NUL included.
	if (Setup{Browser: "Fire\x00fox", BrowserVersion: "140.0.2"}).Key() == (Setup{Browser: "Fire", BrowserVersion: "fox\x00140.0.2"}).Key() {
		t.Error("setups that differ in which field a NUL ends share a key")
	}
	a := Setup{Hostname: "example.com", Browser: "Firefox", BrowserVersion: "140.0.2", OS: "Windows", ScreenSize: "1366x768", TimeZone: "Europe/Berlin"}
	b := a
	if a.Key() != b.Key() {
		t.Errorf("equal setups give keys %s and %s", a.Key(), b.Key())
	}
	if n := len(a.Key()); n != 64 {
		t.Errorf("key %q is %d characters, want 64", a.Key(), n)
	}
}
