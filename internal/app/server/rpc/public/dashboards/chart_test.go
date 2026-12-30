package dashboards

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/apperr"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
	publicdashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/public/dashboards/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// charts is the public page's API over a project with links to single charts.
type charts struct {
	srv             *Server
	projectID, zone string
	ch              *testutil.TestClickHouse
}

func newCharts(t *testing.T, zone string) charts {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, _, projectID, ch := newPublicIntegrationServerInZone(t, zone)
	return charts{srv: srv, projectID: projectID, zone: zone, ch: ch}
}

func (c charts) share(t *testing.T, req insightsharesv1.CreateRequest_builder) *insightsharesv1.InsightShare {
	t.Helper()
	req.DisplayName = proto.String("Signups")
	share, err := c.srv.charts.Create(t.Context(), c.projectID, c.zone, personID, req.Build(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return share
}

func (c charts) allowDateChanges(t *testing.T, share *insightsharesv1.InsightShare, allow bool) {
	t.Helper()
	if _, err := c.srv.charts.Update(t.Context(), c.projectID, insightsharesv1.UpdateRequest_builder{Id: proto.String(share.GetId()), AllowDateChanges: &allow}.Build()); err != nil {
		t.Fatal(err)
	}
}

func (c charts) query(t *testing.T, req publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder) (*publicdashboardsv1.SharedDashboardsServiceQueryResponse, error) {
	t.Helper()
	resp, err := c.srv.Query(t.Context(), connect.NewRequest(req.Build()))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// result is what the only tile of an answer shows.
func result(t *testing.T, answer *publicdashboardsv1.SharedDashboardsServiceQueryResponse, err error) *insightsv1.QueryResponse {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	tiles := answer.GetDashboard().GetTiles()
	if len(tiles) != 1 || !tiles[0].HasResult() {
		t.Fatalf("tiles = %v, want one with a result", tiles)
	}
	return tiles[0].GetResult()
}

func total(result *insightsv1.QueryResponse) (sum float64) {
	for _, series := range result.GetTrends().GetSeries() {
		for _, point := range series.GetPoints() {
			sum += point.GetValue()
		}
	}
	return sum
}

func counting(kind string) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{
		Event: commonv1.EventFilter_builder{Kind: &kind}.Build(), Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
	}.Build()
}

func trendsOf(events ...*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: events}.Build()
}

func tileOf(spec *insightsv1.InsightQuerySpec) *dashboardsv1.InsightTileContent {
	return dashboardsv1.InsightTileContent_builder{Spec: spec}.Build()
}

func between(from, to time.Time) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build()
}

