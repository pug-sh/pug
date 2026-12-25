package annotations

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/deps/postgres"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const sourceKey = "referrer:news.example.com"

// sourceWrite is a traffic source note over span, live for a day before it.
func sourceWrite(project string, span Span, text string, visitors int64) PugNoteWrite {
	return PugNoteWrite{
		ProjectID:  project,
		Origin:     annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE,
		GroupKey:   sourceKey,
		EndedAfter: span.Start.Add(-24 * time.Hour),
		Span:       span,
		Text:       text,
		Details: annotationsv1.TrafficSourceDetails_builder{
			ReferrerDomain: proto.String("news.example.com"),
			VisitorCount:   proto.Int64(visitors),
		}.Build(),
		Emoji:    string(rune(0x1F4E3)),
		Category: commonannotationsv1.Category_CATEGORY_TRAFFIC,
	}
}

// read gives w the key's live note, as a pass reads it before it writes.
func (f *fixture) read(t *testing.T, w PugNoteWrite) PugNoteWrite {
	t.Helper()
	n, err := f.svc.LivePugNoteEndedBy(t.Context(), w.ProjectID, w.Origin, w.GroupKey, w.EndedAfter, w.EndedBy)
	if err != nil {
		t.Fatalf("LivePugNoteEndedBy: %v", err)
	}
	w.Live = n
	return w
}

// stored is a pug note's row as a test reads it.
type stored struct {
	span     Span
	text     string
	emoji    string
	category string
	visitors int64
	deleted  bool
	version  int64
	updated  time.Time
}

func (f *fixture) stored(t *testing.T, id string) stored {
	t.Helper()
	var s stored
	if err := f.pg.QueryRow(t.Context(), `select start_time, end_time, text, emoji, category, (details->>'visitorCount')::bigint,
		delete_time is not null, version, update_time from annotations where id = $1`, id).
		Scan(&s.span.Start, &s.span.End, &s.text, &s.emoji, &s.category, &s.visitors, &s.deleted, &s.version, &s.updated); err != nil {
		t.Fatalf("read note %s: %v", id, err)
	}
	return s
}

