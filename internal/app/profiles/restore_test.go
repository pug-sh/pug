package profiles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/dlq"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/erasure/erasuretest"
	natsworker "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestRestore_BringsBackAFirstIdentify(t *testing.T) {
	s := newStack(t)
	s.work(t)
	want(t, "failed, with none", s.failed(t), "Using NATS at some-host:1234.\n\nThe DLQ is empty.\n")

	s.event(t, "anon-1", "view", 2*time.Hour)
	s.event(t, "person-1", "signup", time.Hour)
	accept := s.postgresRefuses(t)
	number := s.identify(t, identity{person: "person-1", anonymous: "anon-1", device: "device-1", traits: map[string]any{"plan": secret, "city": nil}})
	s.settle(t)
	accept()
	s.wantNobody(t, "person-1")
	if got := s.funnel(t, "view", "signup"); !slices.Equal(got, []float64{1, 0}) {
		t.Errorf("the funnel counts %v before the restore, want 1 and 0", got)
	}

	want(t, "failed", s.failed(t), `Using NATS at some-host:1234.

Message  Failed (UTC)         Project               Kind      Tries  Reason
1        2027-01-02 10:03:09  d5k2n8a60mo1c7q9t4vg  identify  1      ERROR: new row for relation "profiles" violates check constraint "refused" (SQLSTATE 23514)

1 message. The first one expires on 2027-02-01.
`)
	out, err := s.failedMessage(t, number)
	if err != nil {
		t.Errorf("FailedMessage: %v", err)
	}
	want(t, "failed 1", out, `Using NATS at some-host:1234.

Message   1
Kind      identify
Project   d5k2n8a60mo1c7q9t4vg
Accepted  2027-01-02 10:03:09 UTC
Failed    2027-01-02 10:03:09 UTC
Tries     1
Reason    ERROR: new row for relation "profiles" violates check constraint "refused" (SQLSTATE 23514)
Traits    city, plan
Links     an anonymous id and a device
`)
	want(t, "dry run", s.dryRun(t), `Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
Dry run: nothing is sent or removed.
The workers are done with everything accepted before 10:03:09 UTC.

Message  Project               Kind      Result    Why
1        d5k2n8a60mo1c7q9t4vg  identify  to store

1 message: 1 to store, 0 stored already, 0 left out, 0 can't be stored.
`)
	s.wantDLQ(t, 1)
	s.wantNobody(t, "person-1")

	want(t, "restore", s.mustRestore(t), `Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
The workers are done with everything accepted before 10:03:09 UTC.

Message  Project               Kind      Result    Why
1        d5k2n8a60mo1c7q9t4vg  identify  to store

1 message: 1 to store, 0 stored already, 0 left out, 0 can't be stored.

1 message is stored now.
1 message removed from the DLQ.
`)
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": secret, "city": nil})
	s.wantOwner(t, "anon-1", "person-1")
	if got := s.funnel(t, "view", "signup"); !slices.Equal(got, []float64{1, 1}) {
		t.Errorf("the funnel counts %v after the restore, want 1 and 1", got)
	}
}

func TestRestore_NeverUndoesANewerChange(t *testing.T) {
	s := newStack(t)
	s.work(t)
	free, pro := map[string]any{"plan": "free"}, map[string]any{"plan": "pro"}

	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free", "city": "Pune"}})
	s.identify(t, identity{person: "person-2", traits: free})
	s.identify(t, identity{person: "person-3", anonymous: "anon-3", traits: free})
	s.settle(t)
	accept()
	s.identify(t, identity{person: "person-1", traits: pro})
	s.identify(t, identity{person: "person-2", traits: pro})
	s.identify(t, identity{person: "person-4", anonymous: "anon-3", traits: free})
	s.settle(t)

	accept = s.clickhouseRefuses(t, "profiles")
	s.identify(t, identity{person: "person-5", traits: free})
	s.settle(t)
	accept()
	s.identify(t, identity{person: "person-5", traits: pro})
	s.settle(t)

	accept = s.clickhouseRefuses(t, "profile_aliases")
	s.identify(t, identity{person: "person-6", anonymous: "anon-6", traits: free})
	s.settle(t)
	accept()
	s.identify(t, identity{person: "person-7", anonymous: "anon-6", traits: free})
	s.settle(t)
	s.wantDLQ(t, 5)

	want(t, "restore", s.mustRestore(t), `Using NATS at some-host:1234, ClickHouse at some-host:1234/pug and Postgres at some-host:1234/pug.
The workers are done with everything accepted before 10:03:09 UTC.

Message  Project               Kind      Result          Why
1        d5k2n8a60mo1c7q9t4vg  identify  to store        1 of 2 traits changed since
2        d5k2n8a60mo1c7q9t4vg  identify  left out        everything in it changed since
3        d5k2n8a60mo1c7q9t4vg  identify  to store        its anonymous id was used again since
13       d5k2n8a60mo1c7q9t4vg  upsert    stored already
19       d5k2n8a60mo1c7q9t4vg  alias     left out        somebody else used the id since

5 messages: 2 to store, 1 stored already, 2 left out, 0 can't be stored.

2 messages are stored now.
5 messages removed from the DLQ.
`)
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "pro", "city": "Pune"})
	s.wantPerson(t, "person-2", pro)
	s.wantPerson(t, "person-3", free)
	s.wantPerson(t, "person-5", pro)
	s.wantOwner(t, "anon-3", "person-4")
	s.wantOwner(t, "anon-6", "person-7")
}

