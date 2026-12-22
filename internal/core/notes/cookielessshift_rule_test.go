package notes

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// sameDays is a run of days alike: how many, each one's visitors, and the
// cookieless ones among them.
type sameDays struct{ days, visitors, cookieless int64 }

// daysOf is a project's days, run after run.
func daysOf(runs ...sameDays) dailyCounts {
	var c dailyCounts
	for _, r := range runs {
		for range r.days {
			c.visitors = append(c.visitors, r.visitors)
			c.cookieless = append(c.cookieless, r.cookieless)
		}
	}
	return c
}

func TestFindShifts(t *testing.T) {
	// drift is a share that rises 5 points a day, from none to every visitor.
	drift := []sameDays{{14, 100, 0}}
	for share := int64(5); share <= 100; share += 5 {
		drift = append(drift, sameDays{1, 100, share})
	}
	for _, c := range []struct {
		name  string
		days  []sameDays
		noted int // the last note's day, or -1
		want  []shift
	}{
		{
			"30 points up", []sameDays{{14, 20, 4}, {2, 20, 10}}, -1,
			[]shift{{day: 14, visitors: 40, cookieless: 20, daysBefore: 14, visitorsBefore: 280, cookielessBefore: 56}},
		},
		{
			"30 points down", []sameDays{{14, 20, 10}, {2, 20, 4}}, -1,
			[]shift{{day: 14, visitors: 40, cookieless: 8, daysBefore: 14, visitorsBefore: 280, cookielessBefore: 140}},
		},
		{"29 points up", []sameDays{{14, 100, 20}, {2, 100, 49}}, -1, nil},
		{"29 points down", []sameDays{{14, 100, 50}, {2, 100, 21}}, -1, nil},
		{"one day only", []sameDays{{14, 100, 0}, {1, 100, 60}, {1, 100, 0}}, -1, nil},
		{"up, then down", []sameDays{{14, 100, 50}, {1, 100, 90}, {1, 100, 10}}, -1, nil},
		{"under 20 visitors on the first day", []sameDays{{14, 20, 0}, {1, 19, 19}, {1, 20, 20}}, -1, nil},
		{"under 20 visitors on the second day", []sameDays{{14, 20, 0}, {1, 20, 20}, {1, 19, 19}}, -1, nil},
		{"under 50 visitors before", []sameDays{{7, 0, 0}, {7, 7, 0}, {2, 20, 20}}, -1, nil},
		{
			// The days before its first visitors aren't quiet days of its own.
			"a project's first week, with 50 visitors", []sameDays{{7, 0, 0}, {6, 7, 0}, {1, 8, 0}, {2, 20, 20}}, -1,
			[]shift{{day: 14, visitors: 40, cookieless: 40, daysBefore: 7, visitorsBefore: 50}},
		},
		{
			// The first day moved 20 points, and the two after it 60.
			"a change halfway through a day", []sameDays{{14, 100, 0}, {1, 100, 20}, {2, 100, 60}}, -1,
			[]shift{{day: 15, visitors: 200, cookieless: 120, daysBefore: 14, visitorsBefore: 1400, cookielessBefore: 20}},
		},
		{
			"a change that lasts is one shift", []sameDays{{14, 100, 0}, {20, 100, 60}}, -1,
			[]shift{{day: 14, visitors: 200, cookieless: 120, daysBefore: 14, visitorsBefore: 1400}},
		},
		{
			// Only the days after the first shift's first day are days before the second.
			"a change back is another shift", []sameDays{{14, 100, 0}, {5, 100, 60}, {5, 100, 0}}, -1,
			[]shift{
				{day: 14, visitors: 200, cookieless: 120, daysBefore: 14, visitorsBefore: 1400},
				{day: 19, visitors: 200, daysBefore: 4, visitorsBefore: 400, cookielessBefore: 240},
			},
		},
		{"a change already noted", []sameDays{{14, 100, 0}, {20, 100, 60}}, 14, nil},
		{
			"a change back after a note", []sameDays{{14, 100, 0}, {5, 100, 60}, {5, 100, 0}}, 14,
			[]shift{{day: 19, visitors: 200, daysBefore: 4, visitorsBefore: 400, cookielessBefore: 240}},
		},
		{"no visitors", []sameDays{{16, 0, 0}}, -1, nil},
		{"no visitors before", []sameDays{{14, 0, 0}, {2, 100, 100}}, -1, nil},
		{
			// The first day 30 points above the 14 before it, at 40% against 10%. Counting from the day after it,
			// no later day is that far above the days before.
			"a slow drift", drift, -1,
			[]shift{{day: 21, visitors: 200, cookieless: 85, daysBefore: 14, visitorsBefore: 1400, cookielessBefore: 140}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := findShifts(daysOf(c.days...), c.noted); !slices.Equal(got, c.want) {
				t.Errorf("findShifts = %+v, want %+v", got, c.want)
			}
		})
	}
}

