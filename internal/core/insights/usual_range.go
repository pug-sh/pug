package insights

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/cookieless"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/usual"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/tzx"
)

// What a usual total goes by, and whether an hour gets a band. The bands are those of a chart (usual.Days). See
// docs/architecture/insights.md (Usual range).
const (
	usualMaxDays = 10  // only so many past days count, the most recent
	usualMinDays = 3   // past days it needs
	usualEmpty   = 50  // visitors a past day needs to count
	usualBusy    = 10  // an hour's median visitors from which an hour of 0 means tracking was off
	usualFloor   = 500 // visitors the middle one of the past days needs
)

// usualRange answers a USUAL_RANGE request: the count over its time_range, as a segmentation gives
// it, and what is usual there.
func (e *Executor) usualRange(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.UsualRangeResult, error) {
	loc, err := tzx.Load(req.GetTimezone())
	if err != nil {
		return nil, &InvalidQueryError{Message: err.Error(), err: err}
	}
	totalQuery, usedRollup, err := segmentationQueryForExecution(req, projectID, now, e.rollup)
	if err != nil {
		return nil, buildQueryError(ctx, projectID, "usual range", usedRollup, err)
	}
	from, to := req.GetTimeRange().GetFrom().AsTime().In(loc), req.GetTimeRange().GetTo().AsTime().In(loc)
	if to.After(now) {
		to = now.In(loc)
	}
	days := pastDays(from, to)

	var total float64
	var happened []int // the days of the calendar on which the chart has a number other than 0
	eg, egCtx := e.group(ctx)
	if len(days) > 0 {
		sql, args, err := e.pastDaysQuery(projectID, req, days)
		if err != nil {
			return nil, buildQueryError(ctx, projectID, "usual range", false, err)
		}
		eg.Go(func() error {
			return e.ch.eachRow(egCtx, "count past days", projectID, sql, args, func(rows driver.Rows) error {
				var day, isTotal, some uint8
				var hour time.Time
				var count, visitors, size float64
				if err := rows.Scan(&day, &hour, &isTotal, &count, &visitors, &size, &some); err != nil {
					return err
				}
				if isTotal == 0 && some == 1 {
					happened = append(happened, dayOf(hour.In(loc)))
				}
				if int(day) == len(days) {
					return nil
				}
				if isTotal == 1 {
					days[day].total, days[day].size = count, size
				} else {
					days[day].hours[hour.Unix()], days[day].visitors[hour.Unix()] = count, visitors
				}
				return nil
			})
		})
	}
	eg.Go(func() (err error) {
		total, err = e.QueryScalar(egCtx, projectID, totalQuery)
		return err
	})
	if err := eg.Wait(); err != nil {
		return nil, queryFailed(err)
	}
	slices.Sort(happened)
	result := usualOf(req.GetSpec(), chartHours(from, to), days, slices.Compact(happened))
	result.SetTotal(total)
	return result, nil
}

// pastDay is a usual range's time_range moved back by whole days, and what it counts.
type pastDay struct {
	back     int // by how many days
	from, to time.Time
	next     time.Time         // from, a day later
	total    float64           // the count over [from, to)
	size     float64           // the visitors, or sessions, of [from, next)
	hours    map[int64]float64 // the count by hour, keyed by the hour's start in Unix seconds
	visitors map[int64]float64 // the visitors, or sessions, by hour, keyed alike
}

// pastDays returns [from, to) moved back by 1, 2 and up to usual.Days.Back days. It leaves out a day that
// has no time in it: one whose clocks skipped all of it, or every day when the clocks go back within
// [from, to), as from 1:50 to 1:10.
func pastDays(from, to time.Time) []pastDay {
	var days []pastDay
	next := from
	for back := 1; back <= usual.Days.Back; back++ {
		d := pastDay{
			back: back, from: daysBefore(from, back), to: daysBefore(to, back), next: next,
			hours: map[int64]float64{}, visitors: map[int64]float64{},
		}
		if d.from.Before(d.to) {
			days = append(days, d)
		}
		next = d.from
	}
	return days
}

// daysBefore moves t back by whole days of its own clock. If the clocks skipped that time, it returns
// the moment they went forward, where AddDate returns a time up to an hour before or after it.
func daysBefore(t time.Time, days int) time.Time {
	before := t.AddDate(0, 0, -days)
	if before.Hour() == t.Hour() && before.Minute() == t.Minute() {
		return before
	}
	_, forward := before.AddDate(0, 0, -1).ZoneBounds()
	return forward
}

