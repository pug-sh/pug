package selfanalytics

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	corecustomers "github.com/pug-sh/pug/internal/core/customers"
	coreorgs "github.com/pug-sh/pug/internal/core/orgs"
)

// optOut and optIn do what the commands of `pug customers` do.
func (f *fixture) optOut(customer string) {
	f.t.Helper()
	if _, err := corecustomers.NewService(f.pg).OptOutOfAnalytics(f.t.Context(), f.email(customer), "ops"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) optIn(customer string) {
	f.t.Helper()
	if _, err := corecustomers.NewService(f.pg).OptInToAnalytics(f.t.Context(), f.email(customer)); err != nil {
		f.t.Fatal(err)
	}
}

// now is the time by the clock that an opt-in goes by.
func (f *fixture) now() (now time.Time) {
	f.t.Helper()
	if err := f.pg.QueryRow(f.t.Context(), "select clock_timestamp()").Scan(&now); err != nil {
		f.t.Fatal(err)
	}
	return now
}

func (f *fixture) email(customer string) (email string) {
	f.t.Helper()
	if err := f.pg.QueryRow(f.t.Context(), "select email from customers where id = $1", customer).Scan(&email); err != nil {
		f.t.Fatal(err)
	}
	return email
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
	after := chart(subject{orgID: org}, "after that")
	after.at = f.now()
	pass(1, after)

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

// Whoever opts in again is told of from then on, and only from then on, even if no pass ran while they were out.
func TestOptedInAgain(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	s := f.service()
	chart := func(customer, key string) report {
		return report{about: subject{customerID: customer}, kind: "first_insight_created", key: key, at: f.now()}
	}
	unseen := []report{chart(ada, "before")}
	if err := s.store(t.Context(), []report{chart(ada, "waited"), chart(bo, "bo's")}); err != nil {
		t.Fatal(err)
	}
	f.optOut(ada)
	unseen = append(unseen, chart(ada, "during"))
	f.optIn(ada)
	unseen = append(unseen, chart(ada, "in between"))
	f.optOut(ada)
	unseen = append(unseen, chart(ada, "during the second time"))
	f.optIn(ada)
	f.optIn(bo) // who never opted out
	want := []string{eventID("first_insight_created", "bo's").String(), eventID("first_insight_created", "after").String()}
	if err := s.store(t.Context(), append(unseen, chart(ada, "after"))); err != nil {
		t.Fatal(err)
	}
	if sent, err := s.send(t.Context()); err != nil || sent != len(want) {
		t.Errorf("sent %d events, %v; want %d", sent, err, len(want))
	}
	var got []string
	for _, e := range f.queued() {
		got = append(got, e.GetEventId())
	}
	if !slices.Equal(got, want) {
		t.Errorf("the queue has %q, want %q: Bo's, and what Ada did once she was in for good", got, want)
	}
	if rows, waiting, contents := f.outbox(); rows != 7 || waiting != 0 || contents != 0 {
		t.Errorf("%d rows, %d wait, %d have content; want 7 marks", rows, waiting, contents)
	}
}

// Pug only notices that a role or a subscription is another one than before, and that can be after an opt-in though it wasn't then.
func TestNoticedAfterOptIn(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	org, other := f.newOrg(day(1)), f.newOrg(day(1))
	f.join(org, ada, admin, day(1)) // of whom its subscription is told
	f.join(other, bo, admin, day(1))
	f.join(other, ada, member, day(2)) // whose role Bo changes
	subscription, orgs, s := f.newSubscription(org, day(2)), coreorgs.NewService(f.pg, f.pg, nil), f.service()
	change := func(role coreorgs.Role, status string) {
		t.Helper()
		if _, err := orgs.UpdateMemberRole(t.Context(), other, ada, role); err != nil {
			t.Fatal(err)
		}
		f.exec("update billing_subscriptions set status = $1 where id = $2", status, subscription)
	}
	look := func(s *Service) error {
		t.Helper()
		f.exec("update billing_subscriptions set provider_updated_at = now()") // as the reconcile job does on every run
		return errors.Join(s.roleChanges(t.Context()), s.subscriptions(t.Context()))
	}
	// pass looks, sends what waits then, and wants it to be events of these kinds.
	pass := func(when string, want ...string) {
		t.Helper()
		if err := look(s); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range f.waiting() {
			got = append(got, e.GetKind())
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: told of %q, want %q", when, got, want)
		}
		if _, err := s.send(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	pass("the first look", "subscription_started")
	f.optOut(ada)
	change(coreorgs.RoleViewer, "cancelled")
	f.optIn(ada)
	f.exec("alter table self_analytics_subscriptions add constraint broken check (status <> 'cancelled') not valid")
	if err := look(s); err == nil {
		t.Error("a look went through that couldn't store what it saw of the subscription")
	}
	f.exec("alter table self_analytics_subscriptions drop constraint broken")
	pass("both changed while she was out")
	if rows, _, contents := f.outbox(); rows != 3 || contents != 0 {
		t.Errorf("%d rows, %d have content; want 3 marks, two of them without ever having had any", rows, contents)
	}
	change(coreorgs.RoleMember, "active")
	pass("both changed since", "subscription_resumed", "workspace_role_changed")

	f.optOut(ada)
	change(coreorgs.RoleViewer, "paused")
	f.optIn(ada)
	elsewhere := f.service()
	elsewhere.projectID = f.newProject(org, day(1))
	if err := look(elsewhere); err != nil {
		t.Fatal(err)
	}
	pass("both changed while she was out, and only another project's look went through since")

	f.exec("delete from cron_state")
	change(coreorgs.RoleMember, "active")
	pass("no look has gone through yet, only parts of one")
	change(coreorgs.RoleViewer, "paused")
	pass("both changed since that one", "subscription_paused", "workspace_role_changed")
}

// interrupted is a queue that does something else each time it has taken a batch.
type interrupted struct {
	jetstream.JetStream
	after func()
}

func (i interrupted) Publish(ctx context.Context, subject string, data []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	ack, err := i.JetStream.Publish(ctx, subject, data, opts...)
	i.after()
	return ack, err
}

// The first pass can take long, and somebody can opt out while it sends. The next page is without them.
func TestOptOutWhileSending(t *testing.T) {
	f := newFixture(t)
	ada, bo := f.newCustomer("ada@example.com", day(1)), f.newCustomer("bo@example.com", day(1))
	reports := []report{{about: subject{customerID: ada}, kind: "first_insight_created", key: "last", at: day(3)}}
	for i := range 500 { // a page, whose keys all come before that one
		reports = append(reports, report{about: subject{customerID: bo}, kind: "first_insight_created", key: strconv.Itoa(i), at: day(3)})
	}
	f.js = interrupted{f.js, func() { f.optOut(ada) }}
	s := f.service()
	if err := s.store(t.Context(), reports); err != nil {
		t.Fatal(err)
	}
	if sent, err := s.send(t.Context()); err != nil || sent != 500 {
		t.Errorf("sent %d events, %v; want the 500 of the first page", sent, err)
	}
	for _, e := range f.queued() {
		if e.GetDistinctId() == ada {
			t.Errorf("Ada opted out before the second page, and the queue has %v", e)
		}
	}
	if _, waiting, contents := f.outbox(); waiting != 0 || contents != 0 {
		t.Errorf("%d events wait and %d have content, want none", waiting, contents)
	}
}
