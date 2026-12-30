package rollingrange

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

const (
	minute = insightsv1.Granularity_GRANULARITY_MINUTE
	hour   = insightsv1.Granularity_GRANULARITY_HOUR
	day    = insightsv1.Granularity_GRANULARITY_DAY
	week   = insightsv1.Granularity_GRANULARITY_WEEK
	month  = insightsv1.Granularity_GRANULARITY_MONTH
)

// The dates and first bars in testdata/cases.json are the app's own answers: its code wrote them. Where a zone changes its
// clocks, they are of days gone by. The rules for days to come can still change, and two machines then disagree.
func TestCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var moments []struct {
		Zone   string
		Now    time.Time
		Ranges map[string]struct {
			From, To time.Time
			// What the chart is drawn with when somebody picks this, as "<granularity> <start>": by what they picked and from
			// From where it is left out.
			Hour, Day, Week, Month string
		}
	}
	if err := json.Unmarshal(raw, &moments); err != nil {
		t.Fatal(err)
	}

	names := map[string]bool{}
	for _, m := range moments {
		loc, err := time.LoadLocation(m.Zone)
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range m.Ranges {
			names[name] = true
			t.Run(m.Zone+" "+m.Now.Format(time.RFC3339)+" "+name, func(t *testing.T) {
				from, to, ok := Dates(commonv1.RollingRange(commonv1.RollingRange_value["ROLLING_RANGE_"+name]), m.Now, loc)
				if !ok || !from.Equal(want.From) || !to.Equal(want.To) {
					t.Fatalf("Dates = %s, %s, %t, want %s, %s", utc(from), utc(to), ok, utc(want.From), utc(want.To))
				}
				for picked, wantStart := range map[insightsv1.Granularity]string{hour: want.Hour, day: want.Day, week: want.Week, month: want.Month} {
					if wantStart == "" {
						wantStart = short(picked) + " " + utc(from)
					}
					fitted := Fit(picked, from, to)
					if got := short(fitted) + " " + utc(FirstBar(fitted, from, to, loc)); got != wantStart {
						t.Errorf("by the %s = %s, want %s", short(picked), got, wantStart)
					}
				}
			})
		}
	}
	for number, name := range commonv1.RollingRange_name {
		if name := name[len("ROLLING_RANGE_"):]; number != 0 && !names[name] {
			t.Errorf("no case has %s", name)
		}
	}
}

func utc(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func short(g insightsv1.Granularity) string { return g.String()[len("GRANULARITY_"):] }

func TestDates_AnUnknownName(t *testing.T) {
	for _, name := range []commonv1.RollingRange{commonv1.RollingRange_ROLLING_RANGE_UNSPECIFIED, 1000} {
		if from, to, ok := Dates(name, time.Now(), time.UTC); ok {
			t.Errorf("Dates(%d) = %s, %s, want none", name, from, to)
		}
	}
}

// When Egypt's clocks went back on 29 October 2026, midnight became 23:00 again, so the day had 25 hours.
func TestDates_ADayWhoseLastHourComesTwice(t *testing.T) {
	cairo, err := time.LoadLocation("Africa/Cairo")
	if err != nil {
		t.Fatal(err)
	}
	from, to, _ := Dates(commonv1.RollingRange_ROLLING_RANGE_YESTERDAY, time.Date(2026, 10, 30, 15, 0, 0, 0, time.UTC), cairo)
	if got, want := to.Sub(from), 25*time.Hour-time.Millisecond; got != want {
		t.Errorf("yesterday lasts %s, want %s", got, want)
	}
	// Its two hours from 23:00 on are two bars.
	first := time.Date(2026, 10, 29, 20, 0, 0, 0, time.UTC)
	for _, start := range []time.Time{first, first.Add(time.Hour)} {
		if got := FirstBar(hour, start.Add(40*time.Minute), to, cairo); !got.Equal(start) {
			t.Errorf("the hour at %s starts at %s, want %s", utc(start.Add(40*time.Minute)), utc(got), utc(start))
		}
	}
}

// A chart starts with a part of a bar, as in the app, where a whole one would make its range too long.
func TestFirstBar_OfARangeAsLongAsItCanBe(t *testing.T) {
	from := time.Date(2026, 3, 10, 5, 15, 30, 0, time.UTC)
	for g, whole := range map[insightsv1.Granularity]time.Time{
		minute: time.Date(2026, 3, 10, 5, 15, 0, 0, time.UTC), // the app doesn't offer it, so no case of its own has it
		hour:   time.Date(2026, 3, 10, 5, 0, 0, 0, time.UTC),
	} {
		for _, c := range []struct{ to, want time.Time }{
			{whole.Add(longest[g]), whole},
			{whole.Add(longest[g] + time.Second), from},
		} {
			if got := FirstBar(g, from, c.to, time.UTC); !got.Equal(c.want) {
				t.Errorf("by the %s, the chart to %s starts at %s, want %s", short(g), utc(c.to), utc(got), utc(c.want))
			}
		}
	}
}

// Fits refuses what the contract refuses, and nothing else.
func TestFits_IsTheContractsRule(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for number, name := range insightsv1.Granularity_name {
		g := insightsv1.Granularity(number)
		if g == insightsv1.Granularity_GRANULARITY_UNSPECIFIED {
			continue
		}
		if longest[g] == 0 {
			t.Errorf("no longest range for %s", name)
		}
		for _, to := range []time.Time{from.Add(longest[g]), from.Add(longest[g] + time.Millisecond)} {
			err := protovalidate.Validate(insightsv1.QueryRequest_builder{
				Spec: insightsv1.InsightQuerySpec_builder{
					InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
					Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
						Event:       commonv1.EventFilter_builder{Kind: proto.String("page_view")}.Build(),
						Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
					}.Build()},
				}.Build(),
				TimeRange:   commonv1.TimeRange_builder{From: timestamppb.New(from), To: timestamppb.New(to)}.Build(),
				Granularity: g.Enum(),
			}.Build())
			if got := Fits(g, from, to); got != (err == nil) {
				t.Errorf("%s over %s: Fits = %t, and the contract says %v", name, to.Sub(from), got, err)
			}
		}
	}
}