// Both used one anonymous id before the worker got to either, so each identify is older than both aliases.
func TestRestore_LeavesAnAnonymousIDToWhoUsedItLast(t *testing.T) {
	s := newStack(t)
	s.work(t, "upsert", "alias")
	s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: map[string]any{"plan": "free"}})
	s.identify(t, identity{person: "person-2", anonymous: "anon-1", traits: map[string]any{"plan": "free"}})
	accept := s.clickhouseRefuses(t, "profile_aliases")
	s.work(t, "identify")
	s.settle(t)
	accept()

	contains(t, s.mustRestore(t), "somebody else used the id since\n", "\n1 message is stored now.\n2 messages removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	s.wantOwner(t, "anon-1", "person-2")
}

// The app says the same traits again, but not the anonymous id or the device.
func TestRestore_BringsWhatALaterIdentifyDidNotRepeat(t *testing.T) {
	s := newStack(t)
	s.work(t)
	traits := map[string]any{"plan": "free"}
	s.subscribe(t, "device-2", "")
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: traits})
	s.identify(t, identity{person: "person-2", device: "device-2", traits: traits})
	s.identify(t, identity{person: "person-3"}) // says only that they exist
	s.settle(t)
	accept()
	s.identify(t, identity{person: "person-1", traits: traits})
	s.identify(t, identity{person: "person-2", traits: traits})
	s.settle(t)

	contains(t, s.mustRestore(t), "\n3 messages are stored now.\n")
	s.wantDLQ(t, 0)
	s.wantOwner(t, "anon-1", "person-1")
	s.wantDevice(t, "device-2", "person-2")
	s.wantPerson(t, "person-3", map[string]any{})
}

// A message that fails once more gets a later number, but what it says is as old as before.
func TestRestore_KnowsTheAgeOfWhatItSentBefore(t *testing.T) {
	s := newStack(t)
	s.work(t)
	old := identity{person: "person-1", traits: map[string]any{"plan": "free"}}
	accept := s.postgresRefuses(t)
	first := s.identify(t, old)
	s.settle(t)
	accept()
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "pro"}})
	s.settle(t)
	accept = s.postgresRefuses(t)
	again := func() uint64 {
		return s.publish(t, natsworker.ProfileIdentifySubject, old.marshal(t), nats.Header{restoredFrom: {strconv.FormatUint(first, 10)}})
	}
	again()
	s.settle(t)
	accept()

	contains(t, s.mustRestore(t), "\n2 messages: 0 to store, 0 stored already, 2 left out,")
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "pro"})

	// NATS keeps it longer than what came after the first one.
	accept = s.postgresRefuses(t)
	last := again()
	s.settle(t)
	accept()
	if err := s.stream(t, natsworker.ProfilesStream).Purge(t.Context(), jetstream.WithPurgeSequence(last)); err != nil {
		t.Fatalf("purge: %v", err)
	}
	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left a message in the DLQ succeeded:\n%s", out)
	}
	contains(t, out, "can't be stored  NATS no longer knows what came later\n")
	s.wantDLQ(t, 1)
	s.wantPerson(t, "person-1", map[string]any{"plan": "pro"})
}

// What Postgres has goes to ClickHouse once for each person, whatever failed of theirs.
func TestRestore_BringsPeopleToClickHouse(t *testing.T) {
	s := newStack(t)
	s.work(t)
	people, aliases := s.clickhouseRefuses(t, "profiles"), s.clickhouseRefuses(t, "profile_aliases")
	first := s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: map[string]any{"plan": "free", "city": "Pune"}})
	s.settle(t)
	for range 20 {
		s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "pro"}})
	}
	other := s.identify(t, identity{person: "person-2", anonymous: "anon-2", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	people()
	aliases()
	s.wantDLQ(t, 26) // an upsert for each, and that anon-1 and anon-2 are gone, and whose they are

	last := s.last(t)
	contains(t, s.mustRestore(t), "\n26 messages: 26 to store,", "\n26 messages are stored now.\n26 messages removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "pro", "city": "Pune"})
	s.wantPerson(t, "person-2", map[string]any{"plan": "free"})
	s.wantOwner(t, "anon-1", "person-1")
	s.wantOwner(t, "anon-2", "person-2")
	if sent := s.last(t) - last; sent != 6 {
		t.Errorf("it sent %d messages, want 6", sent)
	}
	contains(t, s.dryRun(t, first, other), "\n2 messages: 0 to store, 2 stored already,")
}

// The DLQ has only what came of this identify. By its number, the identify brings all of that.
func TestRestore_TakesAMessageThatIsNotInTheDLQ(t *testing.T) {
	s := newStack(t)
	s.work(t)
	people, aliases := s.clickhouseRefuses(t, "profiles"), s.clickhouseRefuses(t, "profile_aliases")
	traits := map[string]any{"plan": "free"}
	number := s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: traits})
	s.settle(t)
	people()
	aliases()
	s.wantDLQ(t, 3)

	contains(t, s.mustRestore(t, number, number), "\n1 message: 1 to store,", "\n1 message is stored now.\n")
	s.wantPerson(t, "person-1", traits)
	s.wantOwner(t, "anon-1", "person-1")
	contains(t, s.mustRestore(t), " 0 to store, 3 stored already,", "\n3 messages removed from the DLQ.\n")
	s.wantDLQ(t, 0)

	if out, err := s.restore(t, 99); err == nil || !strings.Contains(err.Error(), "NATS has no message 99.") {
		t.Errorf("a number that NATS doesn't have: %v\n%s", err, out)
	}
}

