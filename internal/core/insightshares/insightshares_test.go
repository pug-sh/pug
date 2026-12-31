package insightshares

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	dashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/dashboards/v1"
	insightsharesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/insightshares/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// links is a Service over a database with two projects of one org, and somebody who works on them.
type links struct {
	*Service
	pg                     *pgxpool.Pool
	project, other, person string
}

func newLinks(t *testing.T) links {
	t.Helper()
	if testing.Short() {
		t.Skip("requires Postgres")
	}
	pg := testutil.SetupPostgres(t).PgW
	l := links{Service: NewService(pg), pg: pg, project: xid.New().String(), other: xid.New().String(), person: xid.New().String()}
	org := xid.New().String()
	l.exec(t, "insert into orgs (id, display_name) values ($1, 'org')", org)
	l.exec(t, "insert into projects (id, org_id, display_name, reporting_timezone) values ($1, $3, 'project', 'Asia/Kolkata'), ($2, $3, 'other', '')", l.project, l.other, org)
	l.exec(t, "insert into customers (id, display_name, email, password_hash, picture_uri) values ($1, 'Person', 'person@pug.example', '', '')", l.person)
	return l
}

func (l links) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := l.pg.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (l links) create(t *testing.T, project string, req *insightsharesv1.CreateRequest) *insightsharesv1.InsightShare {
	t.Helper()
	share, err := l.Create(t.Context(), project, "Asia/Kolkata", l.person, req, time.Now())
	if err != nil {
		t.Fatalf("create %v: %v", req, err)
	}
	return share
}

// check fails unless the project's links are want, in order.
func (l links) check(t *testing.T, project string, want ...*insightsharesv1.InsightShare) {
	t.Helper()
	got, err := l.List(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(insightsharesv1.ListResponse_builder{InsightShares: got}.Build(), insightsharesv1.ListResponse_builder{InsightShares: want}.Build()) {
		t.Errorf("links = %v, want %v", got, want)
	}
}

func count(kind string) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{
		Event:       commonv1.EventFilter_builder{Kind: &kind}.Build(),
		Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
	}.Build()
}

func hidden(q *insightsv1.EventQuery) *insightsv1.EventQuery {
	q.SetHidden(true)
	return q
}

func by(properties ...string) []*insightsv1.Breakdown {
	breakdowns := make([]*insightsv1.Breakdown, len(properties))
	for i := range properties {
		breakdowns[i] = insightsv1.Breakdown_builder{Property: &properties[i]}.Build()
	}
	return breakdowns
}

func trends(formulas []string, events ...*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(), Events: events}.Build()
	for _, f := range formulas {
		spec.SetFormulas(append(spec.GetFormulas(), insightsv1.Formula_builder{Expression: proto.String(f)}.Build()))
	}
	return spec
}

func insight(spec *insightsv1.InsightQuerySpec) *dashboardsv1.InsightTileContent {
	return dashboardsv1.InsightTileContent_builder{Spec: spec}.Build()
}

// signups asks for a link to a small chart whose dates move along.
func signups() *insightsharesv1.CreateRequest {
	return insightsharesv1.CreateRequest_builder{
		DisplayName:  proto.String("Signups"),
		Insight:      insight(trends(nil, count("signup"))),
		Granularity:  day.Enum(),
		RollingRange: commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS.Enum(),
	}.Build()
}

