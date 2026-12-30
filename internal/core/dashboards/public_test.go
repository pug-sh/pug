package dashboards

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/deps/postgres"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

func rankingSpec(topK insightsv1.TopKQuery_builder) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), TopK: topK.Build()}.Build()
}

// Without a sign-in, a chart that lists people is a sentence. Its query, which doesn't run, says only what
// kind it is, even if it is one that validation would refuse.
func TestRenderDashboard_LeavesOutAChartThatListsPeople(t *testing.T) {
	people := rankingSpec(insightsv1.TopKQuery_builder{
		Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum(), Scope: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(), Limit: proto.Int32(5),
	})
	refused := proto.CloneOf(people)
	refused.GetTopK().SetLimit(101)
	for name, spec := range map[string]*insightsv1.InsightQuerySpec{"a valid query": people, "a query over a limit": refused} {
		t.Run(name, func(t *testing.T) {
			created := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
			row := fullRow(t)
			row.CreateTime, row.UpdateTime = postgres.NewTimestamptz(created), postgres.NewTimestamptz(created.Add(time.Hour))
			var err error
			if row.InsightQuery, err = SpecMessageToMap(spec); err != nil {
				t.Fatal(err)
			}
			conn := &recordingConn{}
			rendered, err := RenderDashboard(t.Context(), insightsOver(conn), DashboardWithTiles{Tiles: []dbread.DashboardTile{row}}, DashboardQueryOverrides{})
			if err != nil {
				t.Fatalf("RenderDashboard: %v", err)
			}

			want := dashboardsv1.RenderedTile_builder{
				Tile: dashboardsv1.DashboardTile_builder{
					Id: proto.String("tile"), DashboardId: proto.String("dash"), DisplayName: proto.String("Card"), Description: proto.String("blurb"),
					CreateTime: timestamppb.New(created), UpdateTime: timestamppb.New(created.Add(time.Hour)),
					ViewMode: viewLine.Enum(), Position: gridPos(1, 2, 4, 3), Header: fullPayload().Header,
					Compare: dashboardsv1.ComparePeriod_COMPARE_PERIOD_UNSPECIFIED.Enum(),
					Insight: dashboardsv1.InsightTileContent_builder{
						Spec: rankingSpec(insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum()}),
					}.Build(),
				}.Build(),
				ErrorMessage: proto.String("This chart lists people, so it isn't shown here."),
				ErrorReason:  commonerrorsv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED.Enum(),
			}.Build()
			if got := RenderedDashboardToRPC(t.Context(), rendered).GetTiles()[0]; !proto.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
			if len(conn.sent) != 0 {
				t.Errorf("its query ran: %v", conn.sent)
			}
		})
	}
}

func TestOnlyARankingOfPeopleListsPeople(t *testing.T) {
	for number, name := range insightsv1.InsightType_name {
		kind := insightsv1.InsightType(number)
		if kind == insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED || kind == insightsv1.InsightType_INSIGHT_TYPE_TOP_K {
			continue
		}
		if listsPeople(insightsv1.InsightQuerySpec_builder{InsightType: kind.Enum()}.Build()) {
			t.Errorf("%s is left out of public links", name)
		}
	}
	for dimension, want := range map[insightsv1.TopKQuery_Dimension]bool{
		insightsv1.TopKQuery_DIMENSION_PROPERTY:   false,
		insightsv1.TopKQuery_DIMENSION_EVENT_KIND: false,
		insightsv1.TopKQuery_DIMENSION_USER:       true,
	} {
		if got := listsPeople(rankingSpec(insightsv1.TopKQuery_builder{Dimension: dimension.Enum()})); got != want {
			t.Errorf("listsPeople(%s) = %t, want %t", dimension, got, want)
		}
	}
}
