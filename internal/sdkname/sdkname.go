// Package sdkname names the SDKs pug publishes: the values an SDK sends as
// CheckCompatibilityRequest.sdk and as the $lib auto-property, and the names
// some sent as $lib before. docs/architecture/ingestion.md lists the same names.
package sdkname

import "slices"

// names is sorted, for Known's binary search.
var names = []string{
	"sdk-android", "sdk-browser", "sdk-crawlers", "sdk-flutter", "sdk-go",
	"sdk-ios", "sdk-node", "sdk-react-native", "sdk-ruby", "sdk-rust",
}

// Names returns the published SDKs' names, sorted.
func Names() []string { return slices.Clone(names) }

// legacy maps each name a released server SDK sent as $lib before the
// contract to the name it publishes now.
var legacy = map[string]string{
	"pug-go":   "sdk-go",
	"pug-node": "sdk-node",
	"pug-ruby": "sdk-ruby",
}

// Lib returns the name an SDK publishes for the $lib it sent: the current name
// for one from before the contract, such as sdk-go for pug-go, on an exact
// match, and sent unchanged otherwise.
func Lib(sent string) string {
	if name, ok := legacy[sent]; ok {
		return name
	}
	return sent
}

// Known reports whether name is a published SDK's name, spelled exactly so.
func Known(name string) bool {
	_, found := slices.BinarySearch(names, name)
	return found
}
