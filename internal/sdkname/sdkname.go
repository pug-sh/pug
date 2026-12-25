// Package sdkname holds the names pug's SDKs send as $lib and CheckCompatibilityRequest.sdk.
package sdkname

import "slices"

// names is sorted, for Known's binary search.
var names = []string{
	"sdk-android", "sdk-browser", "sdk-crawlers", "sdk-flutter", "sdk-go",
	"sdk-ios", "sdk-node", "sdk-react-native", "sdk-ruby", "sdk-rust",
}

// Names returns the published SDKs' names, sorted.
func Names() []string { return slices.Clone(names) }

// legacy maps the $lib old Go, Node and Ruby releases sent to the current name.
var legacy = map[string]string{
	"pug-go":   "sdk-go",
	"pug-node": "sdk-node",
	"pug-ruby": "sdk-ruby",
}

// Lib returns the current name for an old $lib such as pug-go, matched exactly,
// and any other value unchanged.
func Lib(sent string) string {
	if name, ok := legacy[sent]; ok {
		return name
	}
	return sent
}

func Known(name string) bool {
	_, found := slices.BinarySearch(names, name)
	return found
}
