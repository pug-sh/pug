package selfanalytics

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

// The counters are made when the package loads and count for the first provider that is set.
var testMeterReader = sdkmetric.NewManualReader()

func installTestMeterProvider() {
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(testMeterReader)))
}

// dropped is how many events were dropped so far for this reason.
func dropped(t *testing.T, reason string) int64 {
	t.Helper()
	var all metricdata.ResourceMetrics
	if err := testMeterReader.Collect(context.Background(), &all); err != nil {
		t.Fatal(err)
	}
	for _, scope := range all.ScopeMetrics {
		for _, m := range scope.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != "self_analytics.events_dropped_total" || !ok {
				continue
			}
			for _, p := range sum.DataPoints {
				if v, _ := p.Attributes.Value(attribute.Key("reason")); v.AsString() == reason {
					return p.Value
				}
			}
		}
	}
	return 0
}

func signedIn(method string) proto.Message {
	return commoneventsv1.SigninProperties_builder{Method: &method}.Build()
}

func TestSender(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	org, empty, demo := f.newOrg(day(1)), f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, f.newCustomer("cy@example.com", day(1)), member, day(1))
	f.join(org, bo, admin, day(3))
	f.join(org, ada, admin, day(2))
	f.join(empty, bo, member, day(1))
	demoUser := f.newCustomer(strings.ToUpper(coreauth.DemoUserEmail), day(1))
	f.join(demo, demoUser, admin, day(1))
	f.join(demo, ada, admin, day(2)) // a colleague, who doesn't stand for the demo
	dee, dees := f.newCustomer("dee@example.com", day(1)), f.newOrg(day(1))
	f.join(dees, dee, admin, day(1))
	f.join(dees, ada, admin, day(2))
	f.optOut(dee)
	eve := f.newCustomer("eve@example.com", day(1))
	f.exec("update customers set analytics_opt_in_time = $1 where id = $2", day(2), eve)

	start, invalid := time.Now(), dropped(t, "invalid")
	s := NewSender(Config{ProjectID: f.project}, f.js, f.pg)
	s.Send(t.Context(), bo, signedIn("bo"))
	s.SendForOrg(t.Context(), org, signedIn("the first admin"))
	s.Send(t.Context(), demoUser, signedIn("the demo"))
	s.SendForOrg(t.Context(), demo, signedIn("the demo's organization"))
	s.SendForOrg(t.Context(), empty, signedIn("an organization without an admin"))
	s.Send(t.Context(), dee, signedIn("somebody who opted out"))
	s.SendForOrg(t.Context(), dees, signedIn("the organization of somebody who opted out"))
	s.waiting <- call{about: subject{customerID: eve}, kind: "signin", at: day(1)} // which waited since before she opted in again
	s.Send(t.Context(), eve, signedIn("somebody who is in again"))
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	s.Close(stopped) // a server that stops has a canceled context, and what waits still goes out

	if n := dropped(t, "invalid") - invalid; n != 0 {
		t.Errorf("%d events were counted as invalid, though there is only nobody to tell of", n)
	}
	got := f.queued()
	want := []struct{ customer, method string }{{bo, "bo"}, {ada, "the first admin"}, {eve, "somebody who is in again"}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, e := range got {
		id, err := uuid.Parse(e.GetEventId())
		if err != nil || id.Version() != 7 {
			t.Errorf("the id %s is no new one", e.GetEventId())
		}
		if e.GetKind() != "signin" || e.GetDistinctId() != want[i].customer || e.GetCustomProperties()["method"].GetStringValue() != want[i].method {
			t.Errorf("event %d is %v, want %v", i, e, want[i])
		}
		if at := e.GetOccurTime().AsTime(); at.Before(start) || at.After(time.Now()) {
			t.Errorf("event %d is from %s, want the time of the call", i, at)
		}
	}
}

// What the sender can't send is gone and counted, and the next event has its chance.
func TestSenderFails(t *testing.T) {
	f := newFixture(t)
	ada := f.newCustomer("ada@example.com", day(1))
	stream, err := f.js.Stream(t.Context(), "events")
	if err != nil {
		t.Fatal(err)
	}
	config := stream.CachedInfo().Config
	if err := f.js.DeleteStream(t.Context(), "events"); err != nil {
		t.Fatal(err)
	}
	before := dropped(t, "queue")
	s := NewSender(Config{ProjectID: f.project}, f.js, f.pg)
	s.Send(t.Context(), ada, signedIn("lost"))
	for deadline := time.Now().Add(20 * time.Second); dropped(t, "queue") == before; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("an event that the queue didn't take wasn't counted")
		}
	}
	if _, err := f.js.CreateStream(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	s.Send(t.Context(), ada, signedIn("sent"))
	s.Close(t.Context())
	if got := f.queued(); len(got) != 1 || got[0].GetCustomProperties()["method"].GetStringValue() != "sent" {
		t.Errorf("got %v, want the second event alone", got)
	}
}

func TestSenderOff(t *testing.T) {
	s := NewSender(Config{}, nil, nil)
	if s != nil {
		t.Error("there is a sender without a project to send to")
	}
	s.Send(t.Context(), "c", signedIn("email"))
	s.SendForOrg(t.Context(), "o", signedIn("email"))
	s.Close(t.Context())
}

// Whoever calls the sender goes on at once, also while nobody takes events out of its memory.
func TestSenderNeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		full, invalid := dropped(t, "full"), dropped(t, "invalid")
		s := &Sender{waiting: make(chan call, 2), done: make(chan struct{})}
		start := time.Now()
		for range 5 {
			s.Send(t.Context(), "c", signedIn("email"))
		}
		s.Send(t.Context(), "c", &commoneventsv1.SubscriptionStartedProperties{}) // lacks what the contract requires
		if len(s.waiting) != 2 || time.Since(start) != 0 {
			t.Errorf("%d events wait after %s, want the first 2 at once", len(s.waiting), time.Since(start))
		}
		if got := dropped(t, "full") - full; got != 3 {
			t.Errorf("%d events were counted as one too many, want 3", got)
		}
		if got := dropped(t, "invalid") - invalid; got != 1 {
			t.Errorf("%d events were counted as invalid, want 1", got)
		}
		s.Close(t.Context()) // a server has to stop, whatever happens
		if waited := time.Since(start); waited != timeout {
			t.Errorf("closing took %s, want %s", waited, timeout)
		}
	})
}