func TestRestore_TakesANumberedMessageOutOfTheDLQ(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	number := s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()

	contains(t, s.mustRestore(t, number), "\n1 message is stored now.\n1 message removed from the DLQ.\n")
	s.wantDLQ(t, 0)
}

func TestRestore_SendsTheChangesOfAPersonOneByOne(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"a": "old", "b": "old"}})
	s.identify(t, identity{person: "person-1", traits: map[string]any{"c": "old"}})
	s.identify(t, identity{person: "person-1", traits: map[string]any{"d": "old"}})
	s.settle(t)
	accept()

	var before uint64
	out, err := s.restoreTo(t, &output{at: " 3 to store,", then: func() {
		s.identify(t, identity{person: "person-1", traits: map[string]any{"b": "new"}})
		s.settle(t)
		before = s.last(t)
	}})
	if err != nil {
		t.Errorf("Restore: %v\n%s", err, out)
	}
	var sent []string
	for n := before + 1; n <= s.last(t); n++ {
		msg, err := s.stream(t, natsworker.ProfilesStream).GetMsg(t.Context(), n)
		if err != nil {
			t.Fatalf("message %d: %v", n, err)
		}
		sent = append(sent, strings.TrimPrefix(msg.Subject, "profiles."))
	}
	if got := strings.Join(sent, " "); got != "identify upsert identify upsert identify upsert" {
		t.Errorf("the workers got %q, want each change only once ClickHouse had the one before", got)
	}
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"a": "old", "b": "new", "c": "old", "d": "old"})
}

func TestRestore_LeavesOut(t *testing.T) {
	s := newStack(t)
	s.work(t)
	gone, foreign := xid.New().String(), xid.New().String()
	s.sql(t, "insert into projects (id, org_id, display_name) select $1, org_id, 'Gone' from projects where id = $2", gone, project)
	s.sql(t, "insert into project_deletions (project_id, requested_by, status) values ($1, 'ops', 'pending')", gone)
	erase := func(who string) string {
		t.Helper()
		id, _, err := s.people.RequestErasureByID(t.Context(), project, who, "ops")
		if err != nil {
			t.Fatalf("ask for an erasure: %v", err)
		}
		return id
	}
	traits := map[string]any{"plan": "free"}
	for _, who := range []string{"person-back", "person-since", "person-open", "person-failed", "person-returned", "anon-gone"} {
		s.event(t, who, "view", time.Hour)
	}
	if got := erasuretest.Settle(t, s.pg, s.db, project, erase("person-back")); got != "completed" {
		t.Fatalf("the erasure is %s", got)
	}

	refused := s.clickhouseRefuses(t, "profiles")
	s.identify(t, identity{person: "person-deleted", traits: traits})
	s.settle(t)
	refused()
	refused = s.postgresRefuses(t)
	s.identify(t, identity{project: gone, person: "person-1", traits: traits})
	s.identify(t, identity{project: foreign, person: "person-1", traits: traits})
	for _, who := range []string{"person-back", "person-since", "person-open", "person-failed", "person-returned"} {
		s.identify(t, identity{person: who, traits: traits})
	}
	s.identify(t, identity{person: "person-8", anonymous: "anon-gone", traits: traits})
	s.settle(t)
	refused()
	for _, who := range []string{"person-since", "person-returned"} {
		if got := erasuretest.Settle(t, s.pg, s.db, project, erase(who)); got != "completed" {
			t.Fatalf("the erasure is %s", got)
		}
	}
	s.identify(t, identity{person: "person-returned", traits: traits})
	s.settle(t)
	failed := erase("person-failed")
	s.sql(t, "update compliance_requests set status = 'failed' where id = $1", failed)
	erase("person-open")
	erase("anon-gone")
	s.sql(t, "update profiles set deletion_time = now() where external_id = 'person-deleted'")
	s.wantDLQ(t, 9)

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left a message in the DLQ succeeded:\n%s", out)
	}
	_, table, _ := strings.Cut(out, "\n\n")
	want(t, "restore", strings.NewReplacer(gone, "deleted-project-0001", foreign, "unknown-project-0001").Replace(table),
		`Message  Project               Kind      Result           Why
2        d5k2n8a60mo1c7q9t4vg  upsert    left out         person deleted
3        deleted-project-0001  identify  left out         project deleted
4        unknown-project-0001  identify  can't be stored  project not in Postgres
5        d5k2n8a60mo1c7q9t4vg  identify  to store
6        d5k2n8a60mo1c7q9t4vg  identify  left out         person erased
7        d5k2n8a60mo1c7q9t4vg  identify  left out         person erased
8        d5k2n8a60mo1c7q9t4vg  identify  left out         person erased
9        d5k2n8a60mo1c7q9t4vg  identify  left out         person erased
10       d5k2n8a60mo1c7q9t4vg  identify  to store         its anonymous id was erased

9 messages: 2 to store, 0 stored already, 6 left out, 1 can't be stored.

2 messages are stored now.
8 messages removed from the DLQ. 1 stays, since it can't be stored: 4.
`)
	s.wantDLQ(t, 1)
	s.wantPerson(t, "person-back", traits)
	s.wantPerson(t, "person-8", traits)
	s.wantPerson(t, "person-returned", traits)
	for _, who := range []string{"person-since", "person-open", "person-failed", "person-deleted"} {
		s.wantNobody(t, who)
	}
	s.wantOwner(t, "anon-gone", "")
}

