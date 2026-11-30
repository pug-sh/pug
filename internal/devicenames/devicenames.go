// Package devicenames names a device from the model code it reports: an Android
// Build.MODEL from Google Play's list, and an iPhone, iPad or iPod identifier from
// AppleDB. The tables are built into the binary; make device-names refreshes them.
package devicenames

import (
	"strings"
	"sync"
)

var (
	android = sync.OnceValue(func() map[string]string { return parse(androidTable) })
	apple   = sync.OnceValue(func() map[string]string { return parse(appleTable) })
)

// Android returns the name Google Play lists for a Build.MODEL: Galaxy S23 Ultra
// for SM-S918B.
func Android(model string) (string, bool) {
	name, ok := android()[model]
	return name, ok
}

// Apple returns the name of an iPhone, iPad or iPod identifier: iPhone 16 Pro for
// iPhone17,1.
func Apple(identifier string) (string, bool) {
	name, ok := apple()[identifier]
	return name, ok
}

// parse reads a generated table: one code and its name per line, separated by a tab.
func parse(table string) map[string]string {
	names := make(map[string]string, strings.Count(table, "\n"))
	for line := range strings.Lines(table) {
		if code, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t"); ok {
			names[code] = name
		}
	}
	return names
}
