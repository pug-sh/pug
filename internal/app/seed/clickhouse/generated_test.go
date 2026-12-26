package seed

import (
	"testing"
	"time"
)

// generatedEvents draws a sample of what the seed and the demo worker write,
// by source: every journey on every device, with and without an AI referral,
// so no step depends on the draw; the backfill's own draw, which adds bot
// crawls and the sessions only a user's history leads to, such as a trial
// converting; a day of AI visits and of crawler requests; the live stream's
// sessions, bot sessions and crawler requests; and three cycles of the script,
// with days of each kind.
func generatedEvents(t *testing.T) map[string][]event {
	t.Helper()
	f := newSessionFactory()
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
	for range 3000 {
		sources["backfill"] = append(sources["backfill"], f.session(t.Context(), backfillFrom(end), end)...)
	}
	sources["AI visits"] = f.aiVisitsOn(t.Context(), dayStart, dayStart.Add(oneDay), 2000, everyNthUser(3))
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

	s := testScript(0.02)
	stream := s.From(t.Context(), cycleStart(20)) // cards fail in one of three cycles, the shop is down in the next, and so on
	for _, e := range stream.Until(cycleStart(23)).Events {
		sources["script"] = append(sources["script"], stored(e))
	}

	for name, events := range sources {
		if len(events) == 0 {
			t.Fatalf("%s: no events generated", name)
		}
	}
	return sources
}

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
