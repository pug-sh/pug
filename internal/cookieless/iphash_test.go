package cookieless

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pug-sh/pug/internal/testutil"
)

func TestHashIPNeverContainsTheIPAndIsStableForADay(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Redis")
	}
	rd := testutil.SetupRedis(t)
	r := New(rd.Client)
	ctx := t.Context()
	day, ok := r.DayOf(time.Now())
	if !ok {
		t.Fatalf("want true: ok")
	}

	a, err := r.HashIP(ctx, day, "p1", "203.0.113.7")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	b, err := r.HashIP(ctx, day, "p1", "203.0.113.7")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := b, a; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if strings.Contains(a, "203.0.113.7") {
		t.Fatalf("%q holds the address", a)
	}

	other, err := r.HashIP(ctx, day, "p2", "203.0.113.7")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// keyed by project too
	if got, unwanted := other, a; reflect.DeepEqual(got, unwanted) {
		t.Fatalf("got %v, want anything else", got)
	}

	// Separated from the cookieless id of the same request, so neither can be
	// derived from the other.
	id, err := r.DistinctID(ctx, day, "p1", "203.0.113.7", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, unwanted := a, strings.TrimPrefix(id, IDPrefix); reflect.DeepEqual(got, unwanted) {
		t.Fatalf("got %v, want anything else", got)
	}
}
