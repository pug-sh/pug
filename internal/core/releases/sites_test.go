package releases

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/autoprop"
)

func TestBusiestSites(t *testing.T) {
	f := newFixture(t)
	hour := passNow.Add(-time.Hour)
	seven, few, both := f.keylessProject(t), f.keylessProject(t), f.keylessProject(t)
	for i := range 7 {
		f.visitors(t, seven, fmt.Sprintf("s%d.example.com", i), 21-i, hour)
	}

	f.visitors(t, few, "example.org", 14, hour)
	f.visitors(t, few, "bots.example.org", 30, hour, autoprop.PropBot, "true")
	f.visitors(t, few, "old.example.org", 30, passNow.Add(-8*day))
	for _, host := range []string{"localhost", "192.0.2.7", "shop.internal", "example.org:8443", "not a host.org"} {
		f.visitors(t, few, host, 30, hour)
	}

	// One site at two names, for one project busier at the first and for another at the second.
	f.visitors(t, both, "WWW.example.net", 20, hour)
	f.visitors(t, both, "example.net", 16, hour)
	f.visitors(t, few, "example.net", 15, hour)

	got, err := f.svc.busiestSites(t.Context(), []string{seven, few, both}, passNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []site{{host: "example.net", name: "www.example.net", projects: []string{both, few}}}
	for i := range 5 {
		host := fmt.Sprintf("s%d.example.com", i)
		want = append(want, site{host: host, name: host, projects: []string{seven}})
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("busiestSites = %+v\nwant %+v", got, want)
	}
}
