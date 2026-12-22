package notes

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func TestBeatsBest(t *testing.T) {
	for _, c := range []struct {
		today, best int64
		want        bool
	}{
		{25, 10, true},
		{22, 20, true}, // exactly 10% more
		{21, 20, false},
		{19, 5, false}, // under the floor
		{20, 5, true},
		{20, 0, true},
	} {
		if got := beatsBest(c.today, c.best); got != c.want {
			t.Errorf("beatsBest(%d, %d) = %v, want %v", c.today, c.best, got, c.want)
		}
	}
}

func TestMarkReached(t *testing.T) {
	for _, c := range []struct {
		best, today, want int64
	}{
		{95, 101, 100},
		{95, 99, 0},
		{100, 150, 0}, // a day before reached 100
		{99, 100, 100},
		{450, 1200, 1000},
		{0, 100000, 100000},
		{100000, 250000, 0},
	} {
		if got := markReached(c.best, c.today); got != c.want {
			t.Errorf("markReached(%d, %d) = %d, want %d", c.best, c.today, got, c.want)
		}
	}
}

func TestLeaveOut(t *testing.T) {
	starts, end := []time.Time{at(10, 0, 0), at(11, 0, 0)}, at(11, 18, 0)
	burst := func(n int64, from, to time.Time) coreannotations.BurstVisitors {
		return coreannotations.BurstVisitors{Span: coreannotations.Span{Start: from, End: to}, Count: n}
	}
	overMidnight := burst(100, at(10, 23, 50), at(11, 0, 10))
	for _, c := range []struct {
		name        string
		visitors    []int64
		bursts      []coreannotations.BurstVisitors
		least, most []int64
	}{
		{"none", []int64{50, 10}, nil, []int64{50, 10}, []int64{50, 10}},
		{"within a day", []int64{150, 10}, []coreannotations.BurstVisitors{burst(100, at(10, 13, 0), at(10, 13, 10))},
			[]int64{50, 10}, []int64{50, 10}},
		{"of more visitors than its day has left", []int64{80, 10}, []coreannotations.BurstVisitors{burst(100, at(10, 13, 0), at(10, 13, 10))},
			[]int64{0, 10}, []int64{0, 10}},
		{"over a midnight, and nobody else", []int64{40, 60}, []coreannotations.BurstVisitors{overMidnight}, []int64{0, 0}, []int64{0, 0}},
		{"over a midnight, and 10 others each day", []int64{50, 70}, []coreannotations.BurstVisitors{overMidnight}, []int64{0, 0}, []int64{20, 20}},
		{"over a midnight, with room for all on either day", []int64{150, 110}, []coreannotations.BurstVisitors{overMidnight},
			[]int64{50, 10}, []int64{150, 110}},
		{"to a midnight", []int64{109, 11}, []coreannotations.BurstVisitors{burst(100, at(10, 23, 50), starts[1])}, []int64{9, 0}, []int64{20, 11}},
		{"two that may share visitors", []int64{170, 10}, []coreannotations.BurstVisitors{
			burst(100, at(10, 9, 0), at(10, 9, 10)), burst(60, at(10, 15, 0), at(10, 15, 10)),
		}, []int64{10, 10}, []int64{70, 10}},
		{"from before the first day", []int64{110, 10}, []coreannotations.BurstVisitors{burst(100, at(9, 23, 50), at(10, 0, 10))},
			[]int64{10, 10}, []int64{110, 10}},
		{"before the first day", []int64{110, 10}, []coreannotations.BurstVisitors{burst(100, at(9, 13, 0), at(9, 13, 10))},
			[]int64{110, 10}, []int64{110, 10}},
		{"past the end", []int64{10, 110}, []coreannotations.BurstVisitors{burst(100, at(11, 17, 50), end)}, []int64{10, 10}, []int64{10, 110}},
		{"after the end", []int64{10, 110}, []coreannotations.BurstVisitors{burst(100, end, at(11, 18, 10))}, []int64{10, 110}, []int64{10, 110}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := dailyCounts{visitors: c.visitors, least: slices.Clone(c.visitors), most: slices.Clone(c.visitors)}
			got.leaveOut(c.bursts, starts, end)
			if !slices.Equal(got.least, c.least) || !slices.Equal(got.most, c.most) {
				t.Errorf("least %v and most %v, want %v and %v", got.least, got.most, c.least, c.most)
			}
		})
	}
}

