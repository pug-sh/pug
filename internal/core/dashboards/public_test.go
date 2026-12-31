package dashboards

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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
		if ListsPeople(insightsv1.InsightQuerySpec_builder{InsightType: kind.Enum()}.Build()) {
			t.Errorf("%s is left out of public links", name)
		}
	}
	for dimension, want := range map[insightsv1.TopKQuery_Dimension]bool{
		insightsv1.TopKQuery_DIMENSION_PROPERTY:   false,
		insightsv1.TopKQuery_DIMENSION_EVENT_KIND: false,
		insightsv1.TopKQuery_DIMENSION_USER:       true,
	} {
		if got := ListsPeople(rankingSpec(insightsv1.TopKQuery_builder{Dimension: dimension.Enum()})); got != want {
			t.Errorf("ListsPeople(%s) = %t, want %t", dimension, got, want)
		}
	}
}

// answered is a tile whose query ran, or failed for reason, as someone signed in or with only the link gets it.
func answered(t *testing.T, spec *insightsv1.InsightQuerySpec, outcome RenderedTile, signedIn bool) *dashboardsv1.RenderedTile {
	t.Helper()
	query, err := SpecMessageToMap(spec)
	if err != nil {
		t.Fatal(err)
	}
	outcome.Tile = dbread.DashboardTile{ID: "tile", Kind: int16(TileKindInsight), InsightQuery: query}
	return RenderedDashboardToRPC(t.Context(), RenderedDashboard{Tiles: []RenderedTile{outcome}, SignedIn: signedIn}).GetTiles()[0]
}

// filteredEverywhere has a filter wherever a query can hold one.
func filteredEverywhere() *insightsv1.InsightQuerySpec {
	filter := func(property string, values ...string) *commonv1.PropertyFilter {
		filter := commonv1.PropertyFilter_builder{Property: proto.String(property), Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum()}
		if len(values) == 1 {
			filter.Value = &values[0]
		} else {
			filter.Values = values
		}
		return filter.Build()
	}
	scope := func(kind, value string) *commonv1.EventFilter {
		return commonv1.EventFilter_builder{Kind: proto.String(kind), Filters: []*commonv1.PropertyFilter{filter("plan", value)}}.Build()
	}
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{
			insightsv1.EventQuery_builder{Event: scope("signup", "secret one")}.Build(),
			insightsv1.EventQuery_builder{Event: scope("signup", "secret two")}.Build(),
		},
		FilterGroups: []*insightsv1.FilterGroup{insightsv1.FilterGroup_builder{Filters: []*commonv1.PropertyFilter{
			filter("city", "secret two", "secret three", "secret two"), filter("plan", ""), filter("city"),
		}}.Build()},
		Session: insightsv1.SessionQuery_builder{Scope: scope("a", "secret four")}.Build(),
		UserFlow: insightsv1.UserFlowQuery_builder{
			Scope: scope("b", "secret five"), After: scope("f", "secret eight"), Before: scope("g", "secret two"), LeaveOut: []string{"secret nine", "secret four"},
		}.Build(),
		TopK:           insightsv1.TopKQuery_builder{Scope: scope("c", "secret six")}.Build(),
		Map:            insightsv1.MapQuery_builder{Scope: scope("d", "secret seven")}.Build(),
		RetentionSpend: insightsv1.RetentionSpend_builder{Event: scope("e", "secret one")}.Build(),
	}.Build()
}