func TestRestore_LeavesOutTheAnonymousIDsOfErasedPeople(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.event(t, "anon-2", "view", time.Hour)
	people, aliases := s.clickhouseRefuses(t, "profiles"), s.clickhouseRefuses(t, "profile_aliases")
	s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: map[string]any{"plan": "free"}})
	s.identify(t, identity{person: "person-2", anonymous: "anon-2", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	people()
	aliases()
	for _, id := range []string{"person-1", "anon-2"} {
		if _, _, err := s.people.RequestErasureByID(t.Context(), project, id, "ops"); err != nil {
			t.Fatalf("ask for the erasure of %s: %v", id, err)
		}
	}

	contains(t, s.mustRestore(t), "\n6 messages: 2 to store, 0 stored already, 4 left out,")
	s.wantDLQ(t, 0)
}

// An erasure can be asked for after a person was looked up, and before the worker stores them.
func TestRestore_SaysWhomAnErasureMissed(t *testing.T) {
	for _, tt := range []struct {
		name               string
		stopped, completed bool // before the restore looks again
	}{
		{name: "in the same run"},
		{name: "in the next run", stopped: true},
		{name: "in the next run, after the erasure", stopped: true, completed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newStack(t)
			stopWorker := s.work(t, "identify")
			s.work(t, "upsert", "alias")
			s.event(t, "person-1", "view", time.Hour)
			accept := s.postgresRefuses(t)
			s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
			s.settle(t)
			accept()
			stopWorker()

			var request string
			ask := func() {
				t.Helper()
				var err error
				if request, _, err = s.people.RequestErasureByExternalID(t.Context(), project, "person-1", "ops"); err != nil {
					t.Fatalf("ask for an erasure: %v", err)
				}
			}
			erase := func() {
				t.Helper()
				if got := erasuretest.Settle(t, s.pg, s.db, project, request); got != "completed" {
					t.Fatalf("the erasure is %s", got)
				}
			}
			out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
				ctx, stop := context.WithCancel(ctx)
				defer stop()
				c.Accepted = &overtaken{c.Accepted, natsworker.ProfileIdentifySubject, s.last(t), func() {
					ask()
					s.work(t, "identify")
					if tt.stopped {
						s.settle(t)
						stop()
					}
				}}
				return c.Restore(ctx, out, RestoreOptions{})
			})
			if tt.stopped {
				if !errors.Is(err, dlq.ErrStopped) {
					t.Errorf("a stopped restore: got %v, want %v\n%s", err, dlq.ErrStopped, out)
				}
				if tt.completed {
					erase()
				}
				out, err = s.restore(t)
			}
			if err == nil {
				t.Errorf("a restore that found somebody there again succeeded:\n%s", out)
			}
			contains(t, out, "\n1 erasure missed somebody who was stored meanwhile: "+request+".\n")
			s.wantDLQ(t, 0)

			// What it says to do works.
			erase()
			ask()
			erase()
			s.wantNobody(t, "person-1")
		})
	}
}

func TestRestore_StopsWhileTheCauseIsThere(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	for i := range 12 {
		s.identify(t, identity{person: fmt.Sprintf("person-%d", i), traits: map[string]any{"plan": "free"}})
	}
	s.settle(t)

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	_, after, _ := strings.Cut(out, " can't be stored.\n")
	want(t, "restore", after, `
The workers gave up on 10 messages again, in the DLQ as 13, 14, 15, 16, 17, 18, 19, 20, 21, 22 now:
  ERROR: new row for relation "profiles" violates check constraint "refused" (SQLSTATE 23514)
2 others were not sent. Fix the cause, then run this again.
`)
	s.wantDLQ(t, 12)

	accept()
	contains(t, s.mustRestore(t), "\n12 messages are stored now.\n12 messages removed from the DLQ.\n")
	s.wantDLQ(t, 0)
	for i := range 12 {
		s.wantPerson(t, fmt.Sprintf("person-%d", i), map[string]any{"plan": "free"})
	}
}

