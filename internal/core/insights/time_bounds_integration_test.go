package insights_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// A raw read compares occur_time, a DateTime64(3), with its window's ends to
// the millisecond. Bound as a whole-second DateTime, the end lets ClickHouse
// prune a part whose events all sit in the window's last second, and each end
// moves to the second it falls in. A session's start is held to the window the
// same way. Each event here is a session of its own.
func TestIntegration_RawWindowEndsKeepTheirMilliseconds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	executor := insights.NewExecutor(ch.Conn)
	hour := time.Date(2024, 3, 12, 10, 0, 0, 0, time.UTC)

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
	specs := []struct {
		name string
		spec *insightsv1.InsightQuerySpec
	}{
		{"events", insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Events:      []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build()}.Build()},
		}.Build()},
		{"sessions", insightsv1.InsightQuerySpec_builder{
			InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
			Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(),
		}.Build()},
	}
	for i, c := range cases {
		projectID := fmt.Sprintf("proj_ms_bounds_%d", i)
		// One insert per event, so each lands in its own part.
		for _, off := range append(append([]time.Duration{}, c.in...), c.out...) {
			if err := insertAutoEvent(ctx, ch.Conn, projectID, uuid.NewString(), "page_view", "anon-1", hour.Add(off), nil); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		for _, sp := range specs {
			t.Run(sp.name+": "+c.name, func(t *testing.T) {
				resp, err := insights.ExecuteQuery(ctx, executor, projectID, insightsv1.QueryRequest_builder{
					Spec:        sp.spec,
					TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(c.from), To: timestamppb.New(c.to)}.Build(),
					Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
				}.Build(), time.Now())
				if err != nil {
					t.Fatalf("ExecuteQuery: %v", err)
				}

				var got float64
				for _, s := range resp.GetTrends().GetSeries() {
					for _, p := range s.GetPoints() {
						got += p.GetValue()
					}
				}
				if want := float64(len(c.in)); got != want {
					t.Errorf("counted %v, want %v (in %v, out %v)", got, want, c.in, c.out)
				}
			})
		}
	}
}
