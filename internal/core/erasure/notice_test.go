package erasure

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
)

// publisher records the email jobs a pass publishes. It fails the next fails publishes.
type publisher struct {
	jobs  []*emailworkerv1.EmailJob
	fails int
}

func (p *publisher) Publish(_ context.Context, subject string, data []byte) error {
	if p.fails > 0 {
		p.fails--
		return errors.New("nats is down")
	}
	if subject != natsdeps.MiscEmailJobsSubject {
		return errors.New("published to " + subject)
	}
	job := &emailworkerv1.EmailJob{}
	if err := proto.Unmarshal(data, job); err != nil {
		return err
	}
	p.jobs = append(p.jobs, job)
	return nil
}

// dispatched maps the dispatch id of each job published from the from'th on to its address,
// checking that each tells of notice.
func (p *publisher) dispatched(t *testing.T, from int, notice string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, job := range p.jobs[from:] {
		if got := job.GetErasureNotice().GetNoticeId(); got != notice {
			t.Errorf("job %s tells of notice %q, want %s", job.GetDispatchId(), got, notice)
		}
		out[job.GetDispatchId()] = job.GetErasureNotice().GetEmail()
	}
	return out
}

// member adds a customer to the fixture's org with role, and returns the customer's id. Its
// address is its id at example.com.
func (f *fixture) member(t *testing.T, role string) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, `insert into customers (id, email, display_name, password_hash, picture_uri)
		values ($1, $2, $3, '', '')`, id, id+"@example.com", "Customer "+id)
	f.exec(t, "insert into org_members (org_id, customer_id, role) values ($1, $2, $3)", f.orgID, id, role)
	return id
}

// notice creates a notice for the fixture's org telling of n completed requests, and returns its
// id.
func (f *fixture) notice(t *testing.T, n int) string {
	t.Helper()
	id := xid.New().String()
	f.exec(t, "insert into erasure_notices (id, org_id) values ($1, $2)", id, f.orgID)
	for range n {
		f.exec(t, `insert into compliance_requests (id, project_id, kind, external_id, status, completed_at, notice_id)
			values ($1, $2, 'erase', 'user-1', 'completed', now(), $3)`, xid.New().String(), f.projectID, id)
	}
	return id
}

// sent reads whether notice id is marked sent.
func (f *fixture) sent(t *testing.T, id string) bool {
	t.Helper()
	var sent bool
	if err := f.pg.PgW.QueryRow(t.Context(), "select sent_at is not null from erasure_notices where id = $1", id).Scan(&sent); err != nil {
		t.Fatalf("read notice %s: %v", id, err)
	}
	return sent
}

func TestMailPublishesOneJobPerAdmin(t *testing.T) {
	f := newFixture(t)
	a1 := f.member(t, "ORG_ROLE_ADMIN")
	f.member(t, "ORG_ROLE_MEMBER")
	a2 := f.member(t, "ORG_ROLE_ADMIN")
	id := f.notice(t, 2)

	if err := f.svc.mail(t.Context()); err != nil {
		t.Fatalf("mail: %v", err)
	}

	want := map[string]string{id + ":" + a1: a1 + "@example.com", id + ":" + a2: a2 + "@example.com"}
	if got := f.pub.dispatched(t, 0, id); len(f.pub.jobs) != 2 || !maps.Equal(got, want) {
		t.Errorf("published %d jobs, %v; want one per admin, %v", len(f.pub.jobs), got, want)
	}
	if !f.sent(t, id) {
		t.Errorf("notice not marked sent")
	}

	if err := f.svc.mail(t.Context()); err != nil {
		t.Fatalf("second mail: %v", err)
	}
	if len(f.pub.jobs) != 2 {
		t.Errorf("a second mail published %d more jobs, want none", len(f.pub.jobs)-2)
	}
}

func TestMailSkipsANoticeWithNoRequests(t *testing.T) {
	f := newFixture(t)
	f.member(t, "ORG_ROLE_ADMIN")
	id := f.notice(t, 0)

	if err := f.svc.mail(t.Context()); err != nil {
		t.Fatalf("mail: %v", err)
	}

	if len(f.pub.jobs) != 0 {
		t.Errorf("published %d jobs, want none", len(f.pub.jobs))
	}
	if !f.sent(t, id) {
		t.Errorf("notice not marked sent")
	}
}

func TestMailRetriesAFailedPublish(t *testing.T) {
	f := newFixture(t)
	a1 := f.member(t, "ORG_ROLE_ADMIN")
	a2 := f.member(t, "ORG_ROLE_ADMIN")
	id := f.notice(t, 1)
	f.pub.fails = 1

	if err := f.svc.mail(t.Context()); err == nil || !strings.Contains(err.Error(), id) {
		t.Fatalf("mail = %v, want an error naming notice %s", err, id)
	}
	if f.sent(t, id) {
		t.Fatalf("notice marked sent after a failed publish")
	}
	before := len(f.pub.jobs)

	if err := f.svc.mail(t.Context()); err != nil {
		t.Fatalf("second mail: %v", err)
	}

	want := map[string]string{id + ":" + a1: a1 + "@example.com", id + ":" + a2: a2 + "@example.com"}
	if got := f.pub.dispatched(t, before, id); len(f.pub.jobs)-before != 2 || !maps.Equal(got, want) {
		t.Errorf("the second mail published %d jobs, %v; want both, %v", len(f.pub.jobs)-before, got, want)
	}
	if !f.sent(t, id) {
		t.Errorf("notice not marked sent")
	}
}

// The pass that completes a request mails its org's admins.
func TestPassMailsWhatItCompletes(t *testing.T) {
	f := newFixture(t)
	admin := f.member(t, "ORG_ROLE_ADMIN")
	pid := f.person(t, 1)
	id := f.request(t, text(pid), text("user-1"))
	f.passAt(t, time.Now())
	b := f.outcome(t, id).batchID
	f.waitForDeletes(t)

	f.passAt(t, f.created(t, b).Add(time.Second))

	notice := f.wantCompleted(t, id).noticeID
	want := map[string]string{notice + ":" + admin: admin + "@example.com"}
	if got := f.pub.dispatched(t, 0, notice); !maps.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
}