func TestChart_ShowsTheNumbersItWasMadeFrom(t *testing.T) {
	c := newCharts(t, "America/New_York")
	loc, err := time.LoadLocation(c.zone)
	if err != nil {
		t.Fatal(err)
	}
	midnight := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, loc) }
	// A signup at noon of each day, a visit of its own but for every third day, when the visitor looks around first.
	var events []testutil.Event
	for i := range 80 {
		noon, session := midnight(time.August, 20+i).Add(12*time.Hour), uuid.NewString()
		add := func(kind string, at time.Time) {
			events = append(events, testutil.Event{
				EventID: uuid.NewString(), ProjectID: c.projectID, DistinctID: session, Kind: kind, SessionID: session,
				Custom: map[string]string{"seconds": strconv.Itoa(i * i)}, OccurTime: at,
			})
		}
		add("signup", noon)
		if i%3 == 0 {
			add("visit", noon.Add(-time.Minute))
		}
	}
	testutil.InsertEvents(t.Context(), t, c.ch.Conn, events...)

	median := insightsv1.EventQuery_builder{
		Event:       commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build(),
		Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_PERCENTILE.Enum(), AggregationProperty: proto.String("seconds"), Percentile: proto.Float64(50),
	}.Build()
	bounces := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Session:     insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_BOUNCE_RATE.Enum()}.Build(),
	}.Build()

	// From Thursday, 10 September to Monday, 19 October: 40 days. The first bar is whole, so by the week they start 4 days
	// earlier and by the month 9.
	picked := between(midnight(time.September, 10), midnight(time.October, 20).Add(-time.Millisecond))
	for _, by := range []struct {
		granularity insightsv1.Granularity
		start       time.Time
		signups     float64
	}{
		{insightsv1.Granularity_GRANULARITY_DAY, midnight(time.September, 10), 40},
		{insightsv1.Granularity_GRANULARITY_WEEK, midnight(time.September, 6), 44},
		{insightsv1.Granularity_GRANULARITY_MONTH, midnight(time.September, 1), 49},
	} {
		for name, spec := range map[string]*insightsv1.InsightQuerySpec{"a count": trendsOf(counting("signup")), "a median": trendsOf(median), "a bounce rate": bounces} {
			t.Run(name+" "+by.granularity.String(), func(t *testing.T) {
				share := c.share(t, insightsharesv1.CreateRequest_builder{Insight: tileOf(spec), Granularity: by.granularity.Enum(), TimeRange: picked})
				answer, err := c.query(t, publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: proto.String(share.GetShareId())})
				got := result(t, answer, err)
				got.ClearComputedAt()
				// As Insights asks for the chart.
				want, err := c.srv.insights.Query(t.Context(), c.projectID, insightsv1.QueryRequest_builder{
					Spec: spec, TimeRange: between(by.start, picked.GetTo().AsTime()), Granularity: by.granularity.Enum(), Timezone: &c.zone,
				}.Build(), time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if !proto.Equal(got, want) || total(want) == 0 {
					t.Errorf("the link shows %v, and the chart %v", got, want)
				}
				if sum := total(got); name == "a count" && sum != by.signups {
					t.Errorf("%v signups, want %v", sum, by.signups)
				}
				if !proto.Equal(answer.GetSingleChart().GetTimeRange(), picked) || answer.GetDashboard().GetDefaultGranularity() != by.granularity {
					t.Errorf("the page is told of %v by %s, want the dates as they were picked", answer.GetSingleChart(), answer.GetDashboard().GetDefaultGranularity())
				}
			})
		}
	}
}

func TestChart_DatesStayUnlessOthersMayChangeThem(t *testing.T) {
	c := newCharts(t, "")
	may := func(d, hour int) time.Time { return time.Date(2026, time.May, d, hour, 0, 0, 0, time.UTC) }
	var events []testutil.Event
	for d := 1; d <= 20; d++ {
		events = append(events, testutil.Event{
			EventID: uuid.NewString(), ProjectID: c.projectID, DistinctID: "visitor", Kind: "signup", SessionID: uuid.NewString(), OccurTime: may(d, 12),
		})
	}
	testutil.InsertEvents(t.Context(), t, c.ch.Conn, events...)
	share := c.share(t, insightsharesv1.CreateRequest_builder{
		Insight: tileOf(trendsOf(counting("signup"))), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), TimeRange: between(may(18, 0), may(21, 0)),
	})
	id, week := proto.String(share.GetShareId()), insightsv1.Granularity_GRANULARITY_WEEK.Enum()
	other := publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: id, TimeRange: between(may(1, 0), may(16, 0))}
	byWeek := publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: id, Granularity: week}
	ask := func(what string, req publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder, allowed bool, want float64) {
		t.Helper()
		answer, err := c.query(t, req)
		if want == 0 {
			assertCode(t, err, connect.CodeFailedPrecondition)
			assertReason(t, err, apperr.ReasonShareDatesFixed)
			return
		}
		if got := total(result(t, answer, err)); got != want {
			t.Errorf("%s: %v signups, want %v", what, got, want)
		}
		if got := answer.GetSingleChart(); got.GetAllowDateChanges() != allowed || !proto.Equal(got.GetTimeRange(), share.GetTimeRange()) {
			t.Errorf("%s: %v, want the link's own dates, and others allowed = %t", what, got, allowed)
		}
	}

	own := publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: id}
	ask("its own dates", own, false, 3)
	ask("other dates", other, false, 0)
	ask("by the week", byWeek, false, 0)
	c.allowDateChanges(t, share, true)
	ask("its own dates, once others are allowed", own, true, 3)
	ask("other dates, once allowed", other, true, 15)
	ask("by the week, once allowed", byWeek, true, 4) // from Sunday, 17 May
	c.allowDateChanges(t, share, false)
	ask("its own dates, once that is over", own, false, 3)
	ask("other dates, once that is over", other, false, 0)
	ask("by the week, once that is over", byWeek, false, 0)
}

