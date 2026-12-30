package seed

import (
	"math/rand/v2"
	"testing"

	"github.com/pug-sh/pug/internal/sdkname"
)

func TestSessionPropsNameTheSDK(t *testing.T) {
	want := map[string]string{"web": "sdk-browser", "ios": "sdk-ios", "android": "sdk-android"}
	r := rand.New(rand.NewPCG(1, 2))
	for _, prof := range deviceProfiles {
		props := deviceProps(r, prof, "en-US")
		lib, _ := props["$lib"].(string)
		if !sdkname.Known(lib) || lib != want[prof.platform] {
			t.Errorf("%s session on %s: $lib = %v, want %q", prof.platform, prof.device, props["$lib"], want[prof.platform])
		}
		if v, _ := props["$sdkVersion"].(string); v == "" {
			t.Errorf("%s session on %s: $sdkVersion = %v, want a release", prof.platform, prof.device, props["$sdkVersion"])
		}
	}
	for _, e := range crawl(r, newShelf(catalog), testNow) {
		if v, _ := e.autoProperties["$sdkVersion"].(string); e.autoProperties["$lib"] != "sdk-browser" || v == "" {
			t.Errorf("bot page view: $lib = %v, $sdkVersion = %v; want sdk-browser and a release", e.autoProperties["$lib"], e.autoProperties["$sdkVersion"])
		}
	}
}
