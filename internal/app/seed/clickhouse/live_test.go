package seed

import (
	"sync"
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

// A generator reads back from its project's events who signed up, who subscribed and who tried the Club.
func TestLiveGeneratorRecallsUsers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	store := chStore{ch: ch.Conn}
	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * oneDay) }

	const (
		tried      = "user-00001"
		cameBack   = "user-00002" // which may not have settled the trial, as when a sale's purchase came first
		triedTwice = "user-00003"
		converted  = "user-00004" // the worker stopped before it stored the subscription
		subscribed = "user-00005"
		signedUp   = "user-00006"
		onlyLooked = "user-00007"
		elsewhere  = "user-00008" // in another project
		stranger   = "visitor-1"  // anyone can send events with the project's public key
	)
	if err := store.insertEvents(t.Context(), "proj", []event{
		storedTrial(tried, ago(5), "trial-1", "goodest-boy-annual"),
		storedTrial(cameBack, ago(5), "trial-2", "good-boy-monthly"),
		storedEvent(cameBack, "web", "page_view", ago(1), nil),
		storedTrial(triedTwice, ago(9), "trial-3", "good-boy-monthly"),
		storedTrial(triedTwice, ago(2), "trial-4", "very-long-boy-family"),
		storedTrial(converted, ago(5), "trial-5", "good-boy-monthly"),
		storedEvent(converted, "web", "trial_converted", ago(1), nil),
		storedEvent(subscribed, "web", "subscription_started", ago(6), nil),
		storedTrial(subscribed, ago(5), "trial-6", "good-boy-monthly"),
		storedEvent(signedUp, "android", "signup", ago(1), nil),
		storedEvent(onlyLooked, "web", "page_view", ago(1), nil),
		storedEvent(stranger, "web", "signup", ago(1), nil),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.insertEvents(t.Context(), "another", []event{
		storedTrial(elsewhere, ago(5), "trial-7", "good-boy-monthly"),
	}); err != nil {
		t.Fatal(err)
	}

	gen := NewLiveGenerator()
	if err := gen.Recall(t.Context(), ch.Conn, "proj"); err != nil {
		t.Fatal(err)
	}
	want := map[string]*userMemory{
		tried:      {trialID: "trial-1", trialStartedAt: ago(5), trialPlanIdx: 2},
		cameBack:   {trialID: "trial-2", trialStartedAt: ago(5), trialPlanIdx: 1},
		triedTwice: {trialID: "trial-4", trialStartedAt: ago(2), trialPlanIdx: 3},
		converted:  {subscribed: true},
		subscribed: {subscribed: true},
		signedUp:   {signedUp: true},
	}
	if diff := cmp.Diff(want, gen.f.memories, cmp.AllowUnexported(userMemory{})); diff != "" {
		t.Errorf("remembered (-want +got):\n%s", diff)
	}
}

// A trial takes at least 3 days to settle, so it has to outlive the worker that started it, and end the same way
// however often the worker restarts.
func TestTrialsConvertAfterARestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ch := testutil.SetupClickHouse(t)
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC) // no sale, whose purchases can come before a trial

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
	var web deviceProfile
	for _, d := range deviceProfiles {
		if d.platform == "web" {
			web = d
		}
	}

	restart := func() map[string]bool { // who subscribes at their next visit
		gen := NewLiveGenerator()
		if err := gen.Recall(t.Context(), ch.Conn, "proj"); err != nil {
			t.Fatal(err)
		}
		subscribers := map[string]bool{}
		for _, u := range members {
			jd := gen.f.journeyFor(u, web, now)
			for _, e := range buildSession(u, web, jd, now, now.Add(time.Hour), gen.f.memory(u), 0) {
				switch e.kind {
				case "trial_converted":
					if id := e.customProperties["trialId"]; id != "trial-of-"+u.id {
						t.Errorf("%s converted %v, not the trial it had", u.id, id)
					}
				case "subscription_started":
					subscribers[u.id] = true
					if plan := e.customProperties["planId"]; plan != "very-long-boy-family" {
						t.Errorf("%s subscribed to %v, not its trial's plan", u.id, plan)
					}
				}
			}
		}
		return subscribers
	}
	first := restart()
	if n := len(first); n < 90 || n > 180 {
		t.Errorf("%d trials from before the restart gave %d subscriptions, want about 135", len(members), n)
	}
	if diff := cmp.Diff(first, restart()); diff != "" {
		t.Errorf("another restart ended the trials differently (-first +second):\n%s", diff)
	}
}

// TestLiveGeneratorSideBySide is for the race detector: the worker plays visitors, robots and crawlers at the same time.
func TestLiveGeneratorSideBySide(t *testing.T) {
	g := NewLiveGenerator()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				now := time.Now().UTC()
				if len(g.LiveSession(now)) == 0 || len(g.LiveBotSession(now)) == 0 || LiveCrawlerRequest("proj", now).EventID == "" {
					t.Error("a session or a request without events")
				}
			}
		})
	}
	wg.Wait()
}
