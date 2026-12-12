package seed

import (
	"testing"

	"github.com/pug-sh/pug/internal/sdkname"
)

// Every pug SDK sends $lib beside $sdkVersion, so the demo's sessions name the
// SDK that runs on their platform: the browser SDK on the web, the native SDKs
// in the apps.
func TestSessionPropsNameTheSDK(t *testing.T) {
	want := map[string]string{"web": "sdk-browser", "ios": "sdk-ios", "android": "sdk-android"}
	u := newSessionFactory().users[0]
	for _, prof := range deviceProfiles {
		props := buildSessionProps(&u, prof, testNow, 0)
		lib, _ := props["$lib"].(string)
		if !sdkname.Known(lib) || lib != want[prof.platform] {
			t.Errorf("%s session on %s: $lib = %v, want %q", prof.platform, prof.device, props["$lib"], want[prof.platform])
		}
		if v, _ := props["$sdkVersion"].(string); v == "" {
			t.Errorf("%s session on %s: $sdkVersion = %v, want a release", prof.platform, prof.device, props["$sdkVersion"])
		}
	}
}