// Whoever has only a link learns that a chart is filtered, not by what. Two filters that look for the same still do, as
// the page asks whether a retention chart's two events are the same one.
func TestRenderedDashboardToRPC_WithoutWhatAFilterLooksFor(t *testing.T) {
	spec := filteredEverywhere()
	for name, outcome := range map[string]RenderedTile{
		"an answer": {Result: &insightsv1.QueryResponse{}},
		"a failure": {ErrorMessage: "too slow", ErrorReason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW},
	} {
		t.Run(name, func(t *testing.T) {
			if got := answered(t, spec, outcome, true).GetTile().GetInsight().GetSpec(); !proto.Equal(got, spec) {
				t.Errorf("signed in: %v\nwant        %v", got, spec)
			}

			got := answered(t, spec, outcome, false)
			if json, err := protojson.Marshal(got); err != nil || strings.Contains(string(json), "secret") {
				t.Errorf("err %v, and the answer holds what a filter looks for: %s", err, json)
			}
			want := proto.CloneOf(spec)
			for i, value := range []string{"1", "2"} {
				want.GetEvents()[i].GetEvent().GetFilters()[0].SetValue(value)
			}
			want.GetFilterGroups()[0].GetFilters()[0].SetValues([]string{"2", "3", "2"})
			want.GetSession().GetScope().GetFilters()[0].SetValue("4")
			want.GetUserFlow().SetLeaveOut([]string{"5", "4"})
			want.GetUserFlow().GetScope().GetFilters()[0].SetValue("6")
			want.GetUserFlow().GetAfter().GetFilters()[0].SetValue("7")
			want.GetUserFlow().GetBefore().GetFilters()[0].SetValue("2")
			want.GetTopK().GetScope().GetFilters()[0].SetValue("8")
			want.GetMap().GetScope().GetFilters()[0].SetValue("9")
			want.GetRetentionSpend().GetEvent().GetFilters()[0].SetValue("1")
			if got := got.GetTile().GetInsight().GetSpec(); !proto.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
		})
	}
}

// Every text a query can hold, and whether someone with only a link gets it. What the page draws, they do: a name that
// isn't on the chart belongs behind a mask.
func TestEveryTextOfAQueryIsDecided(t *testing.T) {
	const drawn, masked = "drawn", "masked"
	decided := map[protoreflect.FullName]string{
		"common.v1.PropertyFilter.value":                         masked,
		"common.v1.PropertyFilter.values":                        masked,
		"common.v1.PropertyFilter.property":                      drawn,
		"common.v1.EventFilter.kind":                             drawn,
		"shared.insights.v1.EventQuery.aggregation_property":     drawn,
		"shared.insights.v1.Breakdown.property":                  drawn,
		"shared.insights.v1.InsightQuerySpec.same_properties":    drawn,
		"shared.insights.v1.UserFlowQuery.node_property":         drawn,
		"shared.insights.v1.UserFlowQuery.leave_out":             masked, // what was left out isn't on the chart
		"shared.insights.v1.TopKQuery.property":                  drawn,
		"shared.insights.v1.TopKQuery.metric_property":           drawn,
		"shared.insights.v1.MapQuery.metric_property":            drawn,
		"shared.insights.v1.Formula.expression":                  drawn,
		"shared.insights.v1.Formula.name":                        drawn,
		"shared.insights.v1.RetentionSpend.amount_property":      drawn,
		"shared.insights.v1.RetentionSpend.breakdown_properties": drawn,
	}
	found := map[protoreflect.FullName]bool{}
	seen := map[protoreflect.FullName]bool{}
	var walk func(protoreflect.MessageDescriptor)
	walk = func(message protoreflect.MessageDescriptor) {
		if seen[message.FullName()] {
			return
		}
		seen[message.FullName()] = true
		for i := range message.Fields().Len() {
			field := message.Fields().Get(i)
			switch {
			case field.Message() != nil:
				walk(field.Message())
			case field.Kind() == protoreflect.StringKind || field.Kind() == protoreflect.BytesKind:
				found[field.FullName()] = true
			}
		}
	}
	walk((&insightsv1.InsightQuerySpec{}).ProtoReflect().Descriptor())
	for _, name := range slices.Sorted(maps.Keys(found)) {
		if decided[name] == "" {
			t.Errorf("%s: decide here whether someone with only a link gets it, and mask it in public.go if not", name)
		}
	}
	for name := range decided {
		if !found[name] {
			t.Errorf("%s is in no query any more", name)
		}
	}
}