func TestCreate_KeepsTheWholeChart(t *testing.T) {
	l := newLinks(t)
	spec := trends([]string{"100 * B / A"}, count("visit"), count("signup"), hidden(count("refund")))
	spec.SetBreakdowns(by("plan"))
	req := insightsharesv1.CreateRequest_builder{
		DisplayName: proto.String("  Signups by plan "),
		Insight:     insight(spec),
		ViewMode:    dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_BAR_STACKED.Enum(),
		Visualization: dashboardsv1.VisualizationOptions_builder{
			YAxisFormat: dashboardsv1.VisualizationOptions_Y_AXIS_FORMAT_PERCENT_OF_HUNDRED.Enum(),
		}.Build(),
		Granularity:      week.Enum(),
		TimeRange:        rangeOf("2026-03-01T18:30:00Z", "2026-04-30T18:29:59.999Z"),
		AllowDateChanges: proto.Bool(true),
		Password:         proto.String("a password"),
	}.Build()

	first := l.create(t, l.project, req)
	want := insightsharesv1.InsightShare_builder{
		Id: proto.String(first.GetId()), ShareId: proto.String(first.GetShareId()), DisplayName: proto.String("Signups by plan"),
		Insight: req.GetInsight(), ViewMode: req.GetViewMode().Enum(), Visualization: req.GetVisualization(), Granularity: week.Enum(), TimeRange: req.GetTimeRange(),
		AllowDateChanges: proto.Bool(true), HasPassword: proto.Bool(true), CreatorDisplayName: proto.String("Person"),
		CreateTime: first.GetCreateTime(), UpdateTime: first.GetCreateTime(),
	}.Build()
	if !proto.Equal(first, want) {
		t.Errorf("made %v, want %v", first, want)
	}
	if token := first.GetShareId(); len(token) != 64 || strings.Trim(token, "0123456789abcdef") != "" {
		t.Errorf("share_id = %q, want 32 bytes in hex", token)
	}

	second := l.create(t, l.project, signups())
	if second.GetRollingRange() != commonv1.RollingRange_ROLLING_RANGE_LAST_30_DAYS || second.HasTimeRange() || second.GetAllowDateChanges() || second.GetHasPassword() || second.HasVisualization() {
		t.Errorf("made %v, want one that moves along, keeps its dates, and has no password", second)
	}
	if second.GetShareId() == first.GetShareId() {
		t.Error("two links have the same address")
	}
	l.create(t, l.other, signups())
	l.check(t, l.project, second, first)
}

func TestCreate_RefusesAChartThatCantHaveALink(t *testing.T) {
	ranking := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TOP_K.Enum(), Events: []*insightsv1.EventQuery{count("signup")},
		TopK: insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_USER.Enum()}.Build(),
	}.Build()
	long := count("signup")
	long.GetEvent().SetFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String(strings.Repeat("a", 256<<10)),
	}.Build()})
	hours := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR.Enum(), Events: []*insightsv1.EventQuery{count("signup")},
	}.Build()

	for name, c := range map[string]struct {
		change func(*insightsharesv1.CreateRequest)
		want   string // in the message
	}{
		"a list of people": {func(r *insightsharesv1.CreateRequest) { r.SetInsight(insight(ranking)) }, "lists people"},
		"a formula that reads a hidden event": {func(r *insightsharesv1.CreateRequest) {
			r.SetInsight(insight(trends([]string{"A", "A / B"}, count("visit"), hidden(count("signup")))))
		}, "reads event B, which is hidden"},
		"a formula with a mistake": {func(r *insightsharesv1.CreateRequest) { r.SetInsight(insight(trends([]string{"A +"}, count("visit")))) }, `formula "A +"`},
		"a chart over 256 KiB":     {func(r *insightsharesv1.CreateRequest) { r.SetInsight(insight(trends(nil, long))) }, "larger than 256 KiB"},
		"a sunburst over 256 KiB once it is stored": {func(r *insightsharesv1.CreateRequest) {
			r.SetInsight(insight(insightstest.OfSize(coreinsights.MaxSpecBytes)))
			r.SetViewMode(dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST)
		}, "larger than 256 KiB"},
		"hours of the week over more than a year": {func(r *insightsharesv1.CreateRequest) {
			r.SetInsight(insight(hours))
			r.SetTimeRange(rangeOf("2024-06-01T00:00:00Z", "2026-01-01T00:00:00Z"))
		}, "at most 365 days"},
		"dates over 10 years": {func(r *insightsharesv1.CreateRequest) {
			r.SetTimeRange(rangeOf("2015-01-01T00:00:00Z", "2026-01-01T00:00:00Z"))
		}, "at most 3652 days"},
	} {
		t.Run(name, func(t *testing.T) {
			req := signups()
			c.change(req)
			// No database: it is refused before one is asked.
			share, err := NewService(nil).Create(t.Context(), "project", "UTC", "person", req, time.Now())
			if refused, ok := errors.AsType[*InvalidChartError](err); !ok || !strings.Contains(refused.Message, c.want) {
				t.Errorf("made %v, %v, want a refusal that says %q", share, err, c.want)
			}
		})
	}
}

