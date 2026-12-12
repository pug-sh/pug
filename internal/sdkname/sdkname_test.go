package sdkname

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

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

// An old name that is also a published one would make Lib rename a current SDK.
func TestLegacyNames(t *testing.T) {
	want := map[string]string{"pug-go": "sdk-go", "pug-node": "sdk-node", "pug-ruby": "sdk-ruby"}
	if !maps.Equal(legacy, want) {
		t.Errorf("legacy = %q, want %q", legacy, want)
	}
	for old, name := range legacy {
		if !Known(name) {
			t.Errorf("legacy name %s maps to %s, which is not a published name", old, name)
		}
		if Known(old) {
			t.Errorf("legacy name %s is a published name", old)
		}
	}
}

func TestLib(t *testing.T) {
	for old, name := range legacy {
		if got := Lib(old); got != name {
			t.Errorf("Lib(%q) = %q, want %q", old, got, name)
		}
	}
	for _, sent := range append(Names(), "", "other", "my-sdk", "PUG-GO", "pug-go ", "pug-browser", "sdk-go2") {
		if got := Lib(sent); got != sent {
			t.Errorf("Lib(%q) = %q, want it unchanged", sent, got)
		}
	}
}

var docNamePattern = regexp.MustCompile("`(sdk-[a-z0-9-]+)`")

// SDK owners copy their $lib from this section of the doc.
func TestDocsListTheNames(t *testing.T) {
	doc, err := os.ReadFile("../../docs/architecture/ingestion.md")
	if err != nil {
		t.Fatal(err)
	}
	const heading = "\n## Properties every SDK sends\n"
	_, section, found := strings.Cut(string(doc), heading)
	if !found {
		t.Fatalf("ingestion.md has no %q section", strings.TrimSpace(heading))
	}
	section, _, _ = strings.Cut(section, "\n## ")
	var got []string
	for _, m := range docNamePattern.FindAllStringSubmatch(section, -1) {
		got = append(got, m[1])
	}
	slices.Sort(got)
	got = slices.Compact(got)
	if want := Names(); !slices.Equal(got, want) {
		t.Errorf("the section names %q, want %q", got, want)
	}
}