func (f *fixture) countPugNotes(t *testing.T, project string) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(t.Context(), "select count(*) from annotations where project_id = $1 and origin <> 'ORIGIN_PERSON'",
		project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// writeBehind starts w's write behind a lock that hold takes in a transaction,
// waits until the write waits for it, then runs change in the transaction and
// commits it. It returns what the write answered.
func (f *fixture) writeBehind(t *testing.T, w PugNoteWrite, hold, change func(pgx.Tx) error) (id string, extended bool, err error) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pg.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := hold(tx); err != nil {
		t.Fatalf("take the lock: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		id, extended, err = f.svc.WritePugNote(ctx, w)
	}()
	// Releases the lock if the test stops early, so the write ends before the test does.
	defer func() {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		<-done
	}()

	f.awaitBlocked(t, 1)
	if err := change(tx); err != nil {
		t.Fatalf("change the note: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	<-done
	return id, extended, err
}

// awaitBlocked returns once n writes wait for a lock.
func (f *fixture) awaitBlocked(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		if err := f.pg.QueryRow(t.Context(), `select count(*) from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d writes wait for a lock, want %d", waiting, n)
		}
	}
}

// holdNote locks a note's row, so a write of it finds the note and then waits to
// change it.
func holdNote(ctx context.Context, id string) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "select 1 from annotations where id = $1 for update", id)
		return err
	}
}

func TestWritePugNoteInsertsThenExtends(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	first := sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first", 20)
	id, extended, err := f.svc.WritePugNote(ctx, first)
	if err != nil || id == "" || extended {
		t.Fatalf("first WritePugNote = %q, %v, %v; want a new note", id, extended, err)
	}
	id2, extended, err := f.svc.WritePugNote(ctx, f.read(t, sourceWrite(f.project, Span{Start: t0.Add(-30 * time.Minute), End: t0.Add(3 * time.Hour)}, "second", 64)))
	if err != nil || id2 != id || !extended {
		t.Fatalf("second WritePugNote = %q, %v, %v; want %s extended", id2, extended, err, id)
	}
	got := f.stored(t, id)
	if !sameSpan(got.span, Span{Start: t0.Add(-30 * time.Minute), End: t0.Add(3 * time.Hour)}) || got.text != "second" || got.visitors != 64 {
		t.Errorf("the note = %+v; want [t0-30m, t0+3h), the second text and 64 visitors", got)
	}
	if got.emoji != first.Emoji || got.category != first.Category.String() {
		t.Errorf("the note's emoji and category = %+q, %s; want %+q, %s", got.emoji, got.category, first.Emoji, first.Category)
	}
	if n := f.countPugNotes(t, f.project); n != 1 {
		t.Errorf("the project has %d pug notes, want 1", n)
	}
}

// An extension's text and details replace the note's and describe all of it, so
// they are only right for a span that covers the note.
func TestWritePugNoteRefusesASpanShortOfTheNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	note := Span{Start: t0, End: t0.Add(5 * time.Hour)}
	id, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, note, "wide", 20))
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	for name, span := range map[string]Span{
		"starts later": {Start: t0.Add(time.Hour), End: t0.Add(6 * time.Hour)},
		"ends earlier": {Start: t0.Add(-time.Hour), End: t0.Add(4 * time.Hour)},
	} {
		w := f.read(t, sourceWrite(f.project, span, "short", 64))
		if _, _, err := f.svc.WritePugNote(ctx, w); err == nil || errors.Is(err, ErrChanged) || errors.Is(err, ErrUnknownProject) {
			t.Errorf("WritePugNote of a span that %s = %v; want an error of its own", name, err)
		}
		if got := f.stored(t, id); !sameSpan(got.span, note) || got.text != "wide" || got.visitors != 20 {
			t.Errorf("the note after a span that %s = %+v; want it as it was", name, got)
		}
	}
}

// A write applies only to the note as its pass read it. Here another write moved
// the note between this pass's read and its write, as when a pass that lost its
// lock's connection runs on beside the next one: the stale write's numbers
// would describe only part of the note's span.
func TestWritePugNoteChangedSinceReadIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	if _, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first", 20)); err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	stale := f.read(t, sourceWrite(f.project, Span{Start: t0.Add(-time.Hour), End: t0.Add(2 * time.Hour)}, "stale", 30))
	id, _, err := f.svc.WritePugNote(ctx, f.read(t, sourceWrite(f.project, Span{Start: t0, End: t0.Add(3 * time.Hour)}, "later", 64)))
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	before := f.stored(t, id)
	if id, extended, err := f.svc.WritePugNote(ctx, stale); !errors.Is(err, ErrChanged) {
		t.Fatalf("the write from a read before the later write = %q, %v, %v; want ErrChanged", id, extended, err)
	}
	if after := f.stored(t, id); after.text != "later" || after.visitors != 64 || !sameSpan(after.span, before.span) ||
		after.version != before.version {
		t.Errorf("the note after the stale write = %+v; want it left as %+v", after, before)
	}
}

// A pass that read one episode's note doesn't write into the episode after it,
// which a later pass started with a cutoff that left the first note out, and
// which the first pass's earlier cutoff still takes for live.
func TestWritePugNoteOtherEpisodeIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	first, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first episode", 20))
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	stale := f.read(t, sourceWrite(f.project, Span{Start: t0, End: t0.Add(2 * time.Hour)}, "stale", 30))
	next := f.read(t, sourceWrite(f.project, Span{Start: t0.Add(48 * time.Hour), End: t0.Add(49 * time.Hour)}, "second episode", 40))
	if next.Live != nil {
		t.Fatalf("the second episode's read = %+v; want no live note", next.Live)
	}
	second, extended, err := f.svc.WritePugNote(ctx, next)
	if err != nil || extended || second == first {
		t.Fatalf("the second episode's write = %q, %v, %v; want a new note", second, extended, err)
	}
	if id, extended, err := f.svc.WritePugNote(ctx, stale); !errors.Is(err, ErrChanged) {
		t.Fatalf("the first episode's late write = %q, %v, %v; want ErrChanged", id, extended, err)
	}
	if got := f.stored(t, second); got.text != "second episode" || got.visitors != 40 {
		t.Errorf("the second episode's note = %+v; want it as written", got)
	}
	if got := f.stored(t, first); got.text != "first episode" || got.visitors != 20 {
		t.Errorf("the first episode's note = %+v; want it as written", got)
	}
}

// A pass that read no note writes a new one only while there still is none, so a
// note another write made since stays the key's one note, dismissed or not.
func TestWritePugNoteAfterReadingNoneIsRefusedOnceOneIsThere(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "note", 20)
	id, _, err := f.svc.WritePugNote(ctx, w)
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	if id, extended, err := f.svc.WritePugNote(ctx, w); !errors.Is(err, ErrChanged) {
		t.Errorf("a write that read none, with a note there = %q, %v, %v; want ErrChanged", id, extended, err)
	}
	if err := f.svc.Delete(ctx, f.project, id, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if id, extended, err := f.svc.WritePugNote(ctx, w); !errors.Is(err, ErrChanged) {
		t.Errorf("a write that read none, with a dismissed note there = %q, %v, %v; want ErrChanged", id, extended, err)
	}
	if n := f.countPugNotes(t, f.project); n != 1 {
		t.Errorf("the project has %d pug notes, want 1", n)
	}
}

func TestWritePugNoteKeepsDismissal(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	id, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first", 20))
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	if err := f.svc.Delete(ctx, f.project, id, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := f.svc.WritePugNote(ctx, f.read(t, sourceWrite(f.project, Span{Start: t0, End: t0.Add(4 * time.Hour)}, "later", 40))); err != nil {
		t.Fatalf("WritePugNote after Delete: %v", err)
	}
	got := f.stored(t, id)
	if !got.deleted || !got.span.End.Equal(t0.Add(4*time.Hour)) {
		t.Errorf("the dismissed note after a later write = %+v; want it still dismissed, ending at t0+4h", got)
	}
	if n := f.countPugNotes(t, f.project); n != 1 {
		t.Errorf("the project has %d pug notes, want 1", n)
	}
	notes, _, err := f.svc.List(ctx, f.project, t0, t0.Add(5*time.Hour), 0, "")
	if err != nil || slices.Contains(ids(notes), id) {
		t.Errorf("List = %v, %v; want the dismissed note left out", ids(notes), err)
	}
}

// A pass that waits for another's lock sees the note the other wrote in it, so
// the two never write two notes: this one, which read none, changes nothing.
func TestWritePugNoteWaitsForTheLock(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(2 * time.Hour)}, "second", 64)
	first := xid.New().String()
	id, extended, err := f.writeBehind(t, w, func(tx pgx.Tx) error {
		return dbwrite.New(tx).LockPugNote(ctx, dbwrite.LockPugNoteParams{
			ProjectID: f.project, Origin: w.Origin.String(), GroupKey: w.GroupKey,
		})
	}, func(tx pgx.Tx) error {
		return dbwrite.New(tx).CreatePugAnnotation(ctx, dbwrite.CreatePugAnnotationParams{
			ID: first, ProjectID: f.project, StartTime: postgres.NewTimestamptz(t0), EndTime: postgres.NewTimestamptz(t0.Add(time.Hour)),
			Text: "first", Origin: w.Origin.String(), Details: []byte(`{"visitorCount":"20"}`), GroupKey: w.GroupKey,
			Emoji: w.Emoji, Category: w.Category.String(),
		})
	})
	if !errors.Is(err, ErrChanged) {
		t.Errorf("the waiting WritePugNote = %q, %v, %v; want ErrChanged", id, extended, err)
	}
	if n := f.countPugNotes(t, f.project); n != 1 {
		t.Errorf("the project has %d pug notes, want 1", n)
	}
	if got := f.stored(t, first); got.text != "first" {
		t.Errorf("the other pass's note = %+v; want it as written", got)
	}
}

// A new note can ask to be the only one of its origin that starts in a span, such as a day.
func TestWritePugNoteOnlyIn(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	day := Span{Start: time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)}
	write := func(project, key string, start time.Time, onlyIn Span) (string, error) {
		w := sourceWrite(project, Span{Start: start, End: start.Add(2 * time.Hour)}, key, 20)
		w.GroupKey, w.OnlyIn = key, onlyIn
		id, _, err := f.svc.WritePugNote(ctx, w)
		return id, err
	}
	// None of these starts in the day, in the project and of the origin.
	for key, start := range map[string]time.Time{"before": day.Start.Add(-time.Hour), "after": day.End} {
		if _, err := write(f.project, key, start, Span{}); err != nil {
			t.Fatalf("the note %s the day: %v", key, err)
		}
	}
	if _, err := write(f.other, "elsewhere", day.Start, Span{}); err != nil {
		t.Fatalf("the other project's note: %v", err)
	}
	another := sourceWrite(f.project, Span{Start: day.Start, End: day.End}, "another origin", 20)
	another.Origin, another.Details = annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, &annotationsv1.TrafficGapDetails{}
	if _, _, err := f.svc.WritePugNote(ctx, another); err != nil {
		t.Fatalf("the other origin's note: %v", err)
	}

	first, err := write(f.project, "first", day.Start, day)
	if err != nil {
		t.Fatalf("the day's first note: %v", err)
	}
	last := day.End.Add(-time.Minute)
	if id, err := write(f.project, "second", last, day); !errors.Is(err, ErrChanged) {
		t.Errorf("a second note = %q, %v; want ErrChanged", id, err)
	}
	if err := f.svc.Delete(ctx, f.project, first, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if id, err := write(f.project, "second", last, day); !errors.Is(err, ErrChanged) {
		t.Errorf("a second note, with the first dismissed = %q, %v; want ErrChanged", id, err)
	}
	longer := sourceWrite(f.project, Span{Start: day.Start, End: day.End}, "first, longer", 40)
	longer.GroupKey, longer.OnlyIn = "first", day
	if id, extended, err := f.svc.WritePugNote(ctx, f.read(t, longer)); err != nil || !extended || id != first {
		t.Errorf("extending the first note = %q, %v, %v; want %q extended", id, extended, err, first)
	}
	if n := f.countPugNotes(t, f.project); n != 4 {
		t.Errorf("the project has %d pug notes, want 4", n)
	}
}

// Two spans can overlap without being the same, as a day does in two time zones. Of two writes at once, each for one of
// them, the second waits for the first and then sees its note, under another key.
func TestWritePugNoteOnlyInWaitsForTheLock(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// A note's insert looks at its project's row, so each write looks for another note and then stops there.
	tx, err := f.pg.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	var writes sync.WaitGroup
	defer func() {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		writes.Wait()
	}()
	if _, err := tx.Exec(ctx, "select 1 from projects where id = $1 for update", f.project); err != nil {
		t.Fatalf("lock the project: %v", err)
	}
	write := func(key string, day time.Time) <-chan error {
		start := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
		w := sourceWrite(f.project, Span{Start: start, End: start.Add(time.Hour)}, key, 20)
		w.GroupKey, w.OnlyIn = key, Span{Start: day, End: day.AddDate(0, 0, 1)}
		done := make(chan error, 1)
		writes.Go(func() {
			_, _, err := f.svc.WritePugNote(ctx, w)
			done <- err
		})
		return done
	}
	first := write("first", time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC))
	f.awaitBlocked(t, 1)
	second := write("second", time.Date(2026, 3, 4, 0, 0, 0, 0, time.FixedZone("IST", 5*60*60+30*60)))
	f.awaitBlocked(t, 2)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("let the writes go on: %v", err)
	}
	if err := <-first; err != nil {
		t.Errorf("the first WritePugNote: %v", err)
	}
	if err := <-second; !errors.Is(err, ErrChanged) {
		t.Errorf("the second WritePugNote = %v, want ErrChanged", err)
	}
	if n := f.countPugNotes(t, f.project); n != 1 {
		t.Errorf("the project has %d pug notes, want 1", n)
	}
}

func TestWritePugNoteUnchangedKeepsEtag(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "same", 20)
	id, _, err := f.svc.WritePugNote(ctx, w)
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	before := f.stored(t, id)
	if again, extended, err := f.svc.WritePugNote(ctx, f.read(t, w)); err != nil || again != id || !extended {
		t.Fatalf("WritePugNote again = %q, %v, %v; want %s extended", again, extended, err, id)
	}
	if after := f.stored(t, id); after.version != before.version || !after.updated.Equal(before.updated) {
		t.Errorf("an unchanged write moved the note from version %d at %s to %d at %s",
			before.version, before.updated, after.version, after.updated)
	}
}

func TestWritePugNoteRefusesOtherOrigins(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	for _, origin := range []annotationsv1.Origin{
		annotationsv1.Origin_ORIGIN_UNSPECIFIED, annotationsv1.Origin_ORIGIN_PERSON, annotationsv1.Origin_ORIGIN_BURST,
	} {
		w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "note", 20)
		w.Origin = origin
		if _, _, err := f.svc.WritePugNote(t.Context(), w); err == nil {
			t.Errorf("WritePugNote of origin %s succeeded, want an error", origin)
		}
	}
	// A gap's details on a traffic source note would be dropped on every read.
	for name, details := range map[string]proto.Message{
		"a gap's": annotationsv1.TrafficGapDetails_builder{UsualDailyVisitorCount: proto.Int64(170)}.Build(),
		"no":      nil,
	} {
		w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "note", 20)
		w.Details = details
		if _, _, err := f.svc.WritePugNote(t.Context(), w); err == nil {
			t.Errorf("WritePugNote of a traffic source note with %s details succeeded, want an error", name)
		}
	}
	if n := f.countPugNotes(t, f.project); n != 0 {
		t.Errorf("the project has %d pug notes, want none", n)
	}
}

func TestWritePugNoteUnknownProject(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	w := sourceWrite(xid.New().String(), Span{Start: t0, End: t0.Add(time.Hour)}, "note", 20)
	if _, _, err := f.svc.WritePugNote(t.Context(), w); !errors.Is(err, ErrUnknownProject) {
		t.Errorf("WritePugNote for a project with no row = %v, want ErrUnknownProject", err)
	}
}

// A project deleted after a pass read its note takes the note with it. The write
// answers that the project is gone, not that the note changed.
func TestWritePugNoteProjectDeletedAfterRead(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	if _, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first", 20)); err != nil {
		t.Fatalf("write the first note: %v", err)
	}
	second := f.read(t, sourceWrite(f.project, Span{Start: t0, End: t0.Add(2 * time.Hour)}, "second", 64))
	if _, err := f.pg.Exec(ctx, "delete from projects where id = $1", f.project); err != nil {
		t.Fatalf("delete the project: %v", err)
	}
	if id, extended, err := f.svc.WritePugNote(ctx, second); !errors.Is(err, ErrUnknownProject) {
		t.Errorf("WritePugNote after its project was deleted = %q, %v, %v; want ErrUnknownProject", id, extended, err)
	}
}

// The purge job takes no lock of the writer's, so it can delete a note's
// project after the writer found the note and before it extends it.
func TestWritePugNoteProjectDeletedWhileExtending(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	first, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first", 20))
	if err != nil {
		t.Fatalf("write the first note: %v", err)
	}
	second := f.read(t, sourceWrite(f.project, Span{Start: t0, End: t0.Add(2 * time.Hour)}, "second", 64))
	id, extended, err := f.writeBehind(t, second, holdNote(ctx, first), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "delete from projects where id = $1", f.project)
		return err
	})
	if !errors.Is(err, ErrUnknownProject) {
		t.Errorf("WritePugNote while its project was deleted = %q, %v, %v; want ErrUnknownProject", id, extended, err)
	}
}

// A dismissal takes no lock of the writer's either, so one can commit after the
// writer found the note as its pass read it and before it extends it.
func TestWritePugNoteDismissedWhileExtending(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	first, _, err := f.svc.WritePugNote(ctx, sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "first", 20))
	if err != nil {
		t.Fatalf("write the first note: %v", err)
	}
	second := f.read(t, sourceWrite(f.project, Span{Start: t0, End: t0.Add(2 * time.Hour)}, "second", 64))
	id, extended, err := f.writeBehind(t, second, holdNote(ctx, first), func(tx pgx.Tx) error {
		_, err := dbwrite.New(tx).DismissPugAnnotation(ctx, dbwrite.DismissPugAnnotationParams{
			ProjectID: f.project, ID: first, Origins: []string{second.Origin.String()},
		})
		return err
	})
	if !errors.Is(err, ErrChanged) {
		t.Errorf("WritePugNote while its note was dismissed = %q, %v, %v; want ErrChanged", id, extended, err)
	}
	if got := f.stored(t, first); !got.deleted || got.text != "first" || got.visitors != 20 {
		t.Errorf("the note = %+v; want it dismissed, and otherwise as it was", got)
	}
}

func TestLivePugNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	source := annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE
	earlier := insertPugNote(t, f.pg, f.project, source.String(), sourceKey, Span{Start: t0, End: t0.Add(time.Hour)},
		`{"referrerDomain":"news.example.com","visitorCount":"20"}`)
	// A field a newer pass wrote is dropped, as List drops one.
	later := insertPugNote(t, f.pg, f.project, source.String(), sourceKey, Span{Start: t0, End: t0.Add(2 * time.Hour)},
		`{"referrerDomain":"news.example.com","visitorCount":"64","laterField":1}`)
	insertPugNote(t, f.pg, f.project, source.String(), "referrer:other.example.com", Span{Start: t0, End: t0.Add(3 * time.Hour)}, "{}")
	insertPugNote(t, f.pg, f.project, "ORIGIN_TRAFFIC_GAP", sourceKey, Span{Start: t0, End: t0.Add(3 * time.Hour)}, "{}")

	for _, c := range []struct {
		name       string
		origin     annotationsv1.Origin
		key        string
		endedAfter time.Time
	}{
		{"another key", source, "referrer:third.example.com", t0},
		{"another origin's", annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, "referrer:third.example.com", t0},
		{"an end before endedAfter", source, sourceKey, t0.Add(3 * time.Hour)},
	} {
		if n, err := f.svc.LivePugNote(ctx, f.project, c.origin, c.key, c.endedAfter); err != nil || n != nil {
			t.Errorf("LivePugNote for %s = %+v, %v; want none", c.name, n, err)
		}
	}
	n, err := f.svc.LivePugNote(ctx, f.project, source, sourceKey, t0)
	if err != nil || n == nil || n.ID != later || n.Version != f.stored(t, later).version {
		t.Fatalf("LivePugNote = %+v, %v; want the later note %s at its version, not %s", n, err, later, earlier)
	}
	if n, err := f.svc.LivePugNote(ctx, f.project, source, sourceKey, t0.Add(2*time.Hour)); err != nil || n == nil || n.ID != later {
		t.Errorf("LivePugNote with the later note's own end as endedAfter = %+v, %v; want %s", n, err, later)
	}
	readVersion := n.Version
	if err := f.svc.Delete(ctx, f.project, later, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	n, err = f.svc.LivePugNote(ctx, f.project, source, sourceKey, t0)
	if err != nil || n == nil || n.ID != later || !sameSpan(n.Span, Span{Start: t0, End: t0.Add(2 * time.Hour)}) {
		t.Fatalf("LivePugNote after Delete = %+v, %v; want the later note, though dismissed", n, err)
	}
	if n.Version == readVersion || n.Version != f.stored(t, later).version {
		t.Errorf("the dismissed note's version = %d; want the one the dismissal moved it to from %d", n.Version, readVersion)
	}
	if d, ok := n.Details.(*annotationsv1.TrafficSourceDetails); !ok || d.GetVisitorCount() != 64 || d.GetReferrerDomain() != "news.example.com" {
		t.Errorf("the dismissed note's details = %v; want 64 visitors from news.example.com", n.Details)
	}
}

// A key can have two live notes, as an app's version does when it reaches a platform long after its first. Each episode has the
// note that ended with it, whichever is the latest, both when a pass reads it and when the write looks again.
func TestPugNoteOfAnEpisodeThatIsNotTheLatest(t *testing.T) {
	f := newFixture(t)
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	write := func(end time.Time, text string) (string, bool) {
		t.Helper()
		w := sourceWrite(f.project, Span{Start: end.Add(-time.Hour), End: end}, text, 20)
		w.EndedAfter, w.EndedBy = end, end
		id, extended, err := f.svc.WritePugNote(t.Context(), f.read(t, w))
		if err != nil {
			t.Fatalf("write %q: %v", text, err)
		}
		return id, extended
	}
	latest, _ := write(t0.Add(48*time.Hour), "the latest")
	older, extended := write(t0, "the older")
	if extended || older == latest {
		t.Fatalf("the older episode got note %s, extended = %t; want one of its own beside %s", older, extended, latest)
	}
	for range 2 { // the second time with nothing to change
		if id, extended := write(t0, "the older, again"); id != older || !extended {
			t.Errorf("written again: note %s, extended = %t; want %s extended", id, extended, older)
		}
	}
	if a, b := f.stored(t, older).text, f.stored(t, latest).text; a != "the older, again" || b != "the latest" {
		t.Errorf("the notes say %q and %q", a, b)
	}
	if n, err := f.svc.LivePugNote(t.Context(), f.project, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, sourceKey, t0); err != nil || n == nil || n.ID != latest {
		t.Errorf("LivePugNote = %+v, %v; want the latest, %s", n, err, latest)
	}
}

func TestLivePugNotesByProject(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	third := xid.New().String()
	if _, err := f.pg.Exec(ctx, "insert into projects (id, org_id, display_name) select $1, org_id, 'third' from projects where id = $2",
		third, f.project); err != nil {
		t.Fatalf("seed a third project: %v", err)
	}
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	gap := annotationsv1.Origin_ORIGIN_TRAFFIC_GAP
	insertPugNote(t, f.pg, f.project, gap.String(), "project", Span{Start: t0, End: t0.Add(time.Hour)}, `{"usualDailyVisitorCount":"100"}`)
	latest := insertPugNote(t, f.pg, f.project, gap.String(), "project", Span{Start: t0, End: t0.Add(2 * time.Hour)},
		`{"usualDailyVisitorCount":"170"}`)
	other := insertPugNote(t, f.pg, f.other, gap.String(), "project", Span{Start: t0, End: t0.Add(time.Hour)}, `{"usualDailyVisitorCount":"30"}`)
	// Notes of another origin and of another key, which end later, and one that ended before endedAfter.
	insertPugNote(t, f.pg, f.project, "ORIGIN_TRAFFIC_SOURCE", "project", Span{Start: t0, End: t0.Add(3 * time.Hour)}, "{}")
	insertPugNote(t, f.pg, f.project, gap.String(), "another", Span{Start: t0, End: t0.Add(3 * time.Hour)}, "{}")
	insertPugNote(t, f.pg, third, gap.String(), "project", Span{Start: t0, End: t0.Add(30 * time.Minute)}, "{}")

	// The other project's note ended at endedAfter itself, which still counts.
	endedAfter := t0.Add(time.Hour)
	notes, err := f.svc.LivePugNotes(ctx, gap, "project", endedAfter)
	if err != nil {
		t.Fatalf("LivePugNotes: %v", err)
	}
	idOf := func(n *PugNote) string {
		if n == nil {
			return ""
		}
		return n.ID
	}
	if len(notes) != 2 || idOf(notes[f.project]) != latest || idOf(notes[f.other]) != other {
		t.Fatalf("LivePugNotes = %v; want %s for the project and %s for the other", notes, latest, other)
	}
	if d, ok := notes[f.project].Details.(*annotationsv1.TrafficGapDetails); !ok || d.GetUsualDailyVisitorCount() != 170 {
		t.Errorf("the project's live gap note's details = %v; want a usual day of 170", notes[f.project].Details)
	}
	var moved int64
	if err := f.pg.QueryRow(ctx, "update annotations set text = 'moved' where id = $1 returning version", latest).Scan(&moved); err != nil {
		t.Fatalf("move the note: %v", err)
	}
	if notes, err = f.svc.LivePugNotes(ctx, gap, "project", endedAfter); err != nil || notes[f.project].Version != moved {
		t.Errorf("LivePugNotes after a change = %v, %v; want the note at version %d", notes[f.project], err, moved)
	}
	if err := f.svc.Delete(ctx, f.project, latest, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if notes, err = f.svc.LivePugNotes(ctx, gap, "project", endedAfter); err != nil || idOf(notes[f.project]) != latest {
		t.Errorf("LivePugNotes after Delete = %v, %v; want the dismissed note %s still", notes[f.project], err, latest)
	}
}

func TestLivePugNotesByKey(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unasked := xid.New().String()
	if _, err := f.pg.Exec(ctx, "insert into projects (id, org_id, display_name) select $1, org_id, 'third' from projects where id = $2",
		unasked, f.project); err != nil {
		t.Fatalf("seed a third project: %v", err)
	}
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	source, gap := annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, annotationsv1.Origin_ORIGIN_TRAFFIC_GAP
	const otherKey, goneKey = "referrer:blog.example.com", "referrer:gone.example.com"
	insert := func(project string, origin annotationsv1.Origin, key string, end time.Duration, visitors string) string {
		return insertPugNote(t, f.pg, project, origin.String(), key, Span{Start: t0.Add(-3 * time.Hour), End: t0.Add(end)},
			`{"visitorCount":"`+visitors+`"}`)
	}
	insert(f.project, source, sourceKey, time.Hour, "20")
	latest := insert(f.project, source, sourceKey, 2*time.Hour, "40")
	dismissed := insert(f.project, source, otherKey, 0, "15")
	if err := f.svc.Delete(ctx, f.project, dismissed, ""); err != nil {
		t.Fatalf("dismiss a note: %v", err)
	}
	insert(f.project, source, goneKey, -time.Microsecond, "15")
	insertPugNote(t, f.pg, f.project, gap.String(), "project", Span{Start: t0, End: t0.Add(time.Hour)}, "{}")
	other := insert(f.other, source, sourceKey, time.Hour, "30")
	insert(unasked, source, sourceKey, time.Hour, "50")

	notes, err := f.svc.LivePugNotesByKey(ctx, source, []string{f.project, f.other}, t0)
	if err != nil {
		t.Fatalf("LivePugNotesByKey: %v", err)
	}
	got := map[string]string{}
	for project, byKey := range notes {
		for key, n := range byKey {
			got[project+" "+key] = n.ID
		}
	}
	want := map[string]string{f.project + " " + sourceKey: latest, f.project + " " + otherKey: dismissed, f.other + " " + sourceKey: other}
	if !maps.Equal(got, want) {
		t.Fatalf("LivePugNotesByKey = %v; want %v", got, want)
	}
	for key := range notes[f.project] {
		// Each is the note LivePugNote returns for its key.
		if n, err := f.svc.LivePugNote(ctx, f.project, source, key, t0); err != nil || n == nil || n.ID != notes[f.project][key].ID ||
			n.Version != notes[f.project][key].Version || n.Span != notes[f.project][key].Span || !proto.Equal(n.Details, notes[f.project][key].Details) {
			t.Errorf("%s = %+v; want LivePugNote's %+v, %v", key, notes[f.project][key], n, err)
		}
	}
}

// A traffic source note's landing page and campaign come back as written, so
// the notes pass can keep whichever day's had the most visitors.
func TestLivePugNoteKeepsLandingPageAndCampaign(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(time.Hour)}, "64 visitors", 64)
	w.Details = annotationsv1.TrafficSourceDetails_builder{
		ReferrerDomain: proto.String("news.example.com"),
		VisitorCount:   proto.Int64(64),
		LandingPage: annotationsv1.TrafficSourcePage_builder{
			Path:                proto.String("/blog/launch"),
			PeakDayVisitorCount: proto.Int64(40),
		}.Build(),
		Campaign: annotationsv1.TrafficSourceCampaign_builder{
			UtmCampaign:         proto.String("spring"),
			UtmSource:           proto.String("newsletter"),
			UtmMedium:           proto.String("email"),
			PeakDayVisitorCount: proto.Int64(22),
		}.Build(),
	}.Build()
	if _, _, err := f.svc.WritePugNote(ctx, w); err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}
	n, err := f.svc.LivePugNote(ctx, f.project, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, sourceKey, t0)
	if err != nil || n == nil {
		t.Fatalf("LivePugNote = %+v, %v; want the note", n, err)
	}
	if !proto.Equal(n.Details, w.Details) {
		t.Errorf("the note's details = %v; want %v", n.Details, w.Details)
	}
}

func TestPugNotesByKey(t *testing.T) {
	f := newFixture(t)
	at := time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC)
	write := func(project string, origin annotationsv1.Origin, key string, start time.Time) string {
		t.Helper()
		w := sourceWrite(project, Span{Start: start, End: start.Add(time.Hour)}, "text", 1)
		w.Origin, w.GroupKey = origin, key
		if origin == annotationsv1.Origin_ORIGIN_RELEASE {
			w.Details = annotationsv1.ReleaseDetails_builder{App: annotationsv1.AppRelease_builder{Version: proto.String(key)}.Build()}.Build()
		}
		id, _, err := f.svc.WritePugNote(t.Context(), w)
		if err != nil {
			t.Fatalf("write %s: %v", key, err)
		}
		return id
	}
	later := write(f.project, annotationsv1.Origin_ORIGIN_RELEASE, "app:2.4.0", at.AddDate(0, 0, 30))
	dismissed := write(f.project, annotationsv1.Origin_ORIGIN_RELEASE, "website:example.com:2026-07-03", at)
	if err := f.svc.Delete(t.Context(), f.project, dismissed, ""); err != nil {
		t.Fatal(err)
	}
	write(f.project, annotationsv1.Origin_ORIGIN_RELEASE, "app:2.5.0", at)
	write(f.project, annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, "app:2.4.0", at)
	write(f.other, annotationsv1.Origin_ORIGIN_RELEASE, "app:2.4.0", at)
	// Written last, so that no order but the notes' own gives it first.
	earlier := xid.New().String()
	if _, err := f.pg.Exec(t.Context(), `insert into annotations (id, project_id, start_time, end_time, text, origin, group_key, details)
		values ($1, $2, $3, $4, 'text', 'ORIGIN_RELEASE', 'app:2.4.0', '{"app": {"version": "app:2.4.0", "fromANewerPug": 1}}')`,
		earlier, f.project, at, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, err := f.svc.PugNotesByKey(t.Context(), f.project, annotationsv1.Origin_ORIGIN_RELEASE, []string{"app:2.4.0", "website:example.com:2026-07-03", "app:3.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[string][]string)
	for key, notes := range got {
		for _, n := range notes {
			ids[key] = append(ids[key], n.ID)
			if d, ok := n.Details.(*annotationsv1.ReleaseDetails); !ok || d.GetApp().GetVersion() != key {
				t.Errorf("%s: details %v, want the note's own", key, n.Details)
			}
			if n.Dismissed != (n.ID == dismissed) {
				t.Errorf("%s: dismissed = %t", key, n.Dismissed)
			}
			start := at
			if n.ID == later {
				start = at.AddDate(0, 0, 30)
			}
			if !sameSpan(n.Span, Span{Start: start, End: start.Add(time.Hour)}) {
				t.Errorf("%s: spans %v, want the hour from %s", key, n.Span, start)
			}
		}
	}
	want := map[string][]string{"app:2.4.0": {earlier, later}, "website:example.com:2026-07-03": {dismissed}}
	if !maps.EqualFunc(ids, want, slices.Equal) {
		t.Errorf("notes by key = %v, want %v", ids, want)
	}
}
