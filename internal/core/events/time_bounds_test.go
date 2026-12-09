package events_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/events"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// The explorer compares occur_time with its window's ends to the millisecond:
// bound as whole seconds, the end lets ClickHouse prune a part whose events all
// sit in the window's last second, and each end moves to the second it falls in.
func TestGetEventExplorer_WindowEndsKeepTheirMilliseconds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	reader := events.NewReader(ch.Conn)
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)

	cases := []struct {
		name     string
		from, to time.Time
		in, out  []time.Duration // event offsets from hour
	}{
		{
			name: "an event in the last second of a whole-second window",
			from: hour, to: hour.Add(time.Hour),
			in: []time.Duration{30 * time.Minute, time.Hour - 500*time.Millisecond},
		},
		{
			name: "a window starting inside a second",
			from: hour.Add(500 * time.Millisecond), to: hour.Add(time.Hour),
			in:  []time.Duration{30 * time.Minute},
			out: []time.Duration{300 * time.Millisecond},
		},
		{
			name: "a window ending inside a second",
			from: hour, to: hour.Add(time.Hour + 700*time.Millisecond),
			in:  []time.Duration{30 * time.Minute, time.Hour + 400*time.Millisecond},
			out: []time.Duration{time.Hour + 900*time.Millisecond},
		},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			projectID := "proj-ms-bounds-" + string(rune('a'+i))
			var want []string
			// One insert per event, so each lands in its own part.
			insert := func(off time.Duration) string {
				id := uuid.NewString()
				testutil.InsertEvents(ctx, t, ch.Conn, testutil.Event{
					EventID: id, ProjectID: projectID, DistinctID: "user-1", Kind: "page_view",
					SessionID: uuid.NewString(), OccurTime: hour.Add(off),
				})
				return id
			}
			for _, off := range c.in {
				want = append(want, insert(off))
			}
			for _, off := range c.out {
				insert(off)
			}

			got, _, err := reader.GetEventExplorer(ctx, events.EventExplorerParams{
				ProjectID: projectID,
				TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(c.from), To: timestamppb.New(c.to)}.Build(),
				Order:     events.ExplorerOrder{Ascending: true},
			})
			if err != nil {
				t.Fatalf("GetEventExplorer: %v", err)
			}
			if ids := eventIDs(got); !slices.Equal(ids, want) {
				t.Errorf("explorer returned %q, want %q", ids, want)
			}
		})
	}
}
