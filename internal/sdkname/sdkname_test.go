package sdkname

import (
	"slices"
	"testing"
)

// The SDKs pug publishes, by repository name. Adding one changes this list,
// the table in docs/architecture/ingestion.md and that SDK's own $lib.
func TestNames(t *testing.T) {
	want := []string{
		"sdk-android", "sdk-browser", "sdk-crawlers", "sdk-flutter", "sdk-go",
		"sdk-ios", "sdk-node", "sdk-react-native", "sdk-ruby", "sdk-rust",
	}
	if got := Names(); !slices.Equal(got, want) {
		t.Errorf("Names() = %q, want %q", got, want)
	}
}

// A caller that edits what Names returns must not change the list Known reads.
func TestNamesReturnsACopy(t *testing.T) {
	Names()[0] = "changed"
	if got := Names()[0]; got != "sdk-android" {
		t.Errorf("after editing a returned slice, Names()[0] = %q, want sdk-android", got)
	}
}

func TestKnown(t *testing.T) {
	for _, name := range Names() {
		if !Known(name) {
			t.Errorf("Known(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "sdk", "other", "pug-go", "SDK-GO", "sdk-go2", " sdk-go"} {
		if Known(name) {
			t.Errorf("Known(%q) = true, want false", name)
		}
	}
}