// sameHour returns the chart's hour that starts days before hour, at the same time of day. It returns
// false when none does: the clocks skipped that time, or had moved by half an hour.
func sameHour(hour time.Time, days int) (time.Time, bool) {
	at := daysBefore(hour, days)
	return at, at.Hour() == hour.Hour() && at.Minute() == hour.Minute() && hourStart(at).Equal(at)
}

// pastDaysQuery counts days, all in one read. Its rows are (day, hour, is_total, count, visitors,
// size, happened), day being an index into days. is_total marks a day's own row, whose hour means
// nothing. happened is whether the chart's number isn't 0 in that hour, past the day's to as well. The
// index after the last one is only there for that: it is the oldest day of the calendar up to where the
// range starts on it.
//
// The read comes in pieces, cut at every instant where a day's from, to or next lies, so that each
// piece is in a day's range or out of it as a whole. A piece can be in several days' ranges, since a
// time_range may be longer than a day. A day counts a visitor once, by merging the states of its
// pieces.
func (e *Executor) pastDaysQuery(projectID string, req *insightsv1.QueryRequest, days []pastDay) (string, []any, error) {
	var froms, tos, nexts []time.Time
	for _, d := range days {
		froms, tos, nexts = append(froms, d.from), append(tos, d.to), append(nexts, d.next)
	}
	oldest := days[len(days)-1].from
	y, m, d := oldest.Date()
	midnight := tzx.DayStart(oldest.Location(), y, m, d)
	froms, tos, nexts = append(froms, midnight), append(tos, midnight), append(nexts, oldest)
	cuts := slices.SortedFunc(slices.Values(slices.Concat(froms, tos, nexts)), time.Time.Compare)

	q := chq.NewQuery()
	count, size, all := "sumIf(n, at < ends)", "sumIf(n, at < next)", "sum(n)"
	visitors := count
	if req.GetSpec().GetSession() != nil {
		if err := pastSessions(q, projectID, req, cuts); err != nil {
			return "", nil, err
		}
	} else {
		if err := e.pastEvents(q, projectID, req, cuts); err != nil {
			return "", nil, err
		}
		users, people := insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS, "1"
		if excludeCookielessForAgg(req.GetSpec(), users) {
			people = "cookieless = 0"
		}
		visitors, size = visitorsOf("at < ends AND "+people), visitorsOf("at < next AND "+people)
		count, all = eventsOf("at < ends"), eventsOf("1")
		if aggregationType(req) == users {
			count, all = visitors, visitorsOf(people)
		}
	}
	return q.
		With("days", chq.NewQuery().
			Select("toUInt8(number) AS day").
			SelectExpr("CAST(?, 'Array(Int64)')[day + 1] AS starts", millis(froms)).
			SelectExpr("CAST(?, 'Array(Int64)')[day + 1] AS ends", millis(tos)).
			SelectExpr("CAST(?, 'Array(Int64)')[day + 1] AS next", millis(nexts)).
			// puglint:exempt (it reads no table)
			From(fmt.Sprintf("numbers(%d)", len(froms)))).
		Select("day", "hour", "toUInt8(grouping(hour)) AS is_total").
		Select("toFloat64("+count+") AS count", "toFloat64("+visitors+") AS visitors", "toFloat64("+size+") AS size").
		Select("toUInt8(" + all + " > 0) AS happened").
		From("pieces CROSS JOIN days").
		Where(chq.RawCond("at >= starts AND at < greatest(ends, next)")).
		GroupBy("GROUPING SETS ((day), (day, hour))").
		WithQueryCache(analyticsCacheTTL).
		WithStandardGrouping().
		Build()
}

// eventsOf is how many events the pieces that cond keeps hold, as mixedCount has it.
func eventsOf(cond string) string {
	return "greatest(sumIf(n, " + cond + "), sumIf(in_events, " + cond + "))"
}

// visitorsOf is how many people did those events.
func visitorsOf(cond string) string {
	return "if(" + eventsOf(cond) + " > 0, uniqMergeIf(u, " + cond + "), 0)"
}