// Each of these gets to Postgres this time, and to ClickHouse only the time after.
func TestRestore_SaysWhatFailedFurtherOn(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: map[string]any{"plan": "free"}})
	s.identify(t, identity{person: "person-2", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()
	people, aliases := s.clickhouseRefuses(t, "profiles"), s.clickhouseRefuses(t, "profile_aliases")
	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that reached only Postgres succeeded:\n%s", out)
	}
	contains(t, out, "\nThe workers gave up on 2 messages again, in the DLQ as 5, 6, 7, 8 now:\n")
	s.wantDLQ(t, 4)
	people()
	aliases()
	s.mustRestore(t)
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "free"})
	s.wantPerson(t, "person-2", map[string]any{"plan": "free"})
	s.wantOwner(t, "anon-1", "person-1")
}

// stopping stops a restore once it removed something from the DLQ.
type stopping struct {
	jetstream.Stream
	stop func()
}

func (d stopping) DeleteMsg(ctx context.Context, seq uint64) error {
	err := d.Stream.DeleteMsg(ctx, seq)
	d.stop()
	return err
}

func TestRestore_CanBeStoppedAndRunAgain(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	for i := range 12 {
		s.identify(t, identity{person: fmt.Sprintf("person-%d", i), traits: map[string]any{"plan": "free"}})
	}
	s.settle(t)
	accept()

	out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		c.DLQ = stopping{c.DLQ, func() {
			if err := cron.WithLock(t.Context(), s.pg, cron.JobErasure, func(context.Context) error { return nil }); !errors.Is(err, cron.ErrLockHeld) {
				t.Errorf("an erasure pass during a restore: got %v, want %v", err, cron.ErrLockHeld)
			}
			stop()
		}}
		return c.Restore(ctx, out, RestoreOptions{})
	})
	if !errors.Is(err, dlq.ErrStopped) {
		t.Errorf("a stopped restore: got %v, want %v\n%s", err, dlq.ErrStopped, out)
	}
	contains(t, out, "\n10 messages are stored now.\n")

	contains(t, s.mustRestore(t), " 2 to store, ", "\n2 messages are stored now.\n")
	s.wantDLQ(t, 0)
	for i := range 12 {
		s.wantPerson(t, fmt.Sprintf("person-%d", i), map[string]any{"plan": "free"})
	}
}

func TestRestore_GoesOnWithoutSomebodyTooLargeForNATS(t *testing.T) {
	s := newStack(t)
	s.work(t)
	half := strings.Repeat("x", 600<<10)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"a": half}})
	s.settle(t)
	accept := s.postgresRefuses(t)
	large := s.identify(t, identity{person: "person-1", traits: map[string]any{"b": half}})
	s.identify(t, identity{person: "person-2", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left a message in the DLQ succeeded:\n%s", out)
	}
	contains(t, out, "can't be stored  the person has more than 1 MB of traits, which NATS refuses\n",
		fmt.Sprintf("\n1 message is stored now.\n1 message removed from the DLQ. 1 stays, since it can't be stored: %d.\n", large))
	s.wantDLQ(t, 1)
	s.wantPerson(t, "person-1", map[string]any{"a": half})
	s.wantPerson(t, "person-2", map[string]any{"plan": "free"})
}

// The second has room until the first is stored.
func TestRestore_LeavesWhatNoLongerFits(t *testing.T) {
	s := newStack(t)
	s.work(t)
	half := strings.Repeat("x", 600<<10)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"a": half}})
	second := s.identify(t, identity{person: "person-1", traits: map[string]any{"b": half}})
	s.settle(t)
	accept()

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left a message in the DLQ succeeded:\n%s", out)
	}
	contains(t, out, fmt.Sprintf("\n1 message is stored now.\n1 message removed from the DLQ. 1 stays, since it can't be stored: %d.\n", second))
	s.wantDLQ(t, 1)
	s.wantPerson(t, "person-1", map[string]any{"a": half})
}

func TestRestore_GivesADeviceToItsLastPerson(t *testing.T) {
	s := newStack(t)
	s.work(t)
	traits := map[string]any{"plan": "free"}
	s.identify(t, identity{person: "person-before", traits: traits})
	s.identify(t, identity{person: "person-after", traits: traits})
	s.settle(t)
	s.subscribe(t, "device-new", "")
	s.subscribe(t, "device-switched", "person-before")
	s.subscribe(t, "device-taken", "person-before")
	s.subscribe(t, "device-identified", "person-before")
	s.subscribe(t, "device-both", "")

	accept := s.postgresRefuses(t)
	for i, device := range []string{"device-new", "device-switched", "device-taken", "device-identified", "device-unknown", "device-both", "device-both"} {
		s.identify(t, identity{person: fmt.Sprintf("person-%d", i), device: device, traits: traits})
	}
	s.settle(t)
	accept()
	s.subscribe(t, "device-taken", "person-after")
	s.identify(t, identity{person: "person-after", device: "device-identified"})
	s.settle(t)

	contains(t, s.mustRestore(t), "\n7 messages are stored now.\n")
	s.wantDLQ(t, 0)
	s.wantDevice(t, "device-new", "person-0")
	s.wantDevice(t, "device-both", "person-6")
	s.wantDevice(t, "device-switched", "person-1")
	s.wantDevice(t, "device-taken", "person-after")
	s.wantDevice(t, "device-identified", "person-after")
	for i := range 7 {
		s.wantPerson(t, fmt.Sprintf("person-%d", i), traits)
	}
}

