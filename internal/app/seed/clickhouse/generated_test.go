package seed

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// generatedEvents is a sample of what the seed and the demo worker write,
// by source: every journey on every device, with and without an AI referral,
// so no step depends on the draw; the backfill's own draw, which adds bot
// crawls and the sessions only a user's history leads to, such as a trial
// converting; a day of AI visits and of crawler requests; the live stream's
// sessions, bot sessions and crawler requests; and three cycles of the script.
// Checking all of it takes longer than making it, so the sample has the first
// few events of each kind with the same properties. The tests share it, and
// none may change it.
func generatedEvents(t *testing.T) map[string][]event {
	t.Helper()
	sources, err := generatedOnce()
	if err != nil {
		t.Fatal(err)
	}
	for name, events := range sources {
		if len(events) == 0 {
			t.Fatalf("%s: no events generated", name)
		}
	}
	return sources
}

var generatedOnce = sync.OnceValues(func() (map[string][]event, error) {
	f, sessions := backfillOnce()
	end := testNow
	dayStart := utcDay(end).Add(-oneDay)
	sources := map[string][]event{}

	for _, prof := range deviceProfiles {
		journeys := append([]journeyDef{webSignupJourney}, webJourneys...)
		if isApp(prof.platform) {
			journeys = append([]journeyDef{appInstallJourney}, appJourneys...)
		}
		u := f.users[0]
		u.member = true
		u.devices = []deviceProfile{prof}
		for _, jd := range journeys {
			for _, aiShare := range []float64{0, 1} {
				sources["journeys"] = append(sources["journeys"], buildSession(&u, prof, jd, dayStart, end, f.memory(&u), aiShare)...)
			}
		}
	}
	sources["backfill"] = slices.Concat(sessions...)
	sources["AI visits"] = f.aiVisitsOn(context.Background(), dayStart, dayStart.Add(oneDay), 2000, everyNthUser(3))
	sources["crawler requests"] = crawlerDay("proj", dayStart, dayStart.Add(oneDay), time.Time{})

	g := NewLiveGenerator()
	for range 200 {
		live := g.LiveSession(end)
		live = append(live, g.LiveBotSession(end)...)
		live = append(live, LiveCrawlerRequest("proj", end))
		for _, e := range live {
			sources["live"] = append(sources["live"], stored(e))
		}
	}

	script, err := eventsOnce()
	if err != nil {
		return nil, err
	}
	for _, e := range script.Events {
		sources["script"] = append(sources["script"], stored(e))
	}

	for name, events := range sources {
		alike := map[string]int{}
		sources[name] = slices.DeleteFunc(events, func(e event) bool {
			has := e.kind + ": " + strings.Join(slices.Sorted(maps.Keys(e.autoProperties)), " ") + ", " + strings.Join(slices.Sorted(maps.Keys(e.customProperties)), " ")
			alike[has]++
			return alike[has] > 3
		})
	}
	return sources, nil
})

// backfillOnce is 8,000 sessions the way the backfill draws them, and the
// factory whose users they are of. Drawing them takes seconds with -race and
// coverage, so the tests share them, and none may change them.
var backfillOnce = sync.OnceValues(func() (*sessionFactory, [][]event) {
	f, sessions := newSessionFactory(), make([][]event, 8000)
	for i := range sessions {
		sessions[i] = f.session(context.Background(), backfillFrom(testNow), testNow)
	}
	return f, sessions
})

func stored(e LiveEvent) event {
	return event{
		eventID:          e.EventID,
		distinctID:       e.DistinctID,
		sessionID:        e.SessionID,
		kind:             e.Kind,
		occurTime:        e.OccurTime,
		autoProperties:   e.AutoProperties,
		customProperties: e.CustomProperties,
	}
}
