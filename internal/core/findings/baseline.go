// Package findings answers "why did this move?": what an event's count did in one window of a
// chart, against the same window in earlier weeks, and which values account for it.
package findings

import (
	"context"
	"math"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// week is one window to compare with, and why it doesn't count, if it doesn't.
type week struct {
	window       insights.TimeWindow
	exclusion    findingsv1.Exclusion
	annotationID string // the note that left it out, with EXCLUSION_NOTE
}

// baselineWeeks returns count windows like sel, nearest first, each the same local time in loc a
// whole number of weeks earlier: the fewest that keep them from overlapping. A week the clocks
// changed in can come out an hour short, as it ends where the newer one starts.
func baselineWeeks(sel insights.TimeWindow, count int, loc *time.Location) []week {
	from, to := sel.From.In(loc), sel.To.In(loc)
	// Judged on where the nearest week ends, a step back from to: a step forward from from reads a
	// time the clocks repeat as its first instant, which can fall inside the window when its end
	// is the second.
	step := 7
	for to.AddDate(0, 0, -step).After(from) {
		step += 7
	}
	weeks := make([]week, count)
	for i := range weeks {
		w := insights.TimeWindow{From: daysBefore(from, step*(i+1)), To: to.AddDate(0, 0, -step*(i+1))}
		if w.To.Hour() != to.Hour() || w.To.Minute() != to.Minute() || !w.From.Before(w.To) {
			// The clocks skipped an end of the window that week, so keep its length instead.
			w.To = w.From.Add(to.Sub(from))
		}
		// The newer window's start can read an hour earlier than this end, when the clocks skipped
		// it: an event counted in both would count twice in a sum of the windows.
		newer := sel
		if i > 0 {
			newer = weeks[i-1].window
		}
		if w.To.After(newer.From) {
			w.To = newer.From
		}
		weeks[i].window = w
	}
	return weeks
}

// daysBefore returns from's local time so many days earlier. For a midnight that is when the earlier
// day starts, which Go can miss by an hour or two if the clocks skipped its midnight or showed it twice.
func daysBefore(from time.Time, days int) time.Time {
	y, m, d := from.Date()
	if from.Hour() == 0 && from.Equal(tzx.DayStart(from.Location(), y, m, d)) {
		return tzx.DayStart(from.Location(), y, m, d-days)
	}
	return from.AddDate(0, 0, -days)
}

// history reads what leaveOut goes by: when kind's days start to be whole, or every event's when it
// is empty, and the notes from the oldest week to window's end. Every week starts at least 7 days
// before window, so the notes nearbyBefore it are among them.
func (s *Service) history(ctx context.Context, projectID, kind string, window insights.TimeWindow, weeks []week) (time.Time, []*annotationsv1.Annotation, error) {
	oldest := weeks[len(weeks)-1].window.From
	var days []insights.DayCount
	var notes []*annotationsv1.Annotation
	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() (err error) {
		lookback := insights.TimeWindow{From: oldest.AddDate(0, 0, -firstDayLookback), To: window.From}
		days, err = s.counts.DailyCounts(egCtx, projectID, kind, lookback)
		return err
	})
	eg.Go(func() (err error) {
		notes, err = annotations.ListAll(egCtx, s.notes, projectID, oldest, window.To)
		return err
	})
	if err := eg.Wait(); err != nil {
		return time.Time{}, nil, err
	}
	return dataFrom(days, window.From), notes, nil
}

// dataFrom returns when an event's days start to be whole, judged on the days before from: the
// end of its first day, which is nearly always a partial one, or from when there is none.
//
// The earliest day with an event won't do for a first day. Nothing caps occur_time, so one device
// with an old clock dates a new event back years. The first day is the earliest with at least 1%
// of the fourth-busiest of the last 14, which a spike of up to three days doesn't raise.
func dataFrom(days []insights.DayCount, from time.Time) time.Time {
	var whole []insights.DayCount
	var recent []int64
	for _, d := range days {
		if d.Day.To.After(from) {
			break
		}
		whole = append(whole, d)
		if d.Day.To.After(from.AddDate(0, 0, -14)) {
			recent = append(recent, d.Count)
		}
	}
	slices.Sort(recent)
	var busy int64
	if len(recent) >= 4 {
		busy = recent[len(recent)-4]
	}
	for _, d := range whole {
		if d.Count*100 >= busy {
			return d.Day.To
		}
	}
	return from
}

