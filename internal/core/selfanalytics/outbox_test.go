package selfanalytics

import (
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
)

// outbox counts the rows, those that wait, and those that hold an event's content.
func (f *fixture) outbox() (rows, waiting, contents int) {
	f.t.Helper()
	if err := f.pg.QueryRow(f.t.Context(), "select count(*), count(*) filter (where sent_time is null), count(event) from self_analytics_events").
		Scan(&rows, &waiting, &contents); err != nil {
		f.t.Fatal(err)
	}
	return rows, waiting, contents
}

func TestOutbox(t *testing.T) {
	f := newFixture(t)
	ada := f.newCustomer("ada@example.com", day(1))
	org, empty := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	reports := []report{
		{about: subject{orgID: org}, kind: "first_insight_created", key: "p1", at: day(3), extra: props{"chartCount": number(7)}},
		{about: subject{customerID: ada}, key: ada, at: day(2), event: commoneventsv1.SignupProperties_builder{Method: new("email")}.Build(), extra: props{"workspaceId": text(org)}},
		{about: subject{orgID: empty}, kind: "first_insight_created", key: "p2", at: day(3)},
	}
	for _, email := range []string{coreauth.DemoUserEmail, coreauth.DemoViewerEmail, coreauth.DemoAdminEmail} {
		id := f.newCustomer(email, day(1))
		reports = append(reports, report{about: subject{customerID: id}, kind: "first_insight_created", key: id, at: day(2)})
	}
	s := f.service()
	for range 2 { // whoever is told already isn't told again
		if err := s.store(t.Context(), reports); err != nil {
			t.Fatal(err)
		}
	}
	if rows, waiting, contents := f.outbox(); rows != 2 || waiting != 2 || contents != 2 { // without the demo and the empty organization
		t.Fatalf("%d rows, %d wait, %d have content; want 2 of each", rows, waiting, contents)
	}
	for _, want := range []int{2, 0} {
		if sent, err := s.send(t.Context()); err != nil || sent != want {
			t.Fatalf("sent %d events, %v; want %d", sent, err, want)
		}
	}
	got := f.queued()
	if len(got) != 2 {
		t.Fatalf("got %v, want 2 events", got)
	}
	signup, chart := got[0], got[1]
	if signup.GetKind() != "signup" || signup.GetDistinctId() != ada || !signup.GetOccurTime().AsTime().Equal(day(2)) || signup.GetEventId() != eventID("signup", ada).String() {
		t.Errorf("got %v, want Ada's sign-up", signup)
	}
	if p := signup.GetCustomProperties(); len(p) != 2 || p["method"].GetStringValue() != "email" || p["workspaceId"].GetStringValue() != org {
		t.Errorf("the sign-up has %v", p)
	}
	if chart.GetKind() != "first_insight_created" || chart.GetDistinctId() != ada || chart.GetCustomProperties()["chartCount"].GetIntValue() != 7 {
		t.Errorf("got %v, want the first chart", chart)
	}
	if rows, waiting, contents := f.outbox(); rows != 2 || waiting != 0 || contents != 0 {
		t.Errorf("%d rows, %d wait, %d have content; want 2 marks without content", rows, waiting, contents)
	}
}

// A run that stops halfway goes on where it was, and what it sent without noting it goes out unchanged.
func TestOutboxAfterAFailure(t *testing.T) {
	f := newFixture(t)
	ada := f.newCustomer("ada@example.com", day(1))
	s := f.service()
	if err := s.store(t.Context(), []report{{about: subject{customerID: ada}, kind: "first_insight_created", key: "p1", at: day(3)}}); err != nil {
		t.Fatal(err)
	}
	stream, err := f.js.Stream(t.Context(), "events")
	if err != nil {
		t.Fatal(err)
	}
	config := stream.CachedInfo().Config
	if err := f.js.DeleteStream(t.Context(), "events"); err != nil {
		t.Fatal(err)
	}
	if sent, err := s.send(t.Context()); sent != 0 || !errors.Is(err, jetstream.ErrNoStreamResponse) {
		t.Errorf("without a queue, it sent %d events and failed with %v", sent, err)
	}
	if _, waiting, contents := f.outbox(); waiting != 1 || contents != 1 {
		t.Fatalf("%d events wait and %d have content, want the one that wasn't sent", waiting, contents)
	}
	if _, err := f.js.CreateStream(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	unsent := `update self_analytics_events set sent_time = null, event = $1`
	var content []byte
	if err := f.pg.QueryRow(t.Context(), "select event from self_analytics_events").Scan(&content); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.exec(unsent, content)
		if _, err := s.send(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.queued(); len(got) != 1 { // the queue knows the batch by its events
		t.Errorf("the queue has %v, want the event once", got)
	}
}

// One event that can't be built doesn't keep the others back, and it doesn't go unnoticed.
func TestStoreRefusesABrokenEvent(t *testing.T) {
	f := newFixture(t)
	ada := f.newCustomer("ada@example.com", day(1))
	about := subject{customerID: ada}
	s := f.service()
	err := s.store(t.Context(), []report{
		{about: about, kind: "first_insight_created", key: "p1", at: day(3), extra: props{"a": text(strings.Repeat("a", 1025))}},
		{about: about, key: "s1", at: day(3), event: &commoneventsv1.SubscriptionStartedProperties{}},
		{about: about, kind: "first_insight_created", key: "p2", at: day(3)},
	})
	if err == nil || !strings.Contains(err.Error(), "p1") || !strings.Contains(err.Error(), "s1") {
		t.Errorf("err = %v, want both broken events named", err)
	}
	if rows, _, _ := f.outbox(); rows != 1 {
		t.Errorf("%d events were stored, want the good one", rows)
	}
}

// A deleted account takes its events along, those that wait included, and so does a deleted project.
func TestOutboxForgets(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	s := f.service()
	if err := s.store(t.Context(), []report{
		{about: subject{customerID: ada}, kind: "first_insight_created", key: "p1", at: day(3)},
		{about: subject{customerID: bo}, kind: "first_insight_created", key: "p2", at: day(3)},
	}); err != nil {
		t.Fatal(err)
	}
	f.exec("delete from customers where id = $1", ada)
	if rows, _, _ := f.outbox(); rows != 1 {
		t.Errorf("%d events are left after Ada's account was deleted, want Bo's", rows)
	}
	f.exec("delete from projects where id = $1", f.project)
	if rows, _, _ := f.outbox(); rows != 0 {
		t.Errorf("%d events are left without the project that gets them", rows)
	}
}
