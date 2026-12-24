package seed

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"

	"github.com/pug-sh/pug/internal/testutil"
)

func storedEvent(user, platform, kind string, at time.Time, props map[string]any) event {
	return event{
		eventID:          uuid.NewString(),
		distinctID:       user,
		sessionID:        uuid.NewString(),
		kind:             kind,
		occurTime:        at,
		autoProperties:   map[string]any{"$platform": platform},
		customProperties: props,
	}
}

func storedTrial(user string, at time.Time, id, plan string) event {
	return storedEvent(user, "web", "trial_started", at, map[string]any{"trialId": id, "planId": plan})
}

// A generator reads back from its project's events who signed up, who subscribed, and which trials no web session
// has settled yet.
func TestLiveGeneratorRecallsUsers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	store := chStore{ch: ch.Conn}
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * oneDay) }

	if err := store.insertEvents(t.Context(), "proj", []event{
		storedTrial("only used the app since", ago(5), "trial-1", "goodest-boy-annual"),
		storedEvent("only used the app since", "ios", "app_open", ago(1), nil),
		storedTrial("came back too soon", ago(5), "trial-2", "good-boy-monthly"),
		storedEvent("came back too soon", "web", "page_view", ago(3), nil),
		storedTrial("came back", ago(5), "trial-3", "good-boy-monthly"),
		storedEvent("came back", "web", "page_view", ago(1), nil),
		storedTrial("tried twice", ago(9), "trial-4", "good-boy-monthly"),
		storedTrial("tried twice", ago(2), "trial-5", "very-long-boy-family"),
		storedEvent("subscribed", "web", "subscription_started", ago(6), nil),
		storedTrial("subscribed", ago(5), "trial-6", "good-boy-monthly"),
		storedEvent("signed up", "android", "signup", ago(1), nil),
		storedEvent("only looked", "web", "page_view", ago(1), nil),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.insertEvents(t.Context(), "another", []event{
		storedTrial("elsewhere", ago(5), "trial-7", "good-boy-monthly"),
	}); err != nil {
		t.Fatal(err)
	}

	gen := NewLiveGenerator()
	if err := gen.Recall(t.Context(), ch.Conn, "proj"); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]userMemory{
		"only used the app since": {trialID: "trial-1", trialStartedAt: ago(5), trialPlanIdx: 2},
		"came back too soon":      {trialID: "trial-2", trialStartedAt: ago(5), trialPlanIdx: 1},
		"came back":               {},
		"tried twice":             {trialID: "trial-5", trialStartedAt: ago(2), trialPlanIdx: 3},
		"subscribed":              {subscribed: true},
		"signed up":               {signedUp: true},
		"only looked":             {},
		"elsewhere":               {},
	} {
		var got userMemory
		if m := gen.f.memories[user]; m != nil {
			got = *m
		}
		if diff := cmp.Diff(want, got, cmp.AllowUnexported(userMemory{})); diff != "" {
			t.Errorf("%s (-want +got):\n%s", user, diff)
		}
	}
}

// A trial takes at least 3 days to settle, so it has to outlive the worker that started it.
func TestTrialsConvertAfterARestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	now := time.Now()

	const trials = 300
	var members []*userProfile
	var events []event
	f := newSessionFactory()
	for i := range f.users {
		if u := &f.users[i]; u.member && u.join.Before(now.Add(-7*oneDay)) && len(members) < trials {
			members = append(members, u)
			events = append(events, storedTrial(u.id, now.Add(-5*oneDay), "trial-of-"+u.id, "very-long-boy-family"))
		}
	}
	if err := (chStore{ch: ch.Conn}).insertEvents(t.Context(), "proj", events); err != nil {
		t.Fatal(err)
	}

	gen := NewLiveGenerator()
	if err := gen.Recall(t.Context(), ch.Conn, "proj"); err != nil {
		t.Fatal(err)
	}
	var web deviceProfile
	for _, d := range deviceProfiles {
		if d.platform == "web" {
			web = d
		}
	}
	subscriptions := 0
	for _, u := range members {
		jd := gen.f.journeyFor(u, web, now)
		for _, e := range buildSession(u, web, jd, now, now.Add(time.Hour), gen.f.memory(u), 0) {
			switch e.kind {
			case "trial_converted":
				if id := e.customProperties["trialId"]; id != "trial-of-"+u.id {
					t.Errorf("%s converted %v, not the trial it had", u.id, id)
				}
			case "subscription_started":
				subscriptions++
				if plan := e.customProperties["planId"]; plan != "very-long-boy-family" {
					t.Errorf("%s subscribed to %v, not its trial's plan", u.id, plan)
				}
			}
		}
	}
	if subscriptions < 90 || subscriptions > 180 {
		t.Errorf("%d trials from before the restart gave %d subscriptions, want about 135", len(members), subscriptions)
	}
}