// shiftDetails is a shift from cookielessBefore of visitorsBefore visitors over
// 14 days to cookieless of visitors over 2.
func shiftDetails(cookielessBefore, visitorsBefore, cookieless, visitors int64) *annotationsv1.CookielessShiftDetails {
	return annotationsv1.CookielessShiftDetails_builder{
		VisitorCount:                   proto.Int64(visitors),
		CookielessVisitorCount:         proto.Int64(cookieless),
		PreviousVisitorCount:           proto.Int64(visitorsBefore),
		PreviousCookielessVisitorCount: proto.Int64(cookielessBefore),
		PreviousDayCount:               proto.Int32(14),
	}.Build()
}

func TestShiftText(t *testing.T) {
	march9 := coreannotations.Span{Start: at(9, 0, 0), End: at(10, 0, 0)}
	for _, c := range []struct {
		name    string
		details *annotationsv1.CookielessShiftDetails
		span    coreannotations.Span
		loc     *time.Location
		want    string
	}{
		{
			"up", shiftDetails(28, 560, 60, 100), march9, time.UTC,
			"From Mar 9, 60% of visitors are cookieless, up from 5%. Without them, visitors went from about 38 to 20 a day; " +
				"with them, from 40 to 50. The consent banner or SDK setup may have changed.",
		},
		{
			"down", shiftDetails(420, 700, 4, 80), march9, time.UTC,
			"From Mar 9, 5% of visitors are cookieless, down from 60%. Without them, visitors went from about 20 to 38 a day; " +
				"with them, from 50 to 40. The consent banner or SDK setup may have changed.",
		},
		{
			"the zone's day", shiftDetails(28, 560, 60, 100),
			coreannotations.Span{Start: at(8, 18, 30), End: at(9, 18, 30)}, mustLoad(t, "Asia/Kolkata"),
			"From Mar 9, 60% of visitors are cookieless, up from 5%. Without them, visitors went from about 38 to 20 a day; " +
				"with them, from 40 to 50. The consent banner or SDK setup may have changed.",
		},
		{
			"every visitor before", shiftDetails(560, 560, 4, 80), march9, time.UTC,
			"From Mar 9, 5% of visitors are cookieless, down from 100%. Without them, visitors went from 0 to about 38 a day; " +
				"with them, from 40 to 40. The consent banner or SDK setup may have changed.",
		},
		{
			"every visitor after", shiftDetails(0, 560, 100, 100), march9, time.UTC,
			"From Mar 9, 100% of visitors are cookieless, up from 0%. Without them, visitors went from about 40 to 0 a day; " +
				"with them, from 40 to 50. The consent banner or SDK setup may have changed.",
		},
		{
			// 17 of 40 is 42.5%, and 21 a day over two days is 10.5.
			"rounded half up", shiftDetails(0, 560, 17, 40), march9, time.UTC,
			"From Mar 9, 43% of visitors are cookieless, up from 0%. Without them, visitors went from about 40 to 12 a day; " +
				"with them, from 40 to 20. The consent banner or SDK setup may have changed.",
		},
		{
			"thousands", shiftDetails(7_000, 140_000, 15_000, 25_000), march9, time.UTC,
			"From Mar 9, 60% of visitors are cookieless, up from 5%. Without them, visitors went from about 9,500 to 5,000 a day; " +
				"with them, from 10,000 to 12,500. The consent banner or SDK setup may have changed.",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := shiftText(c.details, c.span, c.loc); got != c.want {
				t.Errorf("shiftText = %q, want %q", got, c.want)
			}
		})
	}
}
