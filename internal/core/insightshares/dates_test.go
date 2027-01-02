package insightshares

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coredashboards "github.com/pug-sh/pug/internal/core/dashboards"
	"github.com/pug-sh/pug/internal/deps/postgres"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

const (
	unasked = insightsv1.Granularity_GRANULARITY_UNSPECIFIED
	minute  = insightsv1.Granularity_GRANULARITY_MINUTE
	hour    = insightsv1.Granularity_GRANULARITY_HOUR
	day     = insightsv1.Granularity_GRANULARITY_DAY
	week    = insightsv1.Granularity_GRANULARITY_WEEK
	month   = insightsv1.Granularity_GRANULARITY_MONTH
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func rangeOf(from, to string) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(at(from)), To: timestamppb.New(at(to))}.Build()
}

func named(name commonv1.RollingRange) pgtype.Text { return postgres.NewText(name.String()) }

func TestOwnDates(t *testing.T) {
	const last7Days, yesterday = commonv1.RollingRange_ROLLING_RANGE_LAST_7_DAYS, commonv1.RollingRange_ROLLING_RANGE_YESTERDAY
	const today = commonv1.RollingRange_ROLLING_RANGE_TODAY
	from, to := postgres.NewTimestamptz(at("2026-03-01T00:00:00Z")), postgres.NewTimestamptz(at("2026-03-09T00:00:00Z"))
	for name, c := range map[string]struct {
		rolling  pgtype.Text
		from, to pgtype.Timestamptz
		now      string
		want     [3]string // from, to and now
	}{
		// Now is the end of a range that ends now, or the daily rollup wouldn't serve it.
		"to now":                   {rolling: named(last7Days), now: "2026-03-10T12:34:56.789Z", want: [3]string{"2026-03-03T00:00:00Z", "2026-03-10T12:34:00Z", "2026-03-10T12:34:00Z"}},
		"in its first minute":      {rolling: named(today), now: "2026-03-10T00:00:56.789Z", want: [3]string{"2026-03-10T00:00:00Z", "2026-03-10T00:00:56.789Z", "2026-03-10T00:00:56.789Z"}},
		"that is over":             {rolling: named(yesterday), now: "2026-03-10T12:34:56.789Z", want: [3]string{"2026-03-09T00:00:00Z", "2026-03-09T23:59:59.999Z", "2026-03-10T12:34:00Z"}},
		"that stays, and is over":  {from: from, to: to, now: "2026-03-10T12:34:56.789Z", want: [3]string{"2026-03-01T00:00:00Z", "2026-03-09T00:00:00Z", "2026-03-10T12:34:56.789Z"}},
		"that stays, and goes on":  {from: from, to: to, now: "2026-03-04T12:34:56.789Z", want: [3]string{"2026-03-01T00:00:00Z", "2026-03-09T00:00:00Z", "2026-03-04T12:34:56.789Z"}},
		"that isn't known":         {rolling: postgres.NewText("ROLLING_RANGE_NEXT_WEEK"), now: "2026-03-10T12:34:56Z"},
		"that a mistake left open": {rolling: named(commonv1.RollingRange_ROLLING_RANGE_UNSPECIFIED), now: "2026-03-10T12:34:56Z"},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := ownDates(t.Context(), nil, c.rolling, c.from, c.to, at(c.now), time.UTC)
			if c.want[0] == "" {
				if ok {
					t.Fatalf("dates = %v, want none", got)
				}
				return
			}
			if !ok || !got.from.Equal(at(c.want[0])) || !got.to.Equal(at(c.want[1])) || !got.now.Equal(at(c.want[2])) {
				t.Errorf("dates = %v, %t, want %v", got, ok, c.want)
			}
		})
	}
}

