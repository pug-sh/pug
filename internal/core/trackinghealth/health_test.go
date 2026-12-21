package trackinghealth

import (
	"fmt"
	"strings"
	"testing"
	"time"

	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var (
	ok   = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	info = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	warn = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_WARN
)

// on is 2026-03-d at hh:00 UTC.
func on(d, hh int) time.Time { return time.Date(2026, 3, d, hh, 0, 0, 0, time.UTC) }

func TestOldBrowserSDKCheck(t *testing.T) {
	c := oldBrowserSDKCheck(nil, found{})
	if c.GetState() != ok || c.GetEventCount() != 0 || c.HasFirstSeenTime() {
		t.Errorf("no events: check = %v, want OK with no count or times", c)
	}
	if got := c.GetOldBrowserSdk().GetFirstFixedVersion(); got != "0.0.4" {
		t.Errorf("first fixed version = %q, want 0.0.4 even on OK", got)
	}

	var versions []versionCount
	for i := range maxRows + 5 {
		versions = append(versions, versionCount{version: fmt.Sprintf("0.0.%d", i), events: 1})
	}
	versions[0].version = "0.0.2\x00" + strings.Repeat("9", 100)
	c = oldBrowserSDKCheck(versions, found{events: 40, first: on(1, 0), last: on(2, 0)})
	if c.GetState() != warn || c.GetEventCount() != 40 {
		t.Errorf("state = %v, count = %d, want WARN over the total of every version, 40", c.GetState(), c.GetEventCount())
	}
	if !c.GetFirstSeenTime().AsTime().Equal(on(1, 0)) || !c.GetLastSeenTime().AsTime().Equal(on(2, 0)) {
		t.Errorf("seen = %v to %v, want the total's times", c.GetFirstSeenTime(), c.GetLastSeenTime())
	}
	got := c.GetOldBrowserSdk().GetVersions()
	if len(got) != maxRows {
		t.Fatalf("%d versions, want the first %d", len(got), maxRows)
	}
	if v := got[0].GetVersion(); v != "0.0.2"+strings.Repeat("9", maxVersionRunes-5) {
		t.Errorf("version = %q, want its NUL removed and cut to %d characters", v, maxVersionRunes)
	}
}

func TestEmailAddressCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		most int64
		want healthv1.TrackingCheckState
	}{
		{"none", 0, ok},
		{"one address a place", 1, info},
		{"people's addresses", 2, warn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := emailAddressCheck(addressReads{most: tc.most}).GetState(); got != tc.want {
				t.Errorf("state = %v, want %v", got, tc.want)
			}
		})
	}

	property := healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_PROPERTY
	var places []addressPlace
	for i := range maxRows + 1 {
		places = append(places, addressPlace{kind: property, propertyName: fmt.Sprintf("p%d", i), addresses: 1, events: 9})
	}
	places[0].propertyName = "email\x00" + strings.Repeat("n", 200)
	// A click's text has no property name, whatever the read gave.
	places[1] = addressPlace{kind: healthv1.EmailAddressPlaceKind_EMAIL_ADDRESS_PLACE_KIND_CLICK_TEXT, propertyName: "text", addresses: 1, events: 9}
	c := emailAddressCheck(addressReads{places: places, all: found{events: 181, first: on(1, 0), last: on(3, 0)}, most: 1})
	if c.GetEventCount() != 181 {
		t.Errorf("count = %d, want every event's 181", c.GetEventCount())
	}
	if !c.GetFirstSeenTime().AsTime().Equal(on(1, 0)) || !c.GetLastSeenTime().AsTime().Equal(on(3, 0)) {
		t.Errorf("seen = %v to %v, want the total's times", c.GetFirstSeenTime(), c.GetLastSeenTime())
	}
	got := c.GetEmailAddresses().GetPlaces()
	if len(got) != maxRows {
		t.Fatalf("%d places, want the first %d", len(got), maxRows)
	}
	if name := got[0].GetName(); name != "email"+strings.Repeat("n", maxNameRunes-5) {
		t.Errorf("name = %q, want its NUL removed and cut to %d characters", name, maxNameRunes)
	}
	if name := got[1].GetName(); name != "" {
		t.Errorf("click text name = %q, want none", name)
	}
	if p := got[2]; p.GetName() != "p2" || p.GetAddressCount() != 1 || p.GetEventCount() != 9 {
		t.Errorf("third place = %v, want p2 with 9 events and 1 address", p)
	}
}

func TestClocksAheadCheck(t *testing.T) {
	quiet := day{start: on(1, 0), events: 1000, ahead: 10}
	small := day{start: on(2, 0), events: 50, ahead: 50}
	bad := day{start: on(3, 0), events: 200, ahead: 20}
	for _, tc := range []struct {
		name      string
		reads     aheadReads
		want      healthv1.TrackingCheckState
		worst     time.Time
		share     float64
		checked   int64
		hasWorst  bool
		aheadSeen int64
	}{
		{"none ahead", aheadReads{days: []day{{start: on(1, 0), events: 500}}}, ok, time.Time{}, 0, 500, false, 0},
		{"a few ahead", aheadReads{days: []day{quiet}, ahead: found{events: 10, first: on(1, 1), last: on(1, 2)}},
			info, on(1, 0), 0.01, 1000, true, 10},
		{"a small day isn't judged", aheadReads{days: []day{quiet, small, bad}, ahead: found{events: 80, first: on(1, 1), last: on(3, 2)}},
			warn, on(3, 0), 0.1, 1250, true, 80},
		{"only future events", aheadReads{days: []day{{start: on(1, 0), events: 300}}, ahead: found{events: 4, first: on(9, 0), last: on(9, 1)}, future: 4},
			info, time.Time{}, 0, 300, false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := clocksAheadCheck(tc.reads)
			d := c.GetClocksAhead()
			if c.GetState() != tc.want || c.GetEventCount() != tc.aheadSeen || d.GetCheckedEventCount() != tc.checked {
				t.Errorf("state = %v, ahead = %d, checked = %d, want %v, %d, %d",
					c.GetState(), c.GetEventCount(), d.GetCheckedEventCount(), tc.want, tc.aheadSeen, tc.checked)
			}
			if d.HasWorstDayStartTime() != tc.hasWorst {
				t.Fatalf("worst day set = %t, want %t", d.HasWorstDayStartTime(), tc.hasWorst)
			}
			if tc.hasWorst && (!d.GetWorstDayStartTime().AsTime().Equal(tc.worst) || d.GetWorstDayShare() != tc.share) {
				t.Errorf("worst day = %v at %v, want %v at %v", d.GetWorstDayStartTime(), d.GetWorstDayShare(), tc.worst, tc.share)
			}
			if d.GetFutureEventCount() != tc.reads.future {
				t.Errorf("future = %d, want %d", d.GetFutureEventCount(), tc.reads.future)
			}
		})
	}
}

func TestBeforeProjectCheck(t *testing.T) {
	created := on(10, 0)
	if c := beforeProjectCheck(found{}, created); c.GetState() != ok || c.HasFirstSeenTime() {
		t.Errorf("none before: check = %v, want OK with no times", c)
	}
	c := beforeProjectCheck(found{events: 3, first: on(1, 0), last: on(2, 0)}, created)
	if c.GetState() != info || c.GetEventCount() != 3 {
		t.Errorf("state = %v, count = %d, want INFO, never WARN, with 3", c.GetState(), c.GetEventCount())
	}
	if got := c.GetBeforeProject().GetProjectCreateTime().AsTime(); !got.Equal(created) {
		t.Errorf("create time = %v, want %v", got, created)
	}
}
