// Package devicenames names a device from the model code it reports: an Android
// Build.MODEL from Google Play's list, and an iPhone, iPad, iPod or Mac identifier
// from AppleDB. The tables are built into the binary; make device-names refreshes
// them.
package devicenames

import (
	"strings"
	"sync"
	"unicode"
)

var (
	android = sync.OnceValue(func() map[string]device { return parse(androidTable) })
	apple   = sync.OnceValue(func() map[string]device { return parse(appleTable) })
)

// device is a code's name and, for Android, the brands Google lists it under,
// separated by tabs.
type device struct{ name, brands string }

// Android returns the name Google Play lists for a Build.MODEL: Galaxy S23 Ultra
// for SM-S918B.
func Android(model string) (string, bool) {
	d, ok := android()[model]
	return d.name, ok
}

// AndroidFrom is Android for a code a device of the given brand sent, matching
// brands by their letters and digits: XiaoMi is Xiaomi. A700 from a Xolo names
// nothing, as Google lists A700 for an Acer.
func AndroidFrom(brand, model string) (string, bool) {
	d, ok := android()[model]
	if !ok {
		return "", false
	}
	want := squash(brand)
	for b := range strings.SplitSeq(d.brands, "\t") {
		if want != "" && squash(b) == want {
			return d.name, true
		}
	}
	return "", false
}

// Apple returns the name of an iPhone, iPad, iPod or Mac identifier: iPhone 16 Pro
// for iPhone17,1, MacBook Air (M2, 2022) for Mac14,2.
func Apple(identifier string) (string, bool) {
	d, ok := apple()[identifier]
	return d.name, ok
}

// parse reads a generated table: a code, its name and any brands per line,
// separated by tabs.
func parse(table string) map[string]device {
	devices := make(map[string]device, strings.Count(table, "\n"))
	for line := range strings.Lines(table) {
		if code, rest, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t"); ok {
			name, brands, _ := strings.Cut(rest, "\t")
			devices[code] = device{name, brands}
		}
	}
	return devices
}

func squash(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}
