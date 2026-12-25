package annotations

import "cmp"

// platformNames are the platforms of apps as people write them.
var platformNames = map[string]string{
	"android": "Android", "fuchsia": "Fuchsia", "ios": "iOS", "linux": "Linux", "macos": "macOS", "windows": "Windows",
}

// PlatformName is an app's platform, as events name it in $platform, as people write it: "iOS" for "ios". One that pug has no name
// for stays as it is.
func PlatformName(platform string) string { return cmp.Or(platformNames[platform], platform) }