// trendOf is a trend whose events are named by kind, a leading "-" for a hidden one, with a series for each and two for
// a breakdown's values, and what its formulas are.
func trendOf(kinds []string, formulas ...string) (*insightsv1.InsightQuerySpec, *insightsv1.QueryResponse) {
	spec := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum()}
	var series []*insightsv1.TrendSeries
	for i, kind := range kinds {
		name, hidden := strings.CutPrefix(kind, "-")
		event := insightsv1.EventQuery_builder{
			Event:               commonv1.EventFilter_builder{Kind: &name, Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{Property: proto.String("plan"), Value: proto.String("1")}.Build()}}.Build(),
			Aggregation:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
			AggregationProperty: proto.String("price"),
		}
		if hidden {
			event.Hidden = &hidden
		}
		spec.Events = append(spec.Events, event.Build())
		for _, city := range []string{"x", "y"} {
			series = append(series, insightsv1.TrendSeries_builder{
				EventKind: &name, EventIndex: proto.Int32(int32(i)), Breakdown: map[string]string{"city": city}, Total: proto.Float64(float64(i)),
			}.Build())
		}
	}
	for _, expression := range formulas {
		spec.Formulas = append(spec.Formulas, insightsv1.Formula_builder{Expression: &expression}.Build())
	}
	return spec.Build(), insightsv1.QueryResponse_builder{
		Trends:     insightsv1.TrendsResult_builder{Series: series}.Build(),
		ComputedAt: timestamppb.New(time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)),
	}.Build()
}

// A line that is hidden and in no formula is nowhere on the page, so it doesn't go there either. Its place stays: the
// formulas and the other lines go by it. So does its name where a line that is drawn shares it, since the page numbers
// the lines of one name.
func TestRenderedDashboardToRPC_WithoutLinesNobodySees(t *testing.T) {
	for name, c := range map[string]struct {
		kinds    []string
		formulas []string
		gone     map[int]string // the events that have nothing left but the name here
	}{
		"nothing is hidden":                     {kinds: []string{"signup", "order"}, formulas: []string{"B / A"}},
		"a formula reads what is hidden":        {kinds: []string{"-signup", "-order"}, formulas: []string{"b / a"}},
		"one that no formula reads":             {kinds: []string{"-signup", "-order", "-refund", "visit"}, formulas: []string{"A * 2", "D"}, gone: map[int]string{1: "(hidden)", 2: "(hidden)"}},
		"its name is that of a line in view":    {kinds: []string{"-signup", "signup", "-order", "order", "-order"}, formulas: []string{"B", "C + 1"}, gone: map[int]string{0: "signup", 4: "order"}},
		"its name is only that of another gone": {kinds: []string{"visit", "-order", "-order"}, formulas: []string{"A"}, gone: map[int]string{1: "(hidden)", 2: "(hidden)"}},
		"hidden, of any kind":                   {kinds: []string{"visit", "-"}, formulas: []string{"A"}, gone: map[int]string{1: "(hidden)"}},
		// An event without a name is one of any kind, and the page numbers those too.
		"one of any kind is in view":     {kinds: []string{"-signup", ""}, formulas: []string{"B"}, gone: map[int]string{0: "(hidden)"}},
		"of any kind, as is one in view": {kinds: []string{"-", ""}, formulas: []string{"B"}, gone: map[int]string{0: ""}},
		// The page shows hidden lines while none of the formulas can be drawn.
		"no formula can be drawn":           {kinds: []string{"-signup", "-order"}, formulas: []string{"A +", "Z"}},
		"only one of two formulas is drawn": {kinds: []string{"-signup", "-order"}, formulas: []string{"A", "B +"}, gone: map[int]string{1: "(hidden)"}},
	} {
		t.Run(name, func(t *testing.T) {
			spec, result := trendOf(c.kinds, c.formulas...)
			stored := proto.CloneOf(result)
			if got := answered(t, spec, RenderedTile{Result: result}, true); !proto.Equal(got.GetTile().GetInsight().GetSpec(), spec) || !proto.Equal(got.GetResult(), stored) {
				t.Errorf("signed in: %v", got)
			}

			wantSpec, wantResult := proto.CloneOf(spec), proto.CloneOf(result)
			events := wantSpec.GetEvents()
			for i, kind := range c.gone {
				events[i] = insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: &kind}.Build(), Hidden: proto.Bool(true)}.Build()
			}
			wantResult.GetTrends().SetSeries(slices.DeleteFunc(wantResult.GetTrends().GetSeries(), func(series *insightsv1.TrendSeries) bool {
				_, gone := c.gone[int(series.GetEventIndex())]
				return gone
			}))
			got := answered(t, spec, RenderedTile{Result: result}, false)
			if !proto.Equal(got.GetTile().GetInsight().GetSpec(), wantSpec) {
				t.Errorf("its query is %v\nwant         %v", got.GetTile().GetInsight().GetSpec(), wantSpec)
			}
			if !proto.Equal(got.GetResult(), wantResult) {
				t.Errorf("its lines are %v\nwant          %v", got.GetResult(), wantResult)
			}
			if !proto.Equal(result, stored) {
				t.Error("it took them from the answer that others read too")
			}

			failed := RenderedTile{ErrorMessage: "too slow", ErrorReason: commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW}
			if got := answered(t, spec, failed, false); !proto.Equal(got.GetTile().GetInsight().GetSpec(), wantSpec) {
				t.Errorf("after a failure its query is %v\nwant                       %v", got.GetTile().GetInsight().GetSpec(), wantSpec)
			}
		})
	}
}

