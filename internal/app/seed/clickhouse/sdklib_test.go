package seed

import (
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/sdkname"
)

func TestSessionPropsNameTheSDK(t *testing.T) {
	want := map[string]string{"web": "sdk-browser", "ios": "sdk-ios", "android": "sdk-android"}
	f := newSessionFactory()
	u := f.users[0]
	for _, prof := range deviceProfiles {
		props := buildSessionProps(newSource(), &u, prof, testNow, 0, "")
		lib, _ := props["$lib"].(string)
		if !sdkname.Known(lib) || lib != want[prof.platform] {
			t.Errorf("%s session on %s: $lib = %v, want %q", prof.platform, prof.device, props["$lib"], want[prof.platform])
		}
		if v, _ := props["$sdkVersion"].(string); v == "" {
			t.Errorf("%s session on %s: $sdkVersion = %v, want a release", prof.platform, prof.device, props["$sdkVersion"])
		}
	}
	for _, e := range f.botSession(testNow, testNow.Add(time.Hour)) {
		if v, _ := e.autoProperties["$sdkVersion"].(string); e.autoProperties["$lib"] != "sdk-browser" || v == "" {
			t.Errorf("bot page view: $lib = %v, $sdkVersion = %v; want sdk-browser and a release", e.autoProperties["$lib"], e.autoProperties["$sdkVersion"])
		}
	}
}
