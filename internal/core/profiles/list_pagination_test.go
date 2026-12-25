package profiles_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/testutil"
)

// TestProfilesList_PagesWithinOneSecond pins the seek at millisecond
// precision, in both directions. Event times carry milliseconds, but a
// time.Time bound to a ? placeholder is formatted to whole seconds. A cursor
// compared as a time therefore seeks from the start of its second and skips
// everyone ordered after it within that second. Id order runs opposite to time
// order, so an ordering that ties the three on their shared second comes out
// reversed.
func TestProfilesList_PagesWithinOneSecond(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	projectID := "proj-ms"
	second := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	seedEvent(ctx, t, ch, projectID, "anon-a", second.Add(900*time.Millisecond))
	seedEvent(ctx, t, ch, projectID, "anon-b", second.Add(500*time.Millisecond))
	seedEvent(ctx, t, ch, projectID, "anon-c", second.Add(100*time.Millisecond))

	service := profiles.NewService(nil, ch.Conn)
	newestFirst := []string{"anon-a", "anon-b", "anon-c"}
	oldestFirst := []string{"anon-c", "anon-b", "anon-a"}
	for _, sort := range []profiles.ListSort{profiles.ListSortCreateTime, profiles.ListSortFirstSeen, profiles.ListSortLastSeen} {
		for _, order := range []profiles.ListOrder{{Sort: sort}, {Sort: sort, Ascending: true}} {
			want := newestFirst
			if order.Ascending {
				want = oldestFirst
			}
			t.Run(orderName(order), func(t *testing.T) {
				if got := walkList(ctx, t, service, projectID, order, len(want)); !slices.Equal(got, want) {
					t.Fatalf("order = %v, want %v", got, want)
				}
			})
		}
	}
}

func seedEvent(ctx context.Context, t *testing.T, ch *testutil.TestClickHouse, projectID, distinctID string, at time.Time) {
	t.Helper()
	testutil.InsertEvent(ctx, t, ch.Conn, uuid.NewString(), projectID, distinctID, "page_view", uuid.NewString(),
		map[string]string{}, map[string]string{}, at)
}

// walkList pages through the list one person at a time and returns the ids in
// order. See walkPages.
func walkList(ctx context.Context, t *testing.T, service *profiles.Service, projectID string, order profiles.ListOrder, limit int) []string {
	t.Helper()
	return listedIDs(walkPages(ctx, t, service, profiles.ListParams{ProjectID: projectID, PageSize: 1, Order: order}, limit))
}

// walkPages reads the list params asks for to its end, seeking each page from
// the previous one's last key, and returns everyone on it in order. A walk
// longer than limit fails rather than loop on a seek that never advances.
func walkPages(ctx context.Context, t *testing.T, service *profiles.Service, params profiles.ListParams, limit int) []profiles.ListedProfile {
	t.Helper()
	var listed []profiles.ListedProfile
	for {
		if len(listed) > limit {
			t.Fatalf("pagination did not terminate: %v", listedIDs(listed))
		}
		page, err := service.List(ctx, params)
		if err != nil {
			t.Fatalf("List after %v: %v", listedIDs(listed), err)
		}
		if len(page) == 0 {
			return listed
		}
		listed = append(listed, page...)
		params.After = &page[len(page)-1].Key
	}
}

func listedIDs(listed []profiles.ListedProfile) []string {
	ids := make([]string, len(listed))
	for i, p := range listed {
		ids[i] = p.ID
	}
	return ids
}
