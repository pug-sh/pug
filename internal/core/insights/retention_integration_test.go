package insights_test

import (
	"fmt"
	"slices"
	"strings"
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

// A cohort nobody came back from is listed at 0, and $others counts its users too. Santiago's clocks
// skip midnight on 6 September. Nobody had done anything before, so it is everybody's first time ever.
func TestIntegration_RetentionKeepsCohortsNobodyCameBackFrom(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	executor := insights.NewExecutor(ch.Conn)
	const projectID, tz = "proj_retention", "America/Santiago"
	loc, err := time.LoadLocation(tz)
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour int) time.Time { return time.Date(2026, 9, day, hour, 0, 0, 0, loc) }

	for _, e := range []struct {
		user, kind, country string
		at                  time.Time
	}{
		{"payer", "signup", "CL", at(4, 10)},
		{"payer", "purchase", "CL", at(4, 12)},
		{"payer", "purchase", "CL", at(5, 12)},
		{"free", "signup", "CL", at(4, 11)},
		{"never", "signup", "PE", at(5, 10)},
		{"later", "signup", "AR", at(5, 11)},
		{"later", "purchase", "AR", at(8, 9)},
		{"gone", "signup", "BR", at(7, 10)},
	} {
		if err := insertAutoEvent(t.Context(), ch.Conn, projectID, uuid.NewString(), e.kind, e.user, e.at, variantStringMap(map[string]string{"$country": e.country})); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	for _, c := range []struct {
		name        string
		granularity insightsv1.Granularity
		byCountry   bool
		want        []string
	}{
		{"by day", insightsv1.Granularity_GRANULARITY_DAY, false, []string{
			"all, 2 users of 4 Sep: 50% on 4 Sep, 50% on 5 Sep",
			"all, 2 users of 5 Sep: 50% on 8 Sep",
			"all, 1 users of 7 Sep: 0% on 7 Sep",
		}},
		{"by week", insightsv1.Granularity_GRANULARITY_WEEK, false, []string{
			"all, 4 users of 30 Aug: 25% on 30 Aug, 25% on 6 Sep",
			"all, 1 users of 6 Sep: 0% on 6 Sep",
		}},
		{"by day and country", insightsv1.Granularity_GRANULARITY_DAY, true, []string{
			"CL, 2 users of 4 Sep: 50% on 4 Sep, 50% on 5 Sep",
			"$others, 2 users of 5 Sep: 50% on 8 Sep",
			"$others, 1 users of 7 Sep: 0% on 7 Sep",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(),
				Events: []*insightsv1.EventQuery{
					insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build(),
					insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()}.Build(),
				},
				RetentionMeasure: insightsv1.RetentionMeasure_RETENTION_MEASURE_CAME_BACK.Enum(),
			}.Build()
			if c.byCountry {
				spec.SetBreakdowns([]*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()})
				spec.SetBreakdownLimit(1)
			}
			for _, join := range []insightsv1.RetentionJoin{insightsv1.RetentionJoin_RETENTION_JOIN_UNSPECIFIED, insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER} {
				spec.SetRetentionJoin(join)
				resp, err := insights.ExecuteQuery(t.Context(), executor, projectID, insightsv1.QueryRequest_builder{
					Spec:        spec,
					TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(at(3, 15)), To: timestamppb.New(at(10, 0))}.Build(),
					Granularity: c.granularity.Enum(),
					Timezone:    proto.String(tz),
				}.Build(), at(20, 12))
				if err != nil {
					t.Fatalf("ExecuteQuery: %v", err)
				}
				if got := retentionPointsLines(t, resp.GetRetention(), loc); !slices.Equal(got, c.want) {
					t.Errorf("%s: got %q, want %q", join, got, c.want)
				}
			}
		})
	}
}

