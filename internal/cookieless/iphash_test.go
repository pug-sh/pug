package cookieless

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
	require.True(t, ok)

	a, err := r.HashIP(ctx, day, "p1", "203.0.113.7")
	require.NoError(t, err)
	b, err := r.HashIP(ctx, day, "p1", "203.0.113.7")
	require.NoError(t, err)
	require.Equal(t, a, b)
	require.NotContains(t, a, "203.0.113.7")

	other, err := r.HashIP(ctx, day, "p2", "203.0.113.7")
	require.NoError(t, err)
	require.NotEqual(t, a, other) // keyed by project too

	// Separated from the cookieless id of the same request, so neither can be
	// derived from the other.
	id, err := r.DistinctID(ctx, day, "p1", "203.0.113.7", "")
	require.NoError(t, err)
	require.NotEqual(t, strings.TrimPrefix(id, IDPrefix), a)
}