// Without the anonymous id, both would go at the same moment, and either could win.
func TestRestore_GivesASharedDeviceToItsLastPerson(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.subscribe(t, "device-1", "")
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-2", anonymous: "anon-2"})
	s.identify(t, identity{person: "person-1", device: "device-1"})
	s.identify(t, identity{person: "person-2", device: "device-1"})
	s.settle(t)
	accept()

	contains(t, s.mustRestore(t), "\n3 messages are stored now.\n")
	s.wantDLQ(t, 0)
	s.wantDevice(t, "device-1", "person-2")
}

func TestRestore_LeavesWhatNATSNoLongerKnows(t *testing.T) {
	s := newStack(t)
	s.work(t)
	traits := map[string]any{"plan": "free"}
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: traits})
	s.settle(t)
	accept()
	refused := s.clickhouseRefuses(t, "profiles")
	s.identify(t, identity{person: "person-2", traits: traits})
	s.settle(t)
	refused()
	if err := s.stream(t, natsworker.ProfilesStream).Purge(t.Context()); err != nil {
		t.Fatalf("purge: %v", err)
	}

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left a message in the DLQ succeeded:\n%s", out)
	}
	contains(t, out, "can't be stored  NATS no longer knows what came later\n", "\n1 message is stored now.\n1 message removed from the DLQ. 1 stays,")
	s.wantDLQ(t, 1)
	s.wantNobody(t, "person-1")
	s.wantPerson(t, "person-2", traits) // as Postgres has them, whatever came later
}

// NATS still has the alias, but not the identify behind it, or any that used the id since.
func TestRestore_LeavesAnAliasThatIsTooOld(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.clickhouseRefuses(t, "profile_aliases")
	s.identify(t, identity{person: "person-1", anonymous: "anon-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()
	if err := s.stream(t, natsworker.ProfilesStream).Purge(t.Context(), jetstream.WithPurgeSequence(s.last(t))); err != nil {
		t.Fatalf("purge: %v", err)
	}

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left a message in the DLQ succeeded:\n%s", out)
	}
	contains(t, out, "can't be stored  NATS no longer knows what came later\n")
	s.wantDLQ(t, 1)
	s.wantOwner(t, "anon-1", "")
}

func TestRestore_SaysWhatArrivedNowhere(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	full := s.stream(t, natsworker.DLQProfilesStream).CachedInfo().Config
	full.MaxMsgs = 1
	if _, err := s.js.UpdateStream(t.Context(), full); err != nil {
		t.Fatalf("limit the DLQ: %v", err)
	}
	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	contains(t, out, "\n1 message arrived neither in the databases nor in the DLQ: 1.\n", "\nFix the cause, then run this again.\n")
	s.wantDLQ(t, 1)
	accept()

	// The same is true of what goes to databases that this doesn't look in.
	t.Setenv("DATABASE_URL", testutil.SetupPostgres(t).PgW.Config().ConnString())
	contains(t, s.dryRun(t), "can't be stored  project not in Postgres\n")
}

// The settings name another ClickHouse than the workers', so nothing it sends ever shows up.
func TestRestore_SendsAPersonThreeTimesAtMost(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()
	last := s.last(t)
	t.Setenv("CLICKHOUSE_URL", testutil.SetupClickHouse(t).URL)

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that stored nothing it can see succeeded:\n%s", out)
	}
	contains(t, out, "\n1 message arrived neither in the databases nor in the DLQ: 1.\n")
	if got, want := s.last(t)-last, uint64(2+upsertTries); got != want { // the identify, and what the worker made of it
		t.Errorf("%d messages went to the workers, want %d", got, want)
	}
}

func TestRestore_WaitsForTheWorkers(t *testing.T) {
	s := newStack(t)
	s.work(t, "upsert", "alias")
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
		c.Patience = time.Second
		return c.Restore(ctx, out, RestoreOptions{})
	})
	const text = "the identify worker has finished no message for 1s, with 1 message left. Is it running, and is Postgres up? Run this again once it goes on"
	if err == nil || err.Error() != text {
		t.Errorf("with no identify worker: got %v, want %s\n%s", err, text, out)
	}
}