// A range that moves along can grow past 365 days, with a 29 February or when the clocks go back twice. A chart that can't
// have more then starts at the first day that fits, and any other keeps every day.
func TestOwnDates_OfMoreThan365Days(t *testing.T) {
	const last12Months, thisYear = commonv1.RollingRange_ROLLING_RANGE_LAST_12_MONTHS, commonv1.RollingRange_ROLLING_RANGE_THIS_YEAR
	hours := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR.Enum()}.Build()
	days := insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_RETENTION.Enum(), RetentionRollingDays: proto.Bool(true)}.Build()
	ranges := proto.CloneOf(days)
	ranges.SetRetentionDayRanges([]*insightsv1.RetentionDayRange{{}})
	line := trends(nil, count("signup"))

	for name, c := range map[string]struct {
		spec             *insightsv1.InsightQuerySpec
		rolling          commonv1.RollingRange
		zone, now, start string
	}{
		"weekday and hour, the last 12 months": {hours, last12Months, "UTC", "2028-02-29T12:34:56Z", "2027-03-02T00:00:00Z"},
		"24-hour days, the last 12 months":     {days, last12Months, "UTC", "2028-02-29T12:34:56Z", "2027-03-02T00:00:00Z"},
		"ranges of days, the last 12 months":   {ranges, last12Months, "UTC", "2028-02-29T12:34:56Z", "2027-03-01T00:00:00Z"},
		"a line, the last 12 months":           {line, last12Months, "UTC", "2028-02-29T12:34:56Z", "2027-03-01T00:00:00Z"},
		"weekday and hour, this year":          {hours, thisYear, "UTC", "2028-12-31T12:34:56Z", "2028-01-02T00:00:00Z"},
		"24-hour days, this year":              {days, thisYear, "UTC", "2028-12-31T12:34:56Z", "2028-01-02T00:00:00Z"},
		"a line, this year":                    {line, thisYear, "UTC", "2028-12-31T12:34:56Z", "2028-01-01T00:00:00Z"},
		"365 days and no more":                 {hours, last12Months, "UTC", "2028-02-29T00:00:56Z", "2027-03-01T00:00:00Z"},
		// Both days on which the clocks went back are in it, so it has 366 days and 50 minutes, and a day less isn't enough.
		"the clocks went back twice": {hours, last12Months, "Europe/Berlin", "2024-10-27T22:50:56Z", "2023-10-29T23:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			loc, err := time.LoadLocation(c.zone)
			if err != nil {
				t.Fatal(err)
			}
			now := at(c.now)
			got, ok := ownDates(t.Context(), c.spec, named(c.rolling), pgtype.Timestamptz{}, pgtype.Timestamptz{}, now, loc)
			if !ok || !got.from.Equal(at(c.start)) || !got.to.Equal(now.Truncate(time.Minute)) {
				t.Errorf("dates = %s to %s, %t, want %s to this minute", got.from, got.to, ok, c.start)
			}
		})
	}
}

// The bars are those that Insights draws the chart with, whatever kind of chart it is.
func TestFitted(t *testing.T) {
	kind := func(k insightsv1.InsightType) *insightsv1.InsightQuerySpec {
		return insightsv1.InsightQuerySpec_builder{InsightType: k.Enum()}.Build()
	}
	const retention = insightsv1.InsightType_INSIGHT_TYPE_RETENTION
	ranges := insightsv1.InsightQuerySpec_builder{InsightType: retention.Enum(), RetentionDayRanges: []*insightsv1.RetentionDayRange{{}}}.Build()
	rolling := insightsv1.InsightQuerySpec_builder{InsightType: retention.Enum(), RetentionRollingDays: proto.Bool(true)}.Build()
	both := insightsv1.InsightQuerySpec_builder{InsightType: retention.Enum(), RetentionRollingDays: proto.Bool(true), RetentionDayRanges: []*insightsv1.RetentionDayRange{{}}}.Build()
	for name, c := range map[string]struct {
		spec         *insightsv1.InsightQuerySpec
		days         int
		picked, want insightsv1.Granularity
	}{
		"what was picked":                      {kind(insightsv1.InsightType_INSIGHT_TYPE_TRENDS), 14, hour, hour},
		"the next that fits":                   {kind(insightsv1.InsightType_INSIGHT_TYPE_TRENDS), 15, hour, day},
		"how often has no bars":                {kind(insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN), 3, hour, day},
		"how often over years":                 {kind(insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN), 400, month, week},
		"weekday and hour has no bars":         {kind(insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR), 60, month, day},
		"new and lost by the hour":             {kind(insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST), 7, hour, day},
		"new and lost by the month":            {kind(insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST), 60, month, month},
		"retention by the week":                {kind(retention), 60, week, week},
		"ranges of days by the hour":           {ranges, 7, hour, day},
		"ranges of days by the week":           {ranges, 60, week, week},
		"ranges of days by the month":          {ranges, 60, month, month},
		"24-hour days by the week":             {rolling, 60, week, day},
		"24-hour days over more than a year":   {rolling, 400, week, week},
		"ranges of 24-hour days, by the week":  {both, 60, week, week},
		"ranges of 24-hour days, by the hour":  {both, 7, hour, day},
		"a chart that this version can't read": {nil, 15, hour, day},
	} {
		t.Run(name, func(t *testing.T) {
			to := at("2026-12-01T00:00:00Z")
			own := dates{from: to.AddDate(0, 0, -c.days), to: to, loc: time.UTC}
			if got := own.fitted(c.spec, c.picked); got != c.want {
				t.Errorf("fitted = %s, want %s", got, c.want)
			}
		})
	}
}