// Every other chart can have one, over each range and by each granularity that Insights offers. A new kind is decided here.
func TestCheck_TakesWhatInsightsDraws(t *testing.T) {
	one, two := []*insightsv1.EventQuery{count("signup")}, []*insightsv1.EventQuery{count("signup"), count("visit")}
	charts := map[insightsv1.InsightType][]insightsv1.InsightQuerySpec_builder{
		insightsv1.InsightType_INSIGHT_TYPE_TRENDS: {
			{Events: one},
			{Events: two, Breakdowns: by("plan")},
			{Events: one, IncludeUsualRange: proto.Bool(true)},
			{Events: one, Breakdowns: by("country", "city"), NestBreakdowns: proto.Bool(true)},
			{Session: insightsv1.SessionQuery_builder{Metric: insightsv1.SessionMetric_SESSION_METRIC_SESSIONS.Enum()}.Build(), Breakdowns: by("$channel", "$utmCampaign"), NestBreakdowns: proto.Bool(true)},
			{Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(), CombineKinds: proto.Bool(true)}.Build()}},
		},
		insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION: {{Events: one}},
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL:       {{Events: two}, {Events: two, SameProperties: []string{"attempt_id"}}, {Events: two, IncludePoints: proto.Bool(true)}},
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION: {
			{Events: two},
			{Events: two, RetentionRollingDays: proto.Bool(true)},
			{Events: two, RetentionDayRanges: []*insightsv1.RetentionDayRange{insightsv1.RetentionDayRange_builder{FirstDay: proto.Int32(1), LastDay: proto.Int32(7)}.Build()}},
		},
		insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW: {{UserFlow: insightsv1.UserFlowQuery_builder{
			NodeKind: insightsv1.UserFlowQuery_NODE_KIND_EVENT_KIND.Enum(), GroupBy: insightsv1.UserFlowQuery_GROUP_BY_SESSION.Enum(),
		}.Build()}},
		insightsv1.InsightType_INSIGHT_TYPE_TOP_K: {
			{TopK: insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_PROPERTY.Enum(), Property: proto.String("plan")}.Build()},
			{TopK: insightsv1.TopKQuery_builder{Dimension: insightsv1.TopKQuery_DIMENSION_EVENT_KIND.Enum()}.Build()},
		},
		insightsv1.InsightType_INSIGHT_TYPE_MAP:          {{Map: &insightsv1.MapQuery{}}},
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN:    {{Events: one}},
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR: {{Events: one}},
		insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST: {{Events: one}},
		// No tile can hold these, so the rules of CreateRequest refuse them.
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS: nil,
		insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE:   nil,
	}
	for number, kind := range insightsv1.InsightType_name {
		specs, decided := charts[insightsv1.InsightType(number)]
		if number != 0 && !decided {
			t.Errorf("can a chart of %s have a link?", kind)
		}
		for i, spec := range specs {
			spec.InsightType = insightsv1.InsightType(number).Enum()
			for number, name := range commonv1.RollingRange_name {
				if number == 0 {
					continue
				}
				// In the last minute of a leap year, when its ranges are longest.
				own, ok := ownDates(t.Context(), spec.Build(), postgres.NewText(name), pgtype.Timestamptz{}, pgtype.Timestamptz{}, at("2028-12-31T23:59:30Z"), time.UTC)
				if !ok {
					t.Fatalf("%s has no dates", name)
				}
				for _, picked := range []insightsv1.Granularity{hour, day, week, month} {
					if err := check(spec.Build(), picked, own, "UTC"); err != nil {
						t.Errorf("%s %d, %s by %s: %v", kind, i, name, picked, err)
					}
				}
			}
		}
	}
}

// A sunburst draws nested totals alone and no other view draws them, so a link holds both or neither, as a tile does.
func TestEncode_PairsASunburstWithNestedTotals(t *testing.T) {
	for view, nested := range map[dashboardsv1.DashboardTileViewMode]bool{
		dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_SUNBURST: true,
		dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_TABLE:    false,
	} {
		req := signups()
		req.SetViewMode(view)
		spec := req.GetInsight().GetSpec()
		spec.SetBreakdowns(by("country", "city"))
		spec.SetNestBreakdowns(!nested)
		params, err := encode(req)
		if err != nil {
			t.Fatalf("%s: %v", view, err)
		}
		stored, err := coredashboards.MapToSpecMessage(params.InsightQuery)
		if err != nil {
			t.Fatalf("%s: %v", view, err)
		}
		if params.ViewMode != view.String() || stored.GetNestBreakdowns() != nested {
			t.Errorf("stored %s with nest_breakdowns %t, want %s with %t", params.ViewMode, stored.GetNestBreakdowns(), view, nested)
		}
	}
}