// Changes of one person that can never be stored, such as text with a NUL in it, hold up nobody else.
func TestRestore_IsNotHeldUpByOnePerson(t *testing.T) {
	s := newStack(t)
	s.work(t)
	for i := range 12 {
		s.identify(t, identity{person: "person-1", traits: map[string]any{fmt.Sprintf("trait %d", i): "\x00"}})
	}
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-2", traits: map[string]any{"plan": "free"}})
	s.identify(t, identity{person: "person-3", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore of what can't be stored succeeded:\n%s", out)
	}
	contains(t, out, "\n2 messages are stored now.\nThe workers gave up on 12 messages again,", "unsupported Unicode escape sequence", "\n2 messages removed from the DLQ.\n")
	s.wantDLQ(t, 12)
	s.wantPerson(t, "person-2", map[string]any{"plan": "free"})
	s.wantPerson(t, "person-3", map[string]any{"plan": "free"})
}

// Ten people can never be stored, and each has failed more than once.
func TestRestore_IsNotHeldUpByTenPeople(t *testing.T) {
	s := newStack(t)
	s.work(t)
	for i := range 20 {
		s.identify(t, identity{person: fmt.Sprintf("person-%d", i%10), traits: map[string]any{fmt.Sprintf("trait %d", i): "\x00"}})
	}
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-10", traits: map[string]any{"plan": "free"}})
	s.identify(t, identity{person: "person-11", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore of what can't be stored succeeded:\n%s", out)
	}
	contains(t, out, "\n2 messages are stored now.\nThe workers gave up on 20 messages again,")
	s.wantDLQ(t, 20)
	s.wantPerson(t, "person-10", map[string]any{"plan": "free"})
	s.wantPerson(t, "person-11", map[string]any{"plan": "free"})
}

// Of two changes that overlap, the one that Postgres stores last can have the earlier time.
func TestRestore_ReplacesALaterCopyInClickHouse(t *testing.T) {
	s := newStack(t)
	s.work(t)
	traits := map[string]any{"plan": "pro"}
	number := s.identify(t, identity{person: "person-1", traits: traits})
	s.settle(t)
	p, err := s.people.GetByExternalID(t.Context(), project, "person-1", false)
	if err != nil {
		t.Fatalf("GetByExternalID: %v", err)
	}
	batch, err := s.db.PrepareBatch(t.Context(), chq.ProfilesInsertStmt)
	if err != nil {
		t.Fatalf("PrepareBatch: %v", err)
	}
	if err := errors.Join(batch.Append(p.ID, project, "person-1", `{"plan":"free"}`, uint8(0), p.CreateTime, time.Now().Add(time.Minute)), batch.Send()); err != nil {
		t.Fatalf("insert a copy: %v", err)
	}

	last := s.last(t)
	contains(t, s.mustRestore(t, number), "\n1 message is stored now.\n")
	s.wantPerson(t, "person-1", traits)
	if sent := s.last(t) - last; sent != 1 {
		t.Errorf("it sent %d messages, want only the person for ClickHouse", sent)
	}
}

// ClickHouse keeps only milliseconds, so it can't tell the first of two changes in one from the second.
func TestRestore_SendsTheSecondChangeOfAMillisecond(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	s.sql(t, "alter table profiles disable trigger update_timestamp") // the second gets the first one's time
	accept := s.clickhouseRefuses(t, "profiles")
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "pro"}})
	s.settle(t)

	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	contains(t, out, "\nThe workers gave up on 1 message again,")
	accept()
	contains(t, s.mustRestore(t), "\n1 message is stored now.\n")
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "pro"})
}

// overtaken calls a func once, when a restore that sent something begins to wait for one worker.
type overtaken struct {
	jetstream.Stream
	subject string // that worker's
	after   uint64
	by      func()
}

func (o *overtaken) GetLastMsgForSubject(ctx context.Context, subject string) (*jetstream.RawStreamMsg, error) {
	msg, err := o.Stream.GetLastMsgForSubject(ctx, subject)
	if err == nil && subject == o.subject && msg.Sequence > o.after && o.by != nil {
		by := o.by
		o.by = nil
		by()
	}
	return msg, err
}

// A change that comes in meanwhile can reach ClickHouse before the older copy that a restore sent.
func TestRestore_SendsAPersonAgainWhoChangedMeanwhile(t *testing.T) {
	s := newStack(t)
	s.work(t)
	refused := s.clickhouseRefuses(t, "profiles")
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	refused()

	out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
		c.Accepted = &overtaken{c.Accepted, natsworker.ProfileUpsertSubject, s.last(t), func() { s.change(t, "person-1") }}
		return c.Restore(ctx, out, RestoreOptions{})
	})
	if err != nil {
		t.Errorf("Restore: %v\n%s", err, out)
	}
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "free", "seats": "three"})

	// The same, when what came of an identify fails in part.
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-2", anonymous: "anon-2", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()
	refused = s.clickhouseRefuses(t, "profile_aliases")
	out, err = s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
		c.Accepted = &overtaken{c.Accepted, natsworker.ProfileAliasSubject, s.last(t), func() { s.change(t, "person-2") }}
		return c.Restore(ctx, out, RestoreOptions{})
	})
	if err == nil {
		t.Errorf("a restore whose alias failed succeeded:\n%s", out)
	}
	refused()
	contains(t, out, "\nThe workers gave up on 1 message again,")
	s.wantDLQ(t, 1)
	s.wantPerson(t, "person-2", map[string]any{"plan": "free", "seats": "three"})
}

// change is a later change of a person, of which ClickHouse has nothing yet.
func (s *stack) change(t *testing.T, person string) {
	t.Helper()
	s.sql(t, `update profiles set properties = properties || '{"seats": "three"}' where external_id = $1`, person)
}

