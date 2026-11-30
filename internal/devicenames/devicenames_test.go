package devicenames

import (
	"strings"
	"testing"
)

func TestTablesAreSortedAndRepeatNoCode(t *testing.T) {
	for table, text := range map[string]string{"android": androidTable, "apple": appleTable} {
		prev := ""
		for line := range strings.Lines(strings.TrimPrefix(text, "\n")) {
			code, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
			if !ok || code == "" || name == "" || strings.Contains(name, "\t") {
				t.Errorf("%s: malformed line %q", table, line)
			}
			if code <= prev {
				t.Errorf("%s: %q follows %q", table, code, prev)
			}
			prev = code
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
	} {
		if got, ok := tt.lookup(tt.code); got != tt.want || ok != (tt.want != "") {
			t.Errorf("lookup(%q) = %q, %v; want %q", tt.code, got, ok, tt.want)
		}
	}
}

func BenchmarkAndroid(b *testing.B) {
	Android("")
	for b.Loop() {
		Android("SM-S918B")
	}
}