// jsonb can't hold a NUL, which event data can carry into a filter.
func TestCreate_RefusesAValueWithNUL(t *testing.T) {
	l := newLinks(t)
	req := signups()
	req.GetInsight().GetSpec().GetEvents()[0].GetEvent().SetFilters([]*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
		Property: proto.String("plan"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("pro\x00"),
	}.Build()})
	share, err := l.Create(t.Context(), l.project, "UTC", l.person, req, time.Now())
	if refused, ok := errors.AsType[*InvalidChartError](err); !ok || !strings.Contains(refused.Message, "NUL") {
		t.Errorf("made %v, %v, want a refusal that names the character", share, err)
	}
}

// Postgres keeps microseconds, so two moments within one are the same.
func TestCreate_ComparesTheDatesThatAreStored(t *testing.T) {
	l := newLinks(t)
	req := signups()
	req.SetTimeRange(rangeOf("2026-01-01T12:00:00.0000001Z", "2026-01-01T12:00:00.0000002Z"))
	share, err := l.Create(t.Context(), l.project, "UTC", l.person, req, time.Now())
	if refused, ok := errors.AsType[*InvalidChartError](err); !ok || !strings.Contains(refused.Message, "microsecond") {
		t.Errorf("made %v, %v, want a refusal that names the microsecond", share, err)
	}

	req.SetTimeRange(rangeOf("2026-01-01T12:00:00.0000001Z", "2026-01-01T12:00:00.0000011Z"))
	if got, want := l.create(t, l.project, req).GetTimeRange(), rangeOf("2026-01-01T12:00:00Z", "2026-01-01T12:00:00.000001Z"); !proto.Equal(got, want) {
		t.Errorf("dates = %v, want %v", got, want)
	}
}