// ClickHouse quotes the traits of somebody whose traits it can't read.
func TestRestore_PrintsNoTraitThatClickHouseQuotes(t *testing.T) {
	s := newStack(t)
	s.work(t)
	tooDeep := any("bottom")
	for range 1100 {
		tooDeep = map[string]any{"in": tooDeep}
	}
	s.identify(t, identity{person: "person-1", traits: map[string]any{"city": secret, "tree": tooDeep}})
	s.settle(t)

	const reason = " code: 117, message: Cannot parse JSON object\n"
	contains(t, s.failed(t), reason)
	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore of what can't be stored succeeded:\n%s", out)
	}
	contains(t, out, "\nThe workers gave up on 1 message again,", reason)
	s.wantDLQ(t, 1)
}

// An app can send a profile's own id as the anonymous one, which links nothing.
func TestRestore_TakesAProfileIDForAnAnonymousOne(t *testing.T) {
	s := newStack(t)
	s.work(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	p, err := s.people.GetByExternalID(t.Context(), project, "person-1", false)
	if err != nil {
		t.Fatalf("GetByExternalID: %v", err)
	}
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", anonymous: p.ID, traits: map[string]any{"plan": "pro"}})
	s.settle(t)
	accept()
	contains(t, s.mustRestore(t), "\n1 message is stored now.\n")
	s.wantDLQ(t, 0)
	s.wantPerson(t, "person-1", map[string]any{"plan": "pro"})
}

func TestRestore_LeavesWhatItCannotRead(t *testing.T) {
	s := newStack(t)
	s.work(t)
	broken := s.publish(t, natsworker.ProfileIdentifySubject, []byte(secret), nil)
	nameless := s.identify(t, identity{})
	s.settle(t)
	other := nats.NewMsg(natsworker.DLQProfilesIdentifySubject + ".other")
	other.Data = []byte(secret)
	if _, err := s.js.PublishMsg(t.Context(), other); err != nil {
		t.Fatalf("publish: %v", err)
	}
	out, err := s.restore(t)
	if err == nil {
		t.Errorf("a restore that left messages in the DLQ succeeded:\n%s", out)
	}
	contains(t, out, "\n3 messages: 0 to store, 0 stored already, 0 left out, 3 can't be stored.\n",
		"no profile worker takes these\n", "can't be read: ", "external_id: ", " 3 stay, since they can't be stored: ?, 1, 2.\n")
	s.wantDLQ(t, 3)
	for _, n := range []uint64{broken, nameless} {
		out, err := s.failedMessage(t, n)
		if err != nil {
			t.Errorf("FailedMessage: %v", err)
		}
		contains(t, out, "\nContent ")
	}
}

// dropping has lost every message by the time a restore wants to look at it.
type dropping struct{ jetstream.Stream }

func (dropping) GetMsg(context.Context, uint64, ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error) {
	return nil, jetstream.ErrMsgNotFound
}

func TestRestore_SaysWhatExpired(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()
	out, err := s.cli(t, &output{}, func(ctx context.Context, c *CLI, out io.Writer) error {
		c.DLQ = dropping{c.DLQ}
		return c.Restore(ctx, out, RestoreOptions{})
	})
	if err == nil {
		t.Errorf("a restore that stored nothing succeeded:\n%s", out)
	}
	contains(t, out, "\nNATS dropped 1 message during the restore, since it keeps each for 30 days: 1.\n")
	s.wantNobody(t, "person-1")
}

func TestFailed_SaysWhatTheDLQHadNoRoomFor(t *testing.T) {
	s := newStack(t)
	s.work(t)
	accept := s.postgresRefuses(t)
	s.identify(t, identity{person: "person-1", traits: map[string]any{"plan": "free"}})
	s.settle(t)
	accept()
	full := s.stream(t, natsworker.DLQProfilesStream).CachedInfo().Config
	full.MaxBytes = 1 << 20
	if _, err := s.js.UpdateStream(t.Context(), full); err != nil {
		t.Fatalf("limit the DLQ: %v", err)
	}
	for what, out := range map[string]string{"failed": s.failed(t), "restore": s.dryRun(t)} {
		if !strings.HasSuffix(out, noRoom) {
			t.Errorf("%s says nothing about a full DLQ:\n%s", what, out)
		}
	}
	if out, err := s.failedMessage(t, 99); err == nil || !strings.Contains(err.Error(), "NATS has no message 99.") {
		t.Errorf("a number that NATS doesn't have: %v\n%s", err, out)
	}
	stored := s.identify(t, identity{person: "person-2"})
	s.settle(t)
	out, err := s.failedMessage(t, stored)
	if err != nil {
		t.Errorf("FailedMessage: %v", err)
	}
	contains(t, out, "\nFailed    it isn't in the DLQ\n")
}

func TestHasAll(t *testing.T) {
	have := map[string]any{"plan": "pro", "seats": 3.0, "left": nil, "address": map[string]any{"city": "Pune", "pin": []any{"4", "1"}}}
	for _, tt := range []struct {
		want map[string]any
		ok   bool
	}{
		{nil, true},
		{have, true},
		{map[string]any{"plan": "free"}, false},
		{map[string]any{"left": ""}, false},
		{map[string]any{"never set": nil}, false},
		{map[string]any{"address": map[string]any{"city": "Pune"}}, false},
	} {
		if got := hasAll(have, tt.want); got != tt.ok {
			t.Errorf("hasAll(%v) = %v, want %v", tt.want, got, tt.ok)
		}
	}
}