// leaveOut marks the weeks that start before dataFrom, then those with a note that marks them
// (markingNote). If all four are left, it also marks the one, if any, that is under half or over
// double what the four weeks' trend puts there. Judged against the trend, and not the other weeks,
// so that an event that grows or fades steadily loses none. counts are the weeks' counts, in order,
// or empty for a figure that isn't a count, of which no week is called odd.
func leaveOut(weeks []week, counts []int64, dataFrom time.Time, notes []*annotationsv1.Annotation) {
	left := 0
	for i := range weeks {
		switch {
		case weeks[i].window.From.Before(dataFrom):
			weeks[i].exclusion = findingsv1.Exclusion_EXCLUSION_NO_DATA_YET
		case markingNote(notes, weeks[i].window) != "":
			weeks[i].exclusion = findingsv1.Exclusion_EXCLUSION_NOTE
			weeks[i].annotationID = markingNote(notes, weeks[i].window)
		default:
			left++
		}
	}
	if left != 4 || len(counts) == 0 {
		return
	}
	// A straight line through the logs of the counts: its slope is the median of the six between
	// two weeks, which one odd week can't move far.
	logs := make([]float64, 4)
	for i, n := range counts {
		logs[i] = math.Log(float64(max(n, 1)))
	}
	var slopes []float64
	for i := range logs {
		for j := i + 1; j < len(logs); j++ {
			slopes = append(slopes, (logs[j]-logs[i])/float64(j-i))
		}
	}
	slope := median(slopes)
	level := make([]float64, 4) // each week's log without the slope
	for i := range logs {
		level[i] = logs[i] - slope*float64(i)
	}
	odd, furthest := -1, math.Ln2+roundingSlack
	for i := range weeks {
		others := func(xs []float64) []float64 { return slices.Delete(slices.Clone(xs), i, i+1) }
		off := math.Abs(level[i] - median(others(level)))
		if off > furthest && median(others(logs)) >= math.Log(minOddWeekCount) {
			odd, furthest = i, off
		}
	}
	if odd >= 0 {
		weeks[odd].exclusion = findingsv1.Exclusion_EXCLUSION_UNUSUAL
	}
}

// roundingSlack keeps a week exactly half or double from passing for under half or over double,
// as its log rounds a little past Ln2. One event past double is 1/2n past it, far more up to n of
// 10^11.
const roundingSlack = 1e-12

// minOddWeekCount is the fewest events the other weeks need, at their median, before one week can
// be called odd: below it, chance alone halves and doubles a count.
const minOddWeekCount = 100

// usualCounts are the counts that would be usual in a window, from low to high.
type usualCounts struct{ low, high int64 }

func (u usualCounts) hold(n int64) bool { return u.low <= n && n <= u.high }

// usualBeside returns the counts within the range of kept, the counts of the one or more weeks that
// count, widened at each end by a factor of 1.2 or twice the square root, whichever is more. The
// range alone would call two ordinary windows in five unusual, and chance moves a small count by
// about its square root.
func usualBeside(kept []int64) usualCounts {
	lo, hi := float64(slices.Min(kept)), float64(slices.Max(kept))
	return usualCounts{
		low:  int64(math.Ceil(max(0, lo-max(lo/6, 2*math.Sqrt(lo+1))))),
		high: int64(hi + max(hi/5, 2*math.Sqrt(hi+1))),
	}
}

// Usual reports whether count is usual beside kept, the counts of the one or more weeks that count.
func Usual(count int64, kept []int64) bool { return usualBeside(kept).hold(count) }

func median(xs []float64) float64 {
	s := slices.Sorted(slices.Values(xs))
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}
