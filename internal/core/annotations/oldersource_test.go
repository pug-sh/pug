package annotations

import (
	"errors"
	"testing"
	"time"
)

// A write that adds to a note must not undo what happened to it since the caller read it.
func TestRewritePugNote(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	t0 := time.Date(2026, 3, 4, 8, 0, 0, 0, time.UTC)
	w := sourceWrite(f.project, Span{Start: t0, End: t0.Add(12 * time.Hour)}, "first", 20)
	id, _, err := f.svc.WritePugNote(ctx, w)
	if err != nil {
		t.Fatalf("WritePugNote: %v", err)
	}

	n := f.read(t, w).Live
	n.Details = sourceWrite(f.project, w.Span, "", 30).Details
	if err := f.svc.RewritePugNote(ctx, f.other, n, "in another project"); !errors.Is(err, ErrChanged) {
		t.Errorf("in another project: error = %v, want ErrChanged", err)
	}
	if err := f.svc.RewritePugNote(ctx, f.project, n, "second"); err != nil {
		t.Errorf("RewritePugNote: %v", err)
	}
	if err := f.svc.RewritePugNote(ctx, f.project, n, "third"); !errors.Is(err, ErrChanged) {
		t.Errorf("after another write: error = %v, want ErrChanged", err)
	}
	n = f.read(t, w).Live
	if err := f.svc.Delete(ctx, f.project, id, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := f.svc.RewritePugNote(ctx, f.project, n, "fourth"); !errors.Is(err, ErrChanged) {
		t.Errorf("after a dismissal: error = %v, want ErrChanged", err)
	}

	got := f.stored(t, id)
	if got.text != "second" || got.visitors != 30 || !got.span.Start.Equal(w.Span.Start) || !got.span.End.Equal(w.Span.End) || !got.deleted {
		t.Errorf("the note = %+v, want the second text and 30 visitors over the same span, dismissed", got)
	}
}
