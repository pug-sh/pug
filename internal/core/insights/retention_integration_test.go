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
// skip midnight on 6 September.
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
	date := func(t time.Time) string { return t.In(loc).Format("2 Jan") }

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
			"$others, 2 users of 5 Sep: 0% on 5 Sep, 50% on 8 Sep",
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
			resp, err := insights.ExecuteQuery(t.Context(), executor, projectID, insightsv1.QueryRequest_builder{
				Spec:        spec,
				TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(at(3, 15)), To: timestamppb.New(at(10, 0))}.Build(),
				Granularity: c.granularity.Enum(),
				Timezone:    proto.String(tz),
			}.Build(), at(20, 12))
			if err != nil {
				t.Fatalf("ExecuteQuery: %v", err)
			}

			var got []string
			for _, s := range resp.GetRetention().GetSeries() {
				country := s.GetBreakdown()["$country"]
				if country == "" {
					country = "all"
				}
				for _, cohort := range s.GetCohorts() {
					start, err := time.Parse(time.RFC3339, cohort.GetCohort())
					if err != nil {
						t.Fatal(err)
					}
					var points []string
					for _, p := range cohort.GetPoints() {
						points = append(points, fmt.Sprintf("%v%% on %s", p.GetValue(), date(p.GetTime().AsTime())))
					}
					got = append(got, fmt.Sprintf("%s, %v users of %s: %s", country, cohort.GetCohortSize(), date(start), strings.Join(points, ", ")))
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
