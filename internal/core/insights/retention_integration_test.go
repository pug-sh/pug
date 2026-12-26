package insights_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/testutil"
	"github.com/pug-sh/pug/internal/tzx"
)

// The app reads a cohort's points by position, so every cohort has one for each day or week since its
// own, with or without buyers. Santiago's clocks skip midnight on 6 September.
func TestIntegration_RetentionHasEveryCohortAndDay(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	ch := testutil.SetupClickHouse(t)
	executor := insights.NewExecutor(ch.Conn)
	const projectID, tz = "proj_retention_gaps", "America/Santiago"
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

	const day, week = insightsv1.Granularity_GRANULARITY_DAY, insightsv1.Granularity_GRANULARITY_WEEK
	byCountry := []*insightsv1.Breakdown{insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build()}
	for _, c := range []struct {
		name        string
		now         time.Time
		granularity insightsv1.Granularity
		breakdowns  []*insightsv1.Breakdown
		want        []string
	}{
		{"a range that is over", at(20, 12), day, nil, []string{
			"all, 4 September, 2 users: 50 50 0 0 0 0",
			"all, 5 September, 2 users: 0 0 0 50 0",
			"all, 7 September, 1 users: 0 0 0",
		}},
		{"a day that hasn't begun has no value", at(8, 12), day, nil, []string{
			"all, 4 September, 2 users: 50 50 0 0 0",
			"all, 5 September, 2 users: 0 0 0 50",
			"all, 7 September, 1 users: 0 0",
		}},
		{"unless a device's clock is ahead", at(6, 12), day, nil, []string{
			"all, 4 September, 2 users: 50 50 0 0 0",
			"all, 5 September, 2 users: 0 0 0 50",
			"all, 7 September, 1 users: 0 0",
		}},
		{"a range that hasn't begun has all its days", at(2, 12), day, nil, []string{
			"all, 4 September, 2 users: 50 50 0 0 0 0",
			"all, 5 September, 2 users: 0 0 0 50 0",
			"all, 7 September, 1 users: 0 0 0",
		}},
		{"by country", at(20, 12), day, byCountry, []string{
			"CL, 4 September, 2 users: 50 50 0 0 0 0",
			"$others, 5 September, 2 users: 0 0 0 50 0",
			"$others, 7 September, 1 users: 0 0 0",
		}},
		{"by week", at(20, 12), week, nil, []string{
			"all, 30 August, 4 users: 25 25",
			"all, 6 September, 1 users: 0",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := insightsv1.InsightQuerySpec_builder{
				InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(),
				Events: []*insightsv1.EventQuery{
					insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("signup")}.Build()}.Build(),
					insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String("purchase")}.Build()}.Build(),
				},
				Breakdowns: c.breakdowns,
			}.Build()
			if c.breakdowns != nil {
				spec.SetBreakdownLimit(1)
			}
			resp, err := insights.ExecuteQuery(t.Context(), executor, projectID, insightsv1.QueryRequest_builder{
				Spec:        spec,
				TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(at(3, 15)), To: timestamppb.New(at(10, 0))}.Build(),
				Granularity: c.granularity.Enum(),
				Timezone:    proto.String(tz),
			}.Build(), c.now)
			if err != nil {
				t.Fatalf("ExecuteQuery: %v", err)
			}

			days := 1
			if c.granularity == week {
				days = 7
			}
			var got []string
			for _, s := range resp.GetRetention().GetSeries() {
				country := s.GetBreakdown()["$country"]
				if country == "" {
					country = "all"
				}
				for _, cohort := range s.GetCohorts() {
					start, err := time.ParseInLocation(time.RFC3339, cohort.GetCohort(), loc)
					if err != nil {
						t.Fatal(err)
					}
					line := fmt.Sprintf("%s, %s, %v users:", country, start.Format("2 January"), cohort.GetCohortSize())
					for i, p := range cohort.GetPoints() {
						line += fmt.Sprintf(" %v", p.GetValue())
						if want := tzx.DayStart(loc, start.Year(), start.Month(), start.Day()+i*days); !p.GetTime().AsTime().Equal(want) {
							t.Errorf("%s, point %d is at %s, want %s", line, i, p.GetTime().AsTime().In(loc), want)
						}
					}
					got = append(got, line)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
