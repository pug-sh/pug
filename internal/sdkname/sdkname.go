// Package sdkname names the SDKs pug publishes: the values an SDK sends as
// CheckCompatibilityRequest.sdk and as the $lib auto-property.
// docs/architecture/ingestion.md lists the same names.
package sdkname

import "slices"

// names is sorted, for Known's binary search.
var names = []string{
	"sdk-android", "sdk-browser", "sdk-crawlers", "sdk-flutter", "sdk-go",
	"sdk-ios", "sdk-node", "sdk-react-native", "sdk-ruby", "sdk-rust",
}

// Names returns the published SDKs' names, sorted.
func Names() []string { return slices.Clone(names) }

// Known reports whether name is a published SDK's name, spelled exactly so.
func Known(name string) bool {
	_, found := slices.BinarySearch(names, name)
	return found
}