// Raw events would have to be read again and again for a link that many people open.
func TestChart_ALiveRangeReadsTheRollup(t *testing.T) {
	c := newCharts(t, "UTC")
	testutil.InsertEvents(t.Context(), t, c.ch.Conn, testutil.Event{
		EventID: uuid.NewString(), ProjectID: c.projectID, DistinctID: "visitor", Kind: "signup", SessionID: uuid.NewString(), OccurTime: time.Now().Add(-48 * time.Hour),
	})
	// What the rollup has of it stays.
	if err := c.ch.Conn.Exec(t.Context(), "truncate table events"); err != nil {
		t.Fatal(err)
	}
	share := c.share(t, insightsharesv1.CreateRequest_builder{
		Insight: tileOf(trendsOf(counting("signup"))), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		RollingRange: commonv1.RollingRange_ROLLING_RANGE_LAST_7_DAYS.Enum(),
	})
	answer, err := c.query(t, publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: proto.String(share.GetShareId())})
	if got := total(result(t, answer, err)); got != 1 {
		t.Errorf("%v signups, want the one that the rollup has", got)
	}
	if !answer.GetDashboard().GetTiles()[0].GetResult().HasComputedAt() {
		t.Error("the chart has no computed_at, so it ran without looking for a stored answer")
	}
}

// The page gets the chart, its title and its dates, and nothing about who made it, or of what the chart leaves out.
func TestChart_SaysNoMoreThanThePageDraws(t *testing.T) {
	c := newCharts(t, "Asia/Kolkata")
	signups, refunds := counting("signup"), counting("refund")
	signups.GetEvent().SetFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("team"),
	}.Build()})
	refunds.SetHidden(true)
	spec := trendsOf(signups, refunds, counting("visit"))
	spec.SetFormulas([]*insightsv1.Formula{insightsv1.Formula_builder{Expression: proto.String("A / C")}.Build()})
	share := c.share(t, insightsharesv1.CreateRequest_builder{
		Insight: tileOf(spec), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), RollingRange: commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS.Enum(),
		ViewMode:      dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_STACKED.Enum(),
		Visualization: dashboardsv1.VisualizationOptions_builder{LogScale: proto.Bool(true)}.Build(),
	})
	answer, err := c.query(t, publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: proto.String(share.GetShareId())})
	if err != nil {
		t.Fatal(err)
	}

	dashboard, single := answer.GetDashboard(), answer.GetSingleChart()
	if dashboard.GetDisplayName() != "Signups" || dashboard.HasDefaultTimeRange() || dashboard.GetDefaultGranularity() != insightsv1.Granularity_GRANULARITY_DAY || dashboard.HasCreateTime() || dashboard.HasUpdateTime() {
		t.Errorf("dashboard = %v, want a title, a granularity and no more", dashboard)
	}
	if single.GetRollingRange() != commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS || !single.HasTimeRange() || single.GetAllowDateChanges() || answer.GetReportingTimezone() != "Asia/Kolkata" {
		t.Errorf("single_chart = %v in %q, want the last 30 days in Kolkata, for good", single, answer.GetReportingTimezone())
	}
	if len(dashboard.GetTiles()) != 1 {
		t.Fatalf("%d tiles, want 1", len(dashboard.GetTiles()))
	}
	tile := dashboard.GetTiles()[0].GetTile()
	if tile.GetDisplayName() != "Signups" || tile.GetViewMode() != dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_STACKED || !tile.GetVisualization().GetLogScale() || tile.HasPosition() {
		t.Errorf("tile = %v, want the chart as it was shared", tile)
	}
	all := protojson.Format(answer)
	for _, secret := range []string{"team", "refund", c.projectID, personID, "Person", "pug.example", share.GetShareId()} {
		if strings.Contains(all, secret) {
			t.Errorf("the answer has %q: %s", secret, all)
		}
	}
}