func TestCreate_StopsAt100Links(t *testing.T) {
	l := newLinks(t)
	l.exec(t, `insert into insight_shares (id, project_id, share_token, display_name, insight_query, view_mode, granularity, rolling_range)
		select lpad(i::text, 20, '0'), $1, lpad(i::text, 64, '0'), 'Signups', '{}', '', 'GRANULARITY_DAY', 'ROLLING_RANGE_TODAY' from generate_series(1, 99) i`, l.project)

	// Two people at once, and room for one. Neither can insert before both have looked, or wait for the other.
	hold, err := l.pg.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var made, refused atomic.Int32
	var both sync.WaitGroup
	release := sync.OnceFunc(func() {
		if err := hold.Rollback(t.Context()); err != nil {
			t.Error(err)
		}
		both.Wait()
	})
	defer release()
	if _, err := hold.Exec(t.Context(), "lock table insight_shares in share mode"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		both.Go(func() {
			switch _, err := l.Create(t.Context(), l.project, "UTC", l.person, signups(), time.Now()); {
			case err == nil:
				made.Add(1)
			case errors.Is(err, ErrLimit):
				refused.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	for deadline, waiting := time.Now().Add(10*time.Second), 0; waiting < 2; time.Sleep(10 * time.Millisecond) {
		if err := l.pg.QueryRow(t.Context(), `select count(*) from pg_stat_activity
			where datname = current_database() and wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting < 2 && time.Now().After(deadline) {
			t.Fatalf("%d of 2 wait for a lock", waiting)
		}
	}
	release()
	if made.Load() != 1 || refused.Load() != 1 {
		t.Errorf("made %d links and refused %d, want one of each", made.Load(), refused.Load())
	}
	l.create(t, l.other, signups())
	if err := l.Delete(t.Context(), l.project, strings.Repeat("0", 18)+"42"); err != nil {
		t.Fatal(err)
	}
	l.create(t, l.project, signups())
}

func TestUpdate_ChangesWhatIsSent(t *testing.T) {
	l := newLinks(t)
	untouched, want := l.create(t, l.project, signups()), l.create(t, l.project, signups())
	for _, step := range []struct {
		name string
		send insightsharesv1.UpdateRequest_builder
		then func()
	}{
		{"a title", insightsharesv1.UpdateRequest_builder{DisplayName: proto.String(" Signups this month ")}, func() { want.SetDisplayName("Signups this month") }},
		{"dates for all", insightsharesv1.UpdateRequest_builder{AllowDateChanges: proto.Bool(true)}, func() { want.SetAllowDateChanges(true) }},
		{"a password", insightsharesv1.UpdateRequest_builder{Password: proto.String("a password")}, func() { want.SetHasPassword(true) }},
		{"another title", insightsharesv1.UpdateRequest_builder{DisplayName: proto.String("Signups")}, func() { want.SetDisplayName("Signups") }},
		{"its own dates again", insightsharesv1.UpdateRequest_builder{AllowDateChanges: proto.Bool(false)}, func() { want.SetAllowDateChanges(false) }},
		{"no password", insightsharesv1.UpdateRequest_builder{Password: proto.String("")}, func() { want.SetHasPassword(false) }},
	} {
		step.send.Id = proto.String(want.GetId())
		got, err := l.Update(t.Context(), l.project, step.send.Build())
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !got.GetUpdateTime().AsTime().After(want.GetUpdateTime().AsTime()) {
			t.Errorf("%s: update_time stayed at %s", step.name, got.GetUpdateTime().AsTime())
		}
		step.then()
		want.SetUpdateTime(got.GetUpdateTime())
		if !proto.Equal(got, want) {
			t.Errorf("%s: %v, want %v", step.name, got, want)
		}
	}
	l.check(t, l.project, want, untouched)
}

// A link of another project is as good as none.
func TestUpdateAndDelete_OnlyTheProjectsOwn(t *testing.T) {
	l := newLinks(t)
	mine, theirs := l.create(t, l.project, signups()), l.create(t, l.other, signups())
	for name, id := range map[string]string{"another project's": theirs.GetId(), "none": xid.New().String()} {
		got, err := l.Update(t.Context(), l.project, insightsharesv1.UpdateRequest_builder{Id: &id, AllowDateChanges: proto.Bool(true)}.Build())
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("update %s = %v, %v, want ErrNotFound", name, got, err)
		}
		if err := l.Delete(t.Context(), l.project, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("delete %s = %v, want ErrNotFound", name, err)
		}
	}
	l.check(t, l.other, theirs)

	if err := l.Delete(t.Context(), l.project, mine.GetId()); err != nil {
		t.Fatal(err)
	}
	l.check(t, l.project)
	if err := l.Delete(t.Context(), l.project, mine.GetId()); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted twice: %v, want ErrNotFound", err)
	}
	if got, err := l.Open(t.Context(), mine.GetShareId(), sharelinks.Viewer{}, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Errorf("open a deleted one = %v, %v, want ErrNotFound", got, err)
	}
}

// Whoever made a link may leave, and the link stays.
func TestList_WithoutTheOneWhoMadeIt(t *testing.T) {
	l := newLinks(t)
	share := l.create(t, l.project, signups())
	l.exec(t, "delete from customers where id = $1", l.person)
	links, err := l.List(t.Context(), l.project)
	if err != nil || len(links) != 1 {
		t.Fatalf("links = %v, %v, want the one", links, err)
	}
	share.SetCreatorDisplayName("")
	share.SetUpdateTime(links[0].GetUpdateTime()) // taking the account away changed the row
	l.check(t, l.project, share)
}

func TestOpen(t *testing.T) {
	l := newLinks(t)
	req := signups()
	req.SetRollingRange(commonv1.RollingRange_ROLLING_RANGE_LAST_7_DAYS)
	req.SetViewMode(dashboardsv1.DashboardTileViewMode_DASHBOARD_TILE_VIEW_MODE_AREA)
	share := l.create(t, l.project, req)

	// 18:04 in Kolkata, whose day began at 18:30 the day before in UTC.
	opened, err := l.Open(t.Context(), share.GetShareId(), sharelinks.Viewer{}, at("2026-03-10T12:34:56Z"))
	if err != nil {
		t.Fatal(err)
	}
	if want := rangeOf("2026-03-02T18:30:00Z", "2026-03-10T12:34:00Z"); !proto.Equal(opened.TimeRange, want) || opened.RollingRange != commonv1.RollingRange_ROLLING_RANGE_LAST_7_DAYS || opened.ReportingTimezone != "Asia/Kolkata" || opened.AllowDateChanges {
		t.Errorf("opened %+v, want the last 7 days in Kolkata, and those only", opened)
	}
	d := opened.Dashboard
	if len(d.Tiles) != 1 || d.Dashboard.ID != share.GetId() || d.Dashboard.DisplayName != "Signups" || d.Dashboard.ProjectID != l.project || d.Dashboard.DefaultGranularity != "GRANULARITY_DAY" || d.Share != nil {
		t.Fatalf("its dashboard is %+v", d)
	}
	if tile := d.Tiles[0]; tile.ID != share.GetId() || tile.DashboardID != share.GetId() || tile.DisplayName != "Signups" || tile.ViewMode != "DASHBOARD_TILE_VIEW_MODE_AREA" || len(tile.InsightQuery) == 0 {
		t.Errorf("its tile is %+v", tile)
	}

	link, err := l.SharedLink(t.Context(), share.GetShareId())
	if err != nil || link != (sharelinks.Link{Token: share.GetShareId()}) {
		t.Errorf("link = %+v, %v, want one without a password", link, err)
	}
	if _, err := l.Update(t.Context(), l.project, insightsharesv1.UpdateRequest_builder{Id: proto.String(share.GetId()), Password: proto.String("a password")}.Build()); err != nil {
		t.Fatal(err)
	}
	if got, err := l.Open(t.Context(), share.GetShareId(), sharelinks.Viewer{}, time.Now()); !errors.Is(err, sharelinks.ErrLocked) || len(got.Dashboard.Tiles) != 0 {
		t.Errorf("open with a password = %+v, %v, want ErrLocked and nothing else", got, err)
	}
	if link, err := l.SharedLink(t.Context(), share.GetShareId()); err != nil || link.PasswordHash == "" {
		t.Errorf("link = %+v, %v, want its password's hash", link, err)
	}

	// From the moment somebody asks to delete the project, whatever is left of its rows.
	l.exec(t, "update projects set deletion_time = now() where id = $1", l.project)
	for name, token := range map[string]string{"of a deleted project": share.GetShareId(), "that never was": strings.Repeat("0", 64)} {
		if _, err := l.Open(t.Context(), token, sharelinks.Viewer{}, time.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("open one %s: %v, want ErrNotFound", name, err)
		}
		if _, err := l.SharedLink(t.Context(), token); !errors.Is(err, ErrNotFound) {
			t.Errorf("the link %s: %v, want ErrNotFound", name, err)
		}
	}
}

// On a 29 February the last 12 months have 366 days, one more than the hours of a week can be read over.
func TestALinkOnA29February(t *testing.T) {
	l := newLinks(t)
	req := signups()
	req.GetInsight().GetSpec().SetInsightType(insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR)
	req.SetRollingRange(commonv1.RollingRange_ROLLING_RANGE_LAST_12_MONTHS)
	now := at("2028-02-29T12:34:56Z")
	share, err := l.Create(t.Context(), l.project, "Asia/Kolkata", l.person, req, now)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := l.Open(t.Context(), share.GetShareId(), sharelinks.Viewer{}, now)
	if err != nil {
		t.Fatal(err)
	}
	asked, err := opened.Query(nil, unasked)
	if want := rangeOf("2027-03-01T18:30:00Z", "2028-02-29T12:34:00Z"); err != nil || !proto.Equal(opened.TimeRange, want) || !proto.Equal(asked.TimeRange, want) || asked.Granularity != day {
		t.Errorf("the page has %v, and asks for %+v, %v, want %v by the day for both", opened.TimeRange, asked, err, want)
	}
}

// A link that a later version made is still in the list, and its page says that the chart can't be shown.
func TestLinksThatThisVersionCantRead(t *testing.T) {
	for column, value := range map[string]string{
		"rolling_range": "ROLLING_RANGE_NEXT_WEEK",
		"insight_query": `{"insightType": "INSIGHT_TYPE_LATER"}`,
		"visualization": `{"logScale": "later"}`,
	} {
		t.Run(column, func(t *testing.T) {
			l := newLinks(t)
			req := signups()
			req.SetVisualization(dashboardsv1.VisualizationOptions_builder{LogScale: proto.Bool(true)}.Build())
			kept, share := l.create(t, l.project, signups()), l.create(t, l.project, req)
			l.exec(t, "update insight_shares set "+column+" = $1 where id = $2", value, share.GetId())

			want := proto.CloneOf(share)
			if column == "rolling_range" {
				want.ClearRollingRange()
			} else {
				want.ClearInsight()
				want.ClearVisualization()
			}
			got, err := l.List(t.Context(), l.project)
			if err != nil || len(got) != 2 {
				t.Fatalf("list = %v, %v, want both links", got, err)
			}
			want.SetUpdateTime(got[0].GetUpdateTime())
			if !proto.Equal(got[0], want) || !proto.Equal(got[1], kept) {
				t.Errorf("list = %v, want %v and %v", got, want, kept)
			}

			opened, err := l.Open(t.Context(), share.GetShareId(), sharelinks.Viewer{}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if readable := column != "rolling_range"; (opened.TimeRange != nil) != readable || (len(opened.Dashboard.Tiles[0].InsightQuery) > 0) != readable {
				t.Errorf("opened %+v", opened)
			}
			if _, err := opened.Query(nil, unasked); err != nil {
				t.Errorf("ask it: %v", err)
			}
		})
	}
}
