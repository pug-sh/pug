package savedevents_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/insightshares"
	"github.com/pug-sh/pug/internal/core/savedevents"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// kindsAsked is a ClickHouse without events that keeps which of kinds it was asked for.
type kindsAsked struct {
	insightstest.Empty
	kinds []string
	mu    sync.Mutex
	asked []string
}

func (k *kindsAsked) Query(ctx context.Context, sql string, args ...any) (driver.Rows, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, arg := range args {
		if kind, ok := arg.(string); ok && slices.Contains(k.kinds, kind) && !slices.Contains(k.asked, kind) {
			k.asked = append(k.asked, kind)
		}
	}
	return k.Empty.Query(ctx, sql, args...)
}

// take returns the kinds asked for since the last take.
func (k *kindsAsked) take() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	asked := k.asked
	k.asked = nil
	return asked
}

// A tile, a link and a note keep the saved event and none of its events, also when the server has just counted the chart
// they are made from. Or a change of the saved event would never reach them.
func TestWhatIsKeptFollowsASavedEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	ctx, now := t.Context(), time.Now()
	pg := testutil.SetupPostgres(t).PgW
	org, project, person := xid.New().String(), xid.New().String(), xid.New().String()
	for _, insert := range []struct {
		sql  string
		args []any
	}{
		{"insert into orgs (id, display_name) values ($1, 'org')", []any{org}},
		{"insert into projects (id, org_id, display_name) values ($1, $2, 'project')", []any{project, org}},
		{"insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Person', 'person@pug.example', '', '')", []any{person}},
	} {
		if _, err := pg.Exec(ctx, insert.sql, insert.args...); err != nil {
			t.Fatal(err)
		}
	}
	did := func(kind string) []*commonv1.EventFilter {
		return []*commonv1.EventFilter{commonv1.EventFilter_builder{Kind: &kind}.Build()}
	}
	const before, after = "signed_up_before", "signed_up_after"
	events := &kindsAsked{kinds: []string{before, after}}
	saved := savedevents.NewService(pg, nil)
	charts := insights.NewService(insights.NewExecutor(events), insightstest.NoRedis(), insights.WithSavedEvents(saved))
	signedUp, err := saved.Create(ctx, project, "Signed up", did(before))
	if err != nil {
		t.Fatal(err)
	}

	chart := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       commonv1.EventFilter_builder{Kind: proto.String("@" + signedUp.ID)}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()},
	}.Build()
	asPicked := proto.CloneOf(chart)
	if _, err := charts.Query(ctx, project, insightsv1.QueryRequest_builder{
		Spec:        chart,
		TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(now.AddDate(0, 0, -7)), To: timestamppb.New(now)}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build(), now); err != nil {
		t.Fatal(err)
	}

	boards, links, notes := dashboards.NewService(pg, pg), insightshares.NewService(pg), annotations.NewService(pg)
	board, err := boards.PatchDashboard(ctx, project, dashboards.PatchDashboardInput{
		DisplayName: proto.String("Board"), Tiles: []dashboards.PatchTileInput{{DisplayName: proto.String("Tile"), Spec: chart}},
	})
	if err != nil {
		t.Fatal(err)
	}
	link, err := links.Create(ctx, project, "", person, insightsharesv1.CreateRequest_builder{
		DisplayName:  proto.String("Link"),
		Insight:      dashboardsv1.InsightTileContent_builder{Spec: chart}.Build(),
		Granularity:  insightsv1.Granularity_GRANULARITY_DAY.Enum(),
		RollingRange: commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS.Enum(),
	}.Build(), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Create(ctx, project, person, annotations.PersonNote{Text: "Note", Start: now, ChartQuery: chart}); err != nil {
		t.Fatal(err)
	}

	draw := map[string]func() (dashboards.DashboardWithTiles, error){
		"the tile": func() (dashboards.DashboardWithTiles, error) { return boards.GetDashboard(ctx, project, board.ID) },
		"the link": func() (dashboards.DashboardWithTiles, error) {
			opened, err := links.Open(ctx, link.GetShareId(), sharelinks.Viewer{}, now)
			return opened.Dashboard, err
		},
	}
	wantDrawn := func(kind string) {
		t.Helper()
		for name, open := range draw {
			opened, err := open()
			if err != nil {
				t.Fatal(err)
			}
			events.take()
			rendered, err := dashboards.RenderDashboard(ctx, charts, opened, dashboards.DashboardQueryOverrides{SignedIn: true})
			if err != nil || len(rendered.Tiles) != 1 || rendered.Tiles[0].ErrorMessage != "" {
				t.Fatalf("draw %s: %+v, %v", name, rendered.Tiles, err)
			}
			if asked := events.take(); !slices.Equal(asked, []string{kind}) {
				t.Errorf("%s counts %v, want %s", name, asked, kind)
			}
		}
	}
	wantDrawn(before)
	if _, err := saved.Update(ctx, project, signedUp.ID, signedUp.Version, "", did(after)); err != nil {
		t.Fatal(err)
	}
	wantDrawn(after)

	for what, sql := range map[string]string{
		"tile": "select insight_query::text from dashboard_tiles",
		"link": "select insight_query::text from insight_shares",
		"note": "select chart_query::text from annotations",
	} {
		var stored string
		if err := pg.QueryRow(ctx, sql).Scan(&stored); err != nil {
			t.Fatalf("read the %s: %v", what, err)
		}
		kept := &insightsv1.InsightQuerySpec{}
		if err := protojson.Unmarshal([]byte(stored), kept); err != nil {
			t.Fatalf("read the %s: %v", what, err)
		}
		if !proto.Equal(kept, asPicked) {
			t.Errorf("the %s keeps %v, want %v", what, kept, asPicked)
		}
	}
}