func TestChart_Password(t *testing.T) {
	board := newLockedBoard(t)
	made, err := board.srv.charts.Create(t.Context(), board.projectID, "", personID, insightsharesv1.CreateRequest_builder{
		DisplayName: proto.String("Shared"), Insight: tileOf(trendsOf(counting("Hello"))), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		RollingRange: commonv1.RollingRange_ROLLING_RANGE_TODAY.Enum(), Password: proto.String("a password"),
	}.Build(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	chart := board
	chart.id, chart.shareToken = made.GetId(), made.GetShareId()

	_, err = chart.query(t.Context(), "")
	chart.refused(t, "without a password", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
	_, err = chart.unlock(t.Context(), "another password", "203.0.113.7")
	chart.refused(t, "with a wrong password", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordWrong)
	inChart, err := chart.unlock(t.Context(), "a password", "203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chart.query(t.Context(), inChart.GetViewerToken()); err != nil {
		t.Errorf("with the right password: %v", err)
	}

	// Both links have the same password, and still neither opens the other.
	inBoard, err := board.unlock(t.Context(), "a password", "203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	_, err = chart.query(t.Context(), inBoard.GetViewerToken())
	chart.refused(t, "a chart with a dashboard's token", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
	_, err = board.query(t.Context(), inChart.GetViewerToken())
	board.refused(t, "a dashboard with a chart's token", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)

	for range 4 { // with the one above, the 5 that one address gets
		_, err = chart.unlock(t.Context(), "another password", "203.0.113.7")
	}
	assertReason(t, err, apperr.ReasonSharePasswordWrong)
	_, err = chart.unlock(t.Context(), "a password", "203.0.113.7")
	chart.refused(t, "after five wrong ones", err, connect.CodeResourceExhausted, apperr.ReasonShareUnlockLimit)

	if _, err := board.srv.charts.Update(t.Context(), board.projectID, insightsharesv1.UpdateRequest_builder{Id: proto.String(made.GetId()), Password: proto.String("a new password")}.Build()); err != nil {
		t.Fatal(err)
	}
	_, err = chart.query(t.Context(), inChart.GetViewerToken())
	chart.refused(t, "with a token from before the new password", err, connect.CodePermissionDenied, apperr.ReasonSharePasswordRequired)
}

// Whoever has the address of a link that is gone learns no more than whoever makes one up.
func TestChart_ThatIsGone(t *testing.T) {
	c := newCharts(t, "")
	share := c.share(t, insightsharesv1.CreateRequest_builder{
		Insight: tileOf(trendsOf(counting("signup"))), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), RollingRange: commonv1.RollingRange_ROLLING_RANGE_TODAY.Enum(),
	})
	if err := c.srv.charts.Delete(t.Context(), c.projectID, share.GetId()); err != nil {
		t.Fatal(err)
	}
	var answers []string
	for _, token := range []string{share.GetShareId(), strings.Repeat("0", 64)} {
		_, queryErr := c.query(t, publicdashboardsv1.SharedDashboardsServiceQueryRequest_builder{ShareId: &token})
		_, unlockErr := c.srv.Unlock(t.Context(), connect.NewRequest(publicdashboardsv1.SharedDashboardsServiceUnlockRequest_builder{ShareId: &token, Password: proto.String("a password")}.Build()))
		for _, err := range []error{queryErr, unlockErr} {
			assertCode(t, err, connect.CodeNotFound)
			assertReason(t, err, apperr.ReasonDashboardNotFound)
			answers = append(answers, err.Error())
		}
	}
	if different := slices.Compact(answers); len(different) != 1 {
		t.Errorf("the answers differ: %q", different)
	}
}
