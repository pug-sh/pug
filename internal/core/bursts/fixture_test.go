package bursts

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/internal/useragent"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// setupA is the setup most tests burst from. Its empty OS version keeps an
// empty field in every test that uses it.
var setupA = Setup{
	Hostname:       "example.com",
	Browser:        "Firefox",
	BrowserVersion: "140.0.2",
	OS:             "Windows",
	ScreenSize:     "1366x768",
	TimeZone:       "Europe/Berlin",
}

// view is one web page view by id from setup s at at, with a referrer domain
// when referrer is not empty.
func view(projectID, id string, s Setup, at time.Time, referrer string) testutil.Event {
	auto := map[string]string{
		autoprop.PropPlatform:        "web",
		attribution.PropHostname:     s.Hostname,
		useragent.PropBrowser:        s.Browser,
		useragent.PropBrowserVersion: s.BrowserVersion,
		useragent.PropOS:             s.OS,
		useragent.PropOSVersion:      s.OSVersion,
		attribution.PropScreenSize:   s.ScreenSize,
	}
	if referrer != "" {
		auto[attribution.PropReferrerDomain] = referrer
	}
	if s.TimeZone != "" {
		auto[geo.PropTimezone] = s.TimeZone
	}
	return testutil.Event{
		EventID:    uuid.NewString(),
		ProjectID:  projectID,
		DistinctID: id,
		Kind:       "page_view",
		SessionID:  uuid.NewString(),
		Auto:       auto,
		OccurTime:  at,
	}
}

// crowd returns n distinct ids, prefix-0 to prefix-(n-1).
func crowd(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	return ids
}

// spread gives each id one view from s, evenly over [from, from+over).
func spread(projectID string, ids []string, s Setup, from time.Time, over time.Duration) []testutil.Event {
	events := make([]testutil.Event, len(ids))
	for i, id := range ids {
		events[i] = view(projectID, id, s, from.Add(over*time.Duration(i)/time.Duration(len(ids))), "")
	}
	return events
}

// newReader gives a test its own ClickHouse database.
func newReader(t *testing.T) (reader, *testutil.TestClickHouse) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires ClickHouse")
	}
	ch := testutil.SetupClickHouse(t)
	return reader{ch: ch.Conn, scanMaxMemory: defaultScanMaxMemory}, ch
}