// A saved event's name is what a customer typed, so the page gets only those of the lines it draws.
func TestRenderedDashboardToRPC_NamesOnlyTheSavedEventsInView(t *testing.T) {
	const signedUp, demo = "@d5l0a1b2c3d4e5f6g7h8", "@d5l0a1b2c3d4e5f6g7h9"
	names := map[string]string{signedUp: "Signed up", demo: "Asked for a demo"}
	for name, c := range map[string]struct {
		kinds, formulas []string
		want            map[string]string
	}{
		"both in view":                  {[]string{signedUp, demo}, nil, names},
		"one is hidden":                 {[]string{signedUp, "-" + demo}, []string{"A"}, map[string]string{signedUp: "Signed up"}},
		"one is hidden and in view":     {[]string{signedUp, "-" + signedUp, "-" + demo}, []string{"A"}, map[string]string{signedUp: "Signed up"}},
		"a formula reads the hidden":    {[]string{"-" + signedUp, "-" + demo}, []string{"A / B"}, names},
		"both hidden behind an event's": {[]string{"visit", "-" + signedUp, "-" + demo}, []string{"A"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			spec, result := trendOf(c.kinds, c.formulas...)
			result.SetEventNames(maps.Clone(names))
			if got := answered(t, spec, RenderedTile{Result: result}, true).GetResult().GetEventNames(); !maps.Equal(got, names) {
				t.Errorf("signed in: %v, want %v", got, names)
			}
			if got := answered(t, spec, RenderedTile{Result: result}, false).GetResult().GetEventNames(); !maps.Equal(got, c.want) {
				t.Errorf("names = %v, want %v", got, c.want)
			}
			if !maps.Equal(result.GetEventNames(), names) {
				t.Error("it took them from the answer that others read too")
			}
		})
	}
}

// A refusal can quote the query. A limit's words are pug's own.
func TestRenderedDashboardToRPC_SaysNothingOfTheQueryItRefused(t *testing.T) {
	const said = "said of the query"
	own := []commonerrorsv1.ErrorReason{
		commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_SLOW,
		commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_TOO_MUCH_MEMORY,
		commonerrorsv1.ErrorReason_ERROR_REASON_QUERY_OUT_OF_TIME,
		commonerrorsv1.ErrorReason_ERROR_REASON_TOO_MANY_QUERIES,
		commonerrorsv1.ErrorReason_ERROR_REASON_INTERNAL,
		commonerrorsv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED,
	}
	spec, _ := trendOf([]string{"signup"})
	for number, name := range commonerrorsv1.ErrorReason_name {
		reason := commonerrorsv1.ErrorReason(number)
		failed := RenderedTile{ErrorMessage: said, ErrorReason: reason}
		if got := answered(t, spec, failed, true); got.GetErrorMessage() != said || got.GetErrorReason() != reason {
			t.Errorf("%s, signed in: %q, %s", name, got.GetErrorMessage(), got.GetErrorReason())
		}
		want := cantBeShown
		if slices.Contains(own, reason) {
			want = said
		}
		if got := answered(t, spec, failed, false); got.GetErrorMessage() != want || got.GetErrorReason() != reason {
			t.Errorf("%s: %q, %s, want %q and the reason", name, got.GetErrorMessage(), got.GetErrorReason(), want)
		}
	}
}