// pastEvents adds to q the pieces of an event: for each chart hour, last cut before it (at) and
// whether its visitors are cookieless, how many events there are (n), how many of them were counted
// from events (in_events) and the state of their visitors (u). They come from the 30-minute rollup
// where it serves the chart, but for the half hours that a cut splits, which come from events.
func (e *Executor) pastEvents(q *chq.Query, projectID string, req *insightsv1.QueryRequest, cuts []time.Time) error {
	from, to := cuts[0], cuts[len(cuts)-1]
	conds, err := eventConditions(req, projectID, chq.Span{From: from, To: to})
	if err != nil {
		return err
	}
	hour, err := bucketExpr(req.GetGranularity(), "occur_time", req.GetTimezone())
	if err != nil {
		return err
	}
	events := chq.NewQuery().
		Select(hour+" AS hour").
		SelectExpr(lastCut("occur_time"), millis(cuts)).
		Select("toUInt8(startsWith(distinct_id, '"+cookieless.IDPrefix+"')) AS cookieless", "toInt64(count()) AS n", "n AS in_events", "uniqState(distinct_id) AS u").
		From("events").
		Where(chq.Eq("project_id", projectID), chq.Gte("occur_time", from), chq.Lt("occur_time", to)).
		Where(conds...).
		GroupBy("hour", "at", "cookieless")
	if e.rollup != use30mRollup || !eventRollupSpec(req.GetSpec()) || !tzx.OffsetsAligned(from.Location(), rollup30mGrain, from, to) {
		q.With("pieces", events)
		return nil
	}

	hour, err = bucketExpr(req.GetGranularity(), "bucket", req.GetTimezone())
	if err != nil {
		return err
	}
	var split []int64 // the half hours that a cut splits, by their start
	var spans []timeSpan
	for _, cut := range cuts {
		half := cut.Truncate(rollup30mGrain)
		if ms := half.UnixMilli(); !half.Equal(cut) && !slices.Contains(split, ms) {
			split, spans = append(split, ms), append(spans, timeSpan{half, half.Add(rollup30mGrain)})
		}
	}
	reads := []*chq.Query{chq.NewQuery().
		Select(hour+" AS hour", "toInt64(toUnixTimestamp(bucket)) * 1000 AS at", "cookieless", rollupNet+" AS n", "toInt64(0) AS in_events", "uniq_state AS u").
		From(rollup30mTable).
		Where(
			chq.Eq("project_id", projectID),
			chq.Eq("dim_name", totalDimName),
			rollupKind(req),
			chq.Gte("bucket", from),
			chq.Lt("bucket", to),
			chq.When(len(split) > 0, chq.RawCond("NOT has(CAST(?, 'Array(Int64)'), at)", split)),
			botExclusionCond(excludeBots(req.GetSpec()), ""),
		)}
	if len(split) > 0 {
		reads = append(reads, events.Where(edgeSpans(spans)))
	}
	q.WithUnion("pieces", chq.UnionAll(reads...))
	return nil
}

// pastSessions adds to q the pieces of a session query: for each chart hour and last cut before it
// (at), how many sessions started (n).
func pastSessions(q *chq.Query, projectID string, req *insightsv1.QueryRequest, cuts []time.Time) error {
	from, to := cuts[0], cuts[len(cuts)-1]
	sessions, err := sessionRowsQuery(req.GetSpec(), projectID, from, to, sessionStartedIn(from, to))
	if err != nil {
		return err
	}
	hour, err := bucketExpr(req.GetGranularity(), "start_time", req.GetTimezone())
	if err != nil {
		return err
	}
	q.With("sessions", sessions).
		With("pieces", chq.NewQuery().
			Select(hour+" AS hour").
			SelectExpr(lastCut("start_time"), millis(cuts)).
			Select("count() AS n").
			From("sessions").
			GroupBy("hour", "at"))
	return nil
}

// lastCut selects as at the last of its argument's cuts at or before column, all of them in Unix
// milliseconds.
func lastCut(column string) string {
	return "roundDown(toUnixTimestamp64Milli(" + column + "), CAST(?, 'Array(Int64)')) AS at"
}

// millis returns times in Unix milliseconds, a finer time rounded up as chq.Gte and chq.Lt round it.
func millis(times []time.Time) []int64 {
	ms := make([]int64, len(times))
	for i, t := range times {
		ms[i] = t.Add(time.Millisecond - time.Nanosecond).UnixMilli()
	}
	return ms
}

