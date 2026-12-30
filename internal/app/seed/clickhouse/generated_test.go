package seed

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
)

// generatedEvents is a sample of what the demo's worker writes, by source:
// every journey on every device, with and without an AI referral, so no step
// depends on the draw; and three cycles of the script. Checking all of it takes
// longer than making it, so the sample has the first few events of each kind
// with the same properties. The tests share it, and none may change it.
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
	sources := map[string][]event{}

	w, err := newWorld(testScript(1))
	if err != nil {
		return nil, err
	}
	st := &Stream{w: w}
	for i := range deviceProfiles {
		journeys, links, version := append([]journeyDef{webSignupJourney}, webJourneys...), []*link{{}, {referrer: aiReferrals[0].referrer, source: aiReferrals[0].utmSource}}, ""
		if isApp(deviceProfiles[i].platform) {
			journeys, links, version = append([]journeyDef{appInstallJourney}, appJourneys...), []*link{nil}, "1.0.0"
		}
		for _, j := range journeys {
			for _, from := range links {
				v := visit{day: dayOf(w.script.Start), at: w.script.Start, device: &deviceProfiles[i], version: version, from: from, steps: j.steps, member: true}
				mem := &userMemory{orderID: "ord-1", amount: 10, trialID: "trial-1", planIdx: 1}
				sources["journeys"] = append(sources["journeys"], st.named(fmt.Sprintf("%d/%s/%p", i, j.name, from), w.session(&v, mem))...)
			}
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
