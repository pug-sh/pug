package dashboards

import (
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

// Anyone can reload a public link, so one that asks for a fresh answer still gets the stored
// one until that is old.
func TestRenderDashboardUsesAStoredAnswerUntilItIsOld(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
		}.Build()},
	}.Build()
	query, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatal(err)
	}
	dashboard := DashboardWithTiles{
		Dashboard: dbread.Dashboard{ProjectID: "proj", DefaultTimeRange: "TIME_RANGE_PRESET_LAST_30_DAYS", DefaultGranularity: "GRANULARITY_DAY"},
		Tiles:     []dbread.DashboardTile{{ID: "insight", Kind: int16(TileKindInsight), InsightQuery: query}},
	}
	const stored, live = 1, 7
	// It is noon in this zone: an answer from before midnight would be old at any age.
	zone := fmt.Sprintf("Etc/GMT%+d", time.Now().UTC().Hour()-12)
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		age         time.Duration
		granularity insightsv1.Granularity
		maxAge      *durationpb.Duration
		want        float64
	}{
		{name: "by day, not old", age: 59 * time.Minute, maxAge: durationpb.New(0), want: stored},
		{name: "by day, old", age: 61 * time.Minute, maxAge: durationpb.New(0), want: live},
		{name: "by day, old and good enough", age: 61 * time.Minute, maxAge: durationpb.New(24 * time.Hour), want: stored},
		{name: "by week, not old", age: 5 * time.Hour, granularity: insightsv1.Granularity_GRANULARITY_WEEK, maxAge: durationpb.New(0), want: stored},
		{name: "by week, old", age: 7 * time.Hour, granularity: insightsv1.Granularity_GRANULARITY_WEEK, maxAge: durationpb.New(0), want: live},
		{name: "no max_age", age: time.Minute, want: live},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testutil.SetupRedis(t).Client
			granularity := tc.granularity
			if granularity == insightsv1.Granularity_GRANULARITY_UNSPECIFIED {
				granularity = insightsv1.Granularity_GRANULARITY_DAY
			}
			now := time.Now()
			window := ResolveDashboardTimeRangePreset(commonv1.TimeRangePreset_TIME_RANGE_PRESET_LAST_30_DAYS, nil, now, loc)
			question, ok := tilecache.NewQuestion("proj", TileQuery(spec, window, granularity, zone), now)
			if !ok || !question.Warmable() {
				t.Fatal("a public link's window can't be kept warm")
			}
			if _, err := tilecache.NewStore(client).Put(t.Context(), question, "", insightsv1.QueryResponse_builder{
				Segmentation: insightsv1.SegmentationResult_builder{Total: proto.Float64(stored)}.Build(),
				ComputedAt:   timestamppb.New(now.Add(-tc.age)),
			}.Build(), false, now); err != nil {
				t.Fatal(err)
			}

			insights := coreinsights.NewService(coreinsights.NewExecutor(scalarConn{value: live}), client)
			rendered, err := RenderDashboard(t.Context(), insights, dashboard, DashboardQueryOverrides{
				Granularity: tc.granularity, Timezone: zone, MaxAge: tc.maxAge,
			})
			if err != nil {
				t.Fatal(err)
			}
			tile := rendered.Tiles[0]
			if got := tile.Result.GetSegmentation().GetTotal(); got != tc.want || tile.Result.HasComputedAt() != (tc.maxAge != nil) {
				t.Errorf("answer = %v, want %v", tile.Result, tc.want)
			}
		})
	}
}