// A chart without bars starts where the app starts it, whichever granularity somebody picked.
func TestDrawn_WithoutBars(t *testing.T) {
	raw, err := os.ReadFile("../rollingrange/testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var moments []struct {
		Zone   string
		Now    time.Time
		Ranges map[string]struct {
			From, To time.Time
			NoBars   string `json:"NO_BARS"` // what it is asked by, and its start; by DAY from From where it is left out
		}
	}
	if err := json.Unmarshal(raw, &moments); err != nil {
		t.Fatal(err)
	}
	moved := 0
	for _, m := range moments {
		loc, err := time.LoadLocation(m.Zone)
		if err != nil {
			t.Fatal(err)
		}
		for name, c := range m.Ranges {
			asked, start := "DAY", c.From
			if c.NoBars != "" {
				word, moment, _ := strings.Cut(c.NoBars, " ")
				asked, start = word, at(moment)
				moved++
			}
			own := dates{from: c.From, to: c.To, loc: loc}
			for _, kind := range []insightsv1.InsightType{insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN, insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR} {
				spec := insightsv1.InsightQuerySpec_builder{InsightType: kind.Enum()}.Build()
				for _, picked := range []insightsv1.Granularity{hour, day, week, month} {
					g := own.fitted(spec, picked)
					if got := own.drawn(spec, g); "GRANULARITY_"+asked != g.String() || !got.GetFrom().AsTime().Equal(start) || !got.GetTo().AsTime().Equal(c.To) {
						t.Errorf("%s %s %s, %s picked by the %s: %s from %s, want %s from %s", m.Zone, m.Now, name, kind, picked, g, got.GetFrom().AsTime(), asked, start)
					}
				}
			}
		}
	}
	if moved == 0 {
		t.Error("in no case does the start move")
	}
}

func TestOpened_Query(t *testing.T) {
	// 2026-03-10 is a Tuesday.
	own := dates{from: at("2026-03-10T05:15:00Z"), to: at("2026-03-24T05:15:00Z"), now: at("2026-03-24T05:15:00Z"), loc: time.UTC}
	opened := Opened{
		ReportingTimezone: "UTC", TimeRange: rangeOf("2026-03-10T05:15:00Z", "2026-03-24T05:15:00Z"),
		spec: insightsv1.InsightQuerySpec_builder{InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum()}.Build(), granularity: day, own: own,
	}
	other := rangeOf("2025-01-01T00:00:00Z", "2025-02-01T00:00:00Z")

	for name, c := range map[string]struct {
		timeRange   *commonv1.TimeRange
		granularity insightsv1.Granularity
	}{
		"other dates":          {timeRange: other},
		"another granularity":  {granularity: week},
		"both":                 {other, week},
		"its own dates":        {timeRange: opened.TimeRange},
		"its own granularity":  {granularity: day},
		"an empty range":       {timeRange: &commonv1.TimeRange{}},
		"a granularity unread": {granularity: 1000},
	} {
		if got, err := opened.Query(c.timeRange, c.granularity); !errors.Is(err, ErrDatesFixed) {
			t.Errorf("%s: %v, %v, want ErrDatesFixed", name, got, err)
		}
	}

	ownByDay := coredashboards.DashboardQueryOverrides{TimeRange: rangeOf("2026-03-10T00:00:00Z", "2026-03-24T05:15:00Z"), Granularity: day, Timezone: "UTC", Now: own.now}
	check := func(what string, timeRange *commonv1.TimeRange, granularity insightsv1.Granularity, want coredashboards.DashboardQueryOverrides) {
		t.Helper()
		got, err := opened.Query(timeRange, granularity)
		if err != nil || !proto.Equal(got.TimeRange, want.TimeRange) || got.Granularity != want.Granularity || got.Timezone != want.Timezone || !got.Now.Equal(want.Now) || got.SignedIn {
			t.Errorf("%s: %+v, %v, want %+v", what, got, err, want)
		}
	}
	check("nothing asked, dates fixed", nil, unasked, ownByDay)
	opened.AllowDateChanges = true
	check("nothing asked", nil, unasked, ownByDay)
	check("by the week", nil, week, coredashboards.DashboardQueryOverrides{TimeRange: rangeOf("2026-03-09T00:00:00Z", "2026-03-24T05:15:00Z"), Granularity: week, Timezone: "UTC", Now: own.now})
	// Too long a range for a granularity is the chart's to refuse, with its reason.
	check("by the minute", nil, minute, coredashboards.DashboardQueryOverrides{TimeRange: opened.TimeRange, Granularity: minute, Timezone: "UTC", Now: own.now})
	// Other dates come as somebody picked them, so they are drawn like a dashboard's: at the exact clock.
	check("other dates", other, unasked, coredashboards.DashboardQueryOverrides{TimeRange: other, Granularity: day, Timezone: "UTC"})
	check("other dates by the week", other, week, coredashboards.DashboardQueryOverrides{TimeRange: other, Granularity: week, Timezone: "UTC"})
}