// retentionPointsLines writes an answer in points out. A point at 0 is left out beside others, as it may be missing.
func retentionPointsLines(t *testing.T, r *insightsv1.RetentionResult, loc *time.Location) []string {
	t.Helper()
	date := func(t time.Time) string { return t.In(loc).Format("2 Jan") }
	var lines []string
	for _, s := range r.GetSeries() {
		group := "all"
		for _, value := range s.GetBreakdown() {
			group = value
		}
		for _, cohort := range s.GetCohorts() {
			start, err := time.Parse(time.RFC3339, cohort.GetCohort())
			if err != nil {
				t.Fatal(err)
			}
			var points []string
			for _, p := range cohort.GetPoints() {
				if p.GetValue() > 0 || len(cohort.GetPoints()) == 1 {
					points = append(points, fmt.Sprintf("%v%% on %s", p.GetValue(), date(p.GetTime().AsTime())))
				}
			}
			lines = append(lines, fmt.Sprintf("%s, %v users of %s: %s", group, cohort.GetCohortSize(), date(start), strings.Join(points, ", ")))
		}
	}
	return lines
}

// People join by an event only when they had never done it before, and the rest is as for everybody who joins.
func TestIntegration_RetentionFirstEverInPoints(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	executor := insights.NewExecutor(ch.Conn)
	at := func(day, hour int) time.Time { return time.Date(2026, 1, day, hour, 0, 0, 0, time.UTC) }
	opened := func(user string, at time.Time, props ...string) action {
		return action{kind: "app_open", user: user, at: at, props: props}
	}

	for _, c := range []struct {
		name       string
		events     []action
		usOnly     bool
		everybody  []string
		firstTimer []string
	}{
		{"somebody who did it in December", []action{opened("ann", at(-11, 9)), opened("ann", at(1, 9)), opened("bob", at(1, 9)), opened("bob", at(2, 9))}, false,
			[]string{"all, 2 users of 1 Jan: 100% on 1 Jan, 50% on 2 Jan"}, []string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 2 Jan"}},
		// The range ends with January 3, wherever the clock is.
		{"what comes after the range", []action{opened("ann", at(1, 9)), opened("ann", at(3, 9)), opened("ann", at(4, 9)), opened("bob", at(4, 9))}, false,
			[]string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 3 Jan"}, []string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 3 Jan"}},
		{"twice a day", []action{opened("ann", at(1, 9)), opened("ann", at(1, 10)), opened("ann", at(2, 9)), opened("ann", at(2, 10))}, false,
			[]string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 2 Jan"}, []string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 2 Jan"}},
		// ann's first time was in India. bob comes back from there, which doesn't count.
		{"from one country", []action{opened("ann", at(1, 9), "$country", "IN"), opened("ann", at(2, 9), "$country", "US"),
			opened("bob", at(1, 9), "$country", "US"), opened("bob", at(2, 9), "$country", "IN"), opened("bob", at(3, 9), "$country", "US")}, true,
			[]string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 3 Jan", "all, 1 users of 2 Jan: 100% on 2 Jan"}, []string{"all, 1 users of 1 Jan: 100% on 1 Jan, 100% on 3 Jan"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			insertActions(t, ch.Conn, c.name, c.events...)
			for join, want := range map[insightsv1.RetentionJoin][]string{
				insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_IN_RANGE: c.everybody, insightsv1.RetentionJoin_RETENTION_JOIN_FIRST_EVER: c.firstTimer,
			} {
				spec := insightsv1.InsightQuerySpec_builder{
					InsightType:   insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(),
					Events:        []*insightsv1.EventQuery{insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("app_open")}.Build()}.Build()},
					RetentionJoin: join.Enum(),
				}.Build()
				if c.usOnly {
					spec.SetFilterGroups([]*insightsv1.FilterGroup{countryIsUS()})
				}
				resp, err := insights.ExecuteQuery(t.Context(), executor, c.name, insightsv1.QueryRequest_builder{
					Spec: spec, TimeRange: statsRange(at(1, 0), at(4, 0)), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
				}.Build(), at(2, 12))
				if err != nil {
					t.Fatal(err)
				}
				if got := retentionPointsLines(t, resp.GetRetention(), time.UTC); !slices.Equal(got, want) {
					t.Errorf("%s: got %q, want %q", join, got, want)
				}
			}
		})
	}
}