func TestThousands(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 12345: "12,345", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("thousands(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestBestDayText(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 5, d, 0, 0, 0, 0, time.UTC) }
	span := func(from, to int) coreannotations.Span {
		return coreannotations.Span{Start: day(from), End: day(to).Add(18 * time.Hour)}
	}
	best := func(peak int64, peakDay int, prev int64, prevDay time.Time, mark int64, days int32, cut bool) *annotationsv1.BestDay {
		return annotationsv1.BestDay_builder{
			PeakDayVisitorCount:         proto.Int64(peak),
			PeakDayStartTime:            timestamppb.New(day(peakDay)),
			PreviousBestDayVisitorCount: proto.Int64(prev),
			PreviousBestDayStartTime:    timestamppb.New(prevDay),
			MarkVisitorCount:            proto.Int64(mark),
			DayCount:                    proto.Int32(days),
			HistoryCut:                  proto.Bool(cut),
		}.Build()
	}
	leftOut := func(d *annotationsv1.BestDay) *annotationsv1.BestDay {
		d.SetBurstsLeftOut(true)
		return d
	}
	for _, c := range []struct {
		name string
		d    *annotationsv1.BestDay
		span coreannotations.Span
		want string
	}{
		{"one day", best(240, 11, 180, day(10), 0, 1, false), span(11, 11),
			"Best day yet: 240 visitors on May 11, past 180 on May 10."},
		{"days running", best(260, 11, 180, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), 0, 2, false), span(10, 11),
			"Best days yet, May 10 to 11: 260 visitors on May 11, past 180 on Apr 2."},
		{"a mark", best(130, 11, 90, day(9), 100, 1, false), span(11, 11),
			"First 100-visitor day: 130 visitors on May 11, past 90 on May 9."},
		{"a mark over days running", best(1500, 12, 780, day(9), 1000, 2, false), span(11, 12),
			"Best days yet, May 11 to 12: 1,500 visitors on May 12, past 780 on May 9. No earlier day reached 1,000."},
		{"history cut", best(240, 11, 180, day(10), 0, 1, true), span(11, 11),
			"Best day in over a year: 240 visitors on May 11, past 180 on May 10."},
		{"history cut over days running", best(240, 11, 180, day(9), 0, 2, true), span(10, 11),
			"Best days in over a year, May 10 to 11: 240 visitors on May 11, past 180 on May 9."},
		{"a best day before in another year", best(240, 11, 180, time.Date(2025, 12, 30, 0, 0, 0, 0, time.UTC), 0, 1, false), span(11, 11),
			"Best day yet: 240 visitors on May 11, past 180 on Dec 30, 2025."},
		{"bursts left out", leftOut(best(240, 11, 180, day(10), 0, 1, false)), span(11, 11),
			"Best day yet: 240 visitors on May 11, past 180 on May 10, not counting likely automated ones."},
		{"bursts left out of days running, with a mark", leftOut(best(1500, 12, 780, day(9), 1000, 2, false)), span(11, 12),
			"Best days yet, May 11 to 12: 1,500 visitors on May 12, past 780 on May 9, not counting likely automated ones. " +
				"No earlier day reached 1,000."},
	} {
		if got := bestDayText(c.d, c.span, time.UTC); got != c.want {
			t.Errorf("%s: bestDayText = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestFirstAIText(t *testing.T) {
	span := coreannotations.Span{Start: time.Date(2026, 11, 11, 9, 30, 0, 0, time.UTC), End: time.Date(2026, 11, 11, 15, 0, 0, 0, time.UTC)}
	for _, c := range []struct {
		visitors int64
		want     string
	}{
		{1, "First visitor from an AI assistant on Nov 11."},
		{3, "First visitors from AI assistants: 3 on Nov 11."},
		{2500, "First visitors from AI assistants: 2,500 on Nov 11."},
	} {
		d := annotationsv1.FirstAiVisit_builder{VisitorCount: proto.Int64(c.visitors)}.Build()
		if got := firstAIText(d, span, time.UTC); got != c.want {
			t.Errorf("firstAIText(%d visitors) = %q, want %q", c.visitors, got, c.want)
		}
	}
}