// chartHours returns the start of each of the chart's hours that [from, to) touches.
func chartHours(from, to time.Time) []time.Time {
	var hours []time.Time
	for t := hourStart(from); t.Before(to); t = hourStart(t.Add(time.Hour)) {
		hours = append(hours, t)
	}
	return hours
}

// hourStart returns the start of the chart's hour that t is in. The chart counts a day's hours from its
// midnight, so once the clocks have moved by half an hour, as on Lord Howe Island, the rest of that
// day's hours start at half past.
func hourStart(t time.Time) time.Time {
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return t.Add(-(t.Sub(midnight) % time.Hour))
}

func isWeekend(t time.Time) bool {
	return t.Weekday() == time.Saturday || t.Weekday() == time.Sunday
}

// usualOf returns a usual range's answer but for its own total. spec is the request's, hours are the chart's hours that its
// time_range touches, and days its past days, from the most recent back. happened are the days of the calendar before it on
// which the chart has a number other than 0, in order.
func usualOf(spec *insightsv1.InsightQuerySpec, hours []time.Time, days []pastDay, happened []int) *insightsv1.UsualRangeResult {
	result := &insightsv1.UsualRangeResult{}
	if len(hours) == 0 { // time_range starts after now
		return result
	}
	type pastHour struct {
		visitors float64 // or sessions
		weekend  bool
		missing  bool // none of the day's hours starts at that time
	}
	past := make([][]pastHour, len(days)) // by day, then by hour of time_range
	empty := make([]bool, len(days))
	for d, day := range days {
		empty[d] = day.size < usualEmpty
		for _, hour := range hours {
			at, ok := sameHour(hour, day.back)
			past[d] = append(past[d], pastHour{visitors: day.visitors[at.Unix()], weekend: isWeekend(at), missing: !ok})
		}
	}

	// A day doesn't count when it is empty, or was broken: an hour that is usually busy had nobody.
	out := slices.Clone(empty)
	for h := range hours {
		for _, weekend := range []bool{false, true} {
			var visitors []float64
			for d := range days {
				if p := past[d][h]; !empty[d] && !p.missing && p.weekend == weekend {
					visitors = append(visitors, p.visitors)
				}
			}
			if len(visitors) == 0 || usual.Median(visitors) < usualBusy {
				continue
			}
			for d := range days {
				if p := past[d][h]; !p.missing && p.weekend == weekend && p.visitors == 0 {
					out[d] = true
				}
			}
		}
	}

	// enough returns the most recent days that count among those that are alike, and nothing when they
	// are too few or have too few visitors.
	enough := func(alike func(d int) bool) []pastDay {
		var found []pastDay
		var sizes []float64
		for d, day := range days {
			if alike(d) && !out[d] && len(found) < usualMaxDays {
				found, sizes = append(found, day), append(sizes, day.size)
			}
		}
		if len(found) < usualMinDays || usual.Median(sizes) < usualFloor {
			return nil
		}
		return found
	}
	var totals []float64
	for _, day := range enough(func(d int) bool {
		for h, hour := range hours {
			if past[d][h].weekend != isWeekend(hour) {
				return false
			}
		}
		return true
	}) {
		totals = append(totals, day.total)
	}
	if len(totals) > 0 {
		result.SetUsualTotal(usual.Median(totals))
	}

	// Each hour that lies whole in time_range has the band that a chart by the hour draws there, whatever was out.
	chart := &trendUsual{
		spec: spec, by: insightsv1.Granularity_GRANULARITY_HOUR, rule: usual.Days, days: usual.Days.Back, loc: hours[0].Location(),
	}
	for h, hour := range hours {
		if len(enough(func(d int) bool { return !past[d][h].missing && past[d][h].weekend == isWeekend(hour) })) == 0 {
			continue
		}
		counts := map[int64]float64{}
		for _, day := range days {
			at, _ := sameHour(hour, day.back)
			counts[at.Unix()] = day.hours[at.Unix()]
		}
		if low, high, ok := chart.rangeOf(hour, happened, []map[int64]float64{counts}); ok {
			result.SetPoints(append(result.GetPoints(), insightsv1.UsualRangePoint_builder{
				Time: timestamppb.New(hour), Low: proto.Float64(low), High: proto.Float64(high),
			}.Build()))
		}
	}
	return result
}
