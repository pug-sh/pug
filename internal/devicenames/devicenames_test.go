package devicenames

import (
	"slices"
	"strings"
	"testing"
)

func TestTablesAreSortedAndRepeatNoCode(t *testing.T) {
	for table, text := range map[string]string{"android": androidTable, "apple": appleTable} {
		prev := ""
		for line := range strings.Lines(strings.TrimPrefix(text, "\n")) {
			fields := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
			if len(fields) < 2 || slices.Contains(fields, "") || table == "apple" && len(fields) > 2 {
				t.Errorf("%s: malformed line %q", table, line)
			}
			if fields[0] <= prev {
				t.Errorf("%s: %q follows %q", table, fields[0], prev)
			}
			prev = fields[0]
		}
	}
}

func TestLookups(t *testing.T) {
	for _, tt := range []struct {
		lookup func(string) (string, bool)
		code   string
		want   string
	}{
		{Android, "SM-S918B", "Galaxy S23 Ultra"},
		{Android, "sm-s918b", ""},
		{Android, "KFTRWI", ""},
		{Apple, "iPhone17,1", "iPhone 16 Pro"},
		{Apple, "iphone17,1", ""},
		{Apple, "iPhone", ""},
		{Apple, "Mac14,2", "MacBook Air (M2, 2022)"},
		{Apple, "MacBookPro15,1", ""}, // the 2018 and the 2019 15-inch MacBook Pro share it
	} {
		if got, ok := tt.lookup(tt.code); got != tt.want || ok != (tt.want != "") {
			t.Errorf("lookup(%q) = %q, %v; want %q", tt.code, got, ok, tt.want)
		}
	}
}

func TestAndroidFrom(t *testing.T) {
	for brand, want := range map[string]string{"Samsung": "Galaxy S23 Ultra", "SAMSUNG": "Galaxy S23 Ultra", "Huawei": "", "": ""} {
		if got, ok := AndroidFrom(brand, "SM-S918B"); got != want || ok != (want != "") {
			t.Errorf("AndroidFrom(%q, SM-S918B) = %q, %v; want %q", brand, got, ok, want)
		}
	}
}

func BenchmarkAndroid(b *testing.B) {
	Android("")
	for b.Loop() {
		Android("SM-S918B")
	}
}
