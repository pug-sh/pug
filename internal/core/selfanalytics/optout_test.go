package selfanalytics

import (
	"errors"
	"slices"
	"testing"
)

// optOut and optIn do what the commands of `pug customers` do.
func (f *fixture) optOut(customer string) {
	f.t.Helper()
	f.exec("update customers set analytics_opt_out_time = now(), analytics_opt_out_actor = 'ops' where id = $1", customer)
}

func (f *fixture) optIn(customer string) {
	f.t.Helper()
	f.exec("update customers set analytics_opt_out_time = null, analytics_opt_out_actor = null where id = $1", customer)
}

// Nothing is told of whoever opted out: not what waited then, not what no pass had seen, and not what came later. Taking it back
// changes nothing about all that.
func TestOptedOut(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	org := f.newOrg(day(1))
	f.join(org, ada, admin, day(1))
	f.join(org, bo, admin, day(2)) // who doesn't take Ada's place
	s := f.service()
	pass := func(want int, reports ...report) {
		t.Helper()
		err := errors.Join(s.store(t.Context(), reports), s.signups(t.Context()), s.subscriptions(t.Context()))
		sent, errSend := s.send(t.Context())
		if err := errors.Join(err, errSend); err != nil || sent != want {
			t.Errorf("sent %d events, %v; want %d", sent, err, want)
		}
	}
	chart := func(about subject, key string) report {
		return report{about: about, kind: "first_insight_created", key: key, at: day(3)}
	}

	if err := s.store(t.Context(), []report{chart(subject{customerID: ada}, "waited"), chart(subject{customerID: bo}, "bo's")}); err != nil {
		t.Fatal(err)
	}
	f.optOut(ada)
	f.newSubscription(org, day(4))
	later := chart(subject{orgID: org}, "later")
	pass(2, later) // Bo's chart and sign-up
	if rows, waiting, contents := f.outbox(); rows != 6 || waiting != 0 || contents != 0 {
		t.Errorf("%d rows, %d wait, %d have content; want 6 marks, two about Bo and four about Ada", rows, waiting, contents)
	}
	f.optIn(ada)
	pass(0, later)
	pass(1, chart(subject{orgID: org}, "after that"))

	var got []string
	for _, e := range f.queued() {
		who := map[string]string{ada: "Ada", bo: "Bo"}[e.GetDistinctId()]
		got = append(got, who+": "+e.GetKind())
	}
	slices.Sort(got)
	if want := []string{"Ada: first_insight_created", "Bo: first_insight_created", "Bo: signup"}; !slices.Equal(got, want) {
		t.Errorf("the queue has %q, want %q", got, want)
	}
}
