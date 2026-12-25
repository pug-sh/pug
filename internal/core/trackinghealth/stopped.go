package trackinghealth

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// fourWeeks is how many days, the last one it was seen on included, an event
	// is judged by.
	fourWeeks = 28
	// minVisitors is the fewest different visitors who must have sent an event in
	// those days for it to be judged. An event that stopped has been silent for as
	// long as that many usually take to send it.
	minVisitors = 15
	// minSilence is the shortest silence that counts as a stop.
	minSilence = 2 * 24 * time.Hour
	// stoppedShown is how long after it was last seen an event that stopped is
	// still reported.
	stoppedShown = 90 * 24 * time.Hour
	// keptVisiting is the share of its usual visitors a day that a project must
	// have had since an event stopped. With fewer, the event stopped because the
	// people did.
	keptVisiting = 0.5
	// takeOverShare is how often pug's own name for an event must come once the event
	// stopped, against how often both names came before, for that name to have taken
	// over. A browser's purchase that goes on after a server's order_completed broke
	// comes half as often.
	takeOverShare = 0.75
	// takeOverTimeout is the longest the two reads of what came under two names may take:
	// the check has an answer without them, and the reads after them need their time.
	takeOverTimeout = 3 * time.Second
	// stoppedInTimeout is the longest StoppedIn may take. A check has less, since all of
	// them have to fit in the minute a client waits.
	stoppedInTimeout = 15 * time.Second
	// maxStopped is the most events the stopped events check and StoppedIn
	// return.
	maxStopped = 20
)

// autoCaptured are the events pug-web sends by itself, unless its autoCapture
// option leaves them out. Rage and dead clicks are never judged.
var autoCaptured = []string{"page_view", "click", "scroll", "form_start", "form_submit"}

// sentDay is one of the project's days on which an event was sent.
type sentDay struct {
	// day is the day's number, counted from January 1, 1970.
	day         int32
	visitors    int64
	first, last time.Time
}

// sentKind is an event and the four weeks up to the day it was last seen.
type sentKind struct {
	kind string
	// visitors is how many different visitors sent it in the four weeks.
	visitors int64
	// web is whether any of it came from a browser.
	web bool
	// days are the days it was sent on, the earliest first.
	days []sentDay
	// release is the new version that went out last before it stopped. Only
	// nameReleases sets it.
	release *commonreleasesv1.Release
}

// twoNames is what a day brought for an event that came under another name than
// pug's own.
type twoNames struct {
	// either is how many came under either name, where what a visitor sent under both
	// counts once, old how many under the event's, and own how many under pug's.
	either, old, own int64
	// visitors is how many the project had, and others how many of those sent
	// something else.
	visitors, others int64
}

// plus is what d and o brought together.
func (d twoNames) plus(o twoNames) twoNames {
	return twoNames{d.either + o.either, d.old + o.old, d.own + o.own, d.visitors + o.visitors, d.others + o.others}
}

// lastDay is the day k was last seen on.
func (k sentKind) lastDay() sentDay { return k.days[len(k.days)-1] }

// autoCaptured reports whether pug-web sent k by itself.
func (k sentKind) autoCaptured() bool { return k.web && slices.Contains(autoCaptured, k.kind) }

// overdue reports whether k has been silent at now for longer than its four
// weeks, which are days in the project's zone loc, explain.
func (k sentKind) overdue(now time.Time, loc *time.Location) bool {
	last := k.lastDay()
	// The time before it was first sent in them is a silence too.
	longest := k.days[0].first.Sub(startOf(last.day-fourWeeks+1, loc))
	for i, d := range k.days[1:] {
		longest = max(longest, d.first.Sub(k.days[i].last))
	}
	return now.Sub(last.last) >= max(minSilence, 2*longest, minVisitors*k.perVisitor())
}

// perVisitor is how long it usually took from one visitor who sent k to the
// next.
func (k sentKind) perVisitor() time.Duration {
	visitors := make(map[int32]int64, len(k.days))
	for _, d := range k.days {
		visitors[d.day] = d.visitors
	}
	return time.Duration(float64(24*time.Hour) / usual(visitors, k.lastDay().day))
}

// dueAgain is when the next visitor would usually have sent k after it was last
// seen: half an hour later at least, since visitors come unevenly, and a day at
// most.
func (k sentKind) dueAgain() time.Time {
	return k.lastDay().last.Add(min(max(k.perVisitor(), 30*time.Minute), 24*time.Hour))
}

// visitedSince reports whether people kept visiting the project after the day k
// was last seen on, by how many did on each day that had started by now, in the
// project's zone loc.
func (k sentKind) visitedSince(visitors map[int32]int64, now time.Time, loc *time.Location) bool {
	last := k.lastDay().day
	var since int64
	for day, n := range visitors {
		if day > last && startOf(day, loc).Before(now) {
			since += n
		}
	}
	return float64(since)/daysSince(last+1, now, loc) >= keptVisiting*usual(visitors, last)
}

// takenOver reports whether pug's own name for k had taken over from it by now, so
// that k didn't stop but goes on under that name: whether that name came often
// enough from the first day it came after k was last seen on, for the visitors the
// project had. days are its days that had any, in its zone loc.
func (k sentKind) takenOver(days map[int32]twoNames, now time.Time, loc *time.Location) bool {
	last := k.lastDay().day
	// An event that broke can come back under pug's name long after.
	first := int32(math.MaxInt32)
	for day, d := range days {
		if day > last && d.own > 0 {
			first = min(first, day)
		}
	}
	var before, since twoNames
	for day, d := range days {
		if last-fourWeeks < day && day <= last {
			before = before.plus(d)
		} else if first <= day && startOf(day, loc).Before(now) {
			since = since.plus(d)
		}
	}
	if since.own == 0 {
		return false
	}
	// inFourWeeks is how many would come in four weeks at the rate of the n since first.
	// It is exact for whole days, so that what is just enough counts.
	inFourWeeks := func(n int64) float64 { return float64(n) * fourWeeks / daysSince(first, now, loc) }
	visitors := inFourWeeks(since.visitors) / float64(before.visitors)
	// When a server's event breaks, the visitor ids that sent nothing else go too, and
	// for the fewer visitors left a browser's events under pug's own name can look like
	// enough. So where that name already brought a good part of the two, fewer visitors
	// count only as far as those who sent something else got fewer. Where most of what
	// came under k came under pug's name as well, no visitors go with it.
	either, old, own := float64(before.either), float64(before.old), float64(before.own)
	if own > (1-takeOverShare)*either && either-own > (1-takeOverShare)*old {
		others := 1.0
		if before.others > 0 {
			others = min(inFourWeeks(since.others)/float64(before.others), 1)
		}
		visitors = max(visitors, others)
	}
	// Where pug's name already brought most of the two, it comes often enough by itself.
	// So at least half of what came under k has to go on too.
	return inFourWeeks(since.either) >= max(takeOverShare*either, either-old/2)*visitors
}

// usual is how many visitors a day are usual in the four weeks up to the day
// last, by how many there were on each day: the lower of the averages of the
// last week and of all four, since what is fading takes longer to come again.
func usual(visitors map[int32]int64, last int32) float64 {
	return min(average(visitors, last, 7), average(visitors, last, fourWeeks))
}

// average is the average number of visitors a day over the days days up to
// last. A day counts for at most twice the median of the days that had any, so
// that one launch doesn't make its crowd usual.
func average(visitors map[int32]int64, last int32, days int32) float64 {
	var had []int64
	for day := last - days + 1; day <= last; day++ {
		if n := visitors[day]; n > 0 {
			had = append(had, n)
		}
	}
	if len(had) == 0 {
		return 0
	}
	slices.Sort(had)
	most := 2 * had[len(had)/2]
	var sum int64
	for _, n := range had {
		sum += min(n, most)
	}
	return float64(sum) / float64(days)
}

// daysSince is how many days there were in loc from the start of the one numbered
// day to now, with today as the share of it that has passed. The day the clocks
// change is one day, however long.
func daysSince(day int32, now time.Time, loc *time.Location) float64 {
	y, m, d := now.In(loc).Date()
	today := int32(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / (24 * 60 * 60))
	start, end := startOf(today, loc), startOf(today+1, loc)
	return float64(today-day) + float64(now.Sub(start))/float64(end.Sub(start))
}

// startOf is when the day numbered day starts in loc.
func startOf(day int32, loc *time.Location) time.Time {
	y, m, d := time.Unix(int64(day)*24*60*60, 0).UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// mostSent sorts kinds by how many visitors sent each, the most first, and
// returns the first maxStopped.
func mostSent(kinds []sentKind) []sentKind {
	slices.SortFunc(kinds, func(a, b sentKind) int {
		return cmp.Or(cmp.Compare(b.visitors, a.visitors), cmp.Compare(a.kind, b.kind))
	})
	return kinds[:min(len(kinds), maxStopped)]
}

// stoppedEventsCheck reports the events that stopped, out of the judged ones.
func stoppedEventsCheck(stopped []sentKind, judged int) *healthv1.TrackingCheck {
	details := healthv1.StoppedEventDetails_builder{
		StoppedEventKindCount: proto.Int64(int64(len(stopped))),
		JudgedEventKindCount:  proto.Int64(int64(judged)),
	}.Build()
	for _, k := range mostSent(stopped) {
		details.SetEvents(append(details.GetEvents(), healthv1.StoppedEvent_builder{
			EventKind:     proto.String(k.kind),
			VisitorCount:  proto.Int64(k.visitors),
			LastEventTime: timestamppb.New(k.lastDay().last),
			AutoCaptured:  proto.Bool(k.autoCaptured()),
			LastRelease:   k.release,
		}.Build()))
	}
	state := healthv1.TrackingCheckState_TRACKING_CHECK_STATE_OK
	if len(stopped) > 0 {
		state = healthv1.TrackingCheckState_TRACKING_CHECK_STATE_INFO
	}
	return healthv1.TrackingCheck_builder{State: state.Enum(), StoppedEvents: details}.Build()
}

// Stopped is an event that stopped.
type Stopped struct {
	Kind string
	// Visitors is how many different visitors sent it in the four weeks up to the
	// day it was last seen.
	Visitors int64
	LastSeen time.Time
	// AutoCaptured is whether pug-web sent it by itself.
	AutoCaptured bool
	// LastRelease is the new version that went out last before it stopped, and
	// nil for none.
	LastRelease *commonreleasesv1.Release
}

// StoppedIn returns the events that stopped between from and to, each the start
// of one of the project's days: those that count as stopped at to and didn't yet
// at from, maxStopped at most, those that the most visitors sent first. One that
// had stopped before from, came back and stopped again is among them, and one that
// people sent again soon after to is not.
//
// It isn't sure when it couldn't read what came under pug's own names for them. Then
// one that was only renamed in the span is among them, and one that was renamed before
// from is not, even if pug's name for it stopped in the span. To have that one too, it
// would have to call each that was renamed or removed in the months before a new stop.
//
// It takes stoppedInTimeout at most, and logs and records its failure.
func (s *Service) StoppedIn(ctx context.Context, p Project, from, to time.Time) (stopped []Stopped, sure bool, err error) {
	limited, cancel := context.WithTimeout(ctx, stoppedInTimeout)
	defer cancel()
	r := reader{ch: s.ch, releases: s.releases, project: p, to: to}
	kinds, _, sure, err := r.stoppedSince(limited, from)
	if err == nil {
		kinds, err = r.stillSilent(limited, kinds)
	}
	if err != nil {
		slog.ErrorContext(ctx, "read the events that stopped in a span", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, false, err
	}
	kinds = mostSent(kinds)
	if err := r.nameReleases(limited, kinds); err != nil {
		return nil, false, err // the releases service logged and recorded it
	}
	for _, k := range kinds {
		stopped = append(stopped, Stopped{
			Kind: k.kind, Visitors: k.visitors, LastSeen: k.lastDay().last.UTC(), AutoCaptured: k.autoCaptured(), LastRelease: k.release,
		})
	}
	return stopped, sure, nil
}

// stoppedEvents checks for events that stopped while people kept visiting the
// project.
func (r reader) stoppedEvents(ctx context.Context) (*healthv1.TrackingCheck, error) {
	stopped, judged, sure, err := r.stoppedSince(ctx, time.Time{})
	if err != nil {
		return nil, err
	}
	if !sure {
		// One that pug has its own name for may only have been renamed, so it isn't judged.
		all := len(stopped)
		stopped = slices.DeleteFunc(stopped, func(k sentKind) bool { return ownName(k.kind) != "" })
		judged -= all - len(stopped)
	}
	// mostSent sorts stopped itself, so these are the ones the check lists.
	if err := r.nameReleases(ctx, mostSent(stopped)); err != nil {
		return nil, fmt.Errorf("%w: %w", errRecorded, err) // by the releases service
	}
	return stoppedEventsCheck(stopped, judged), nil
}

// stoppedSince reads the events that had stopped by r.to while people kept
// visiting the project, less those that already had by since, and how many could be
// judged. By the zero time none had. It is sure when it knows of each whether it goes
// on under pug's own name. It counts the project's visitors only once an event is
// overdue.
func (r reader) stoppedSince(ctx context.Context, since time.Time) (stopped []sentKind, judged int, sure bool, err error) {
	loc, err := tzx.Load(r.project.Timezone)
	if err != nil {
		return nil, 0, false, fmt.Errorf("load the project's timezone: %w", err)
	}
	kinds, err := r.judgedKinds(ctx, loc)
	if err != nil {
		return nil, 0, false, err
	}
	var otherNamed []sentKind // those of stopped that pug has its own name for
	ends := make(map[string]time.Time, len(kinds))
	for _, k := range kinds {
		ends[k.kind] = startOf(k.lastDay().day+1, loc)
		if !k.overdue(r.to, loc) {
			continue
		}
		stopped = append(stopped, k)
		if ownName(k.kind) != "" {
			otherNamed = append(otherNamed, k)
		}
	}
	if len(stopped) == 0 {
		return nil, len(kinds), true, nil
	}
	visitors, err := r.visitorsByDay(ctx, loc)
	if err != nil {
		return nil, 0, false, err
	}
	days, sure := r.bothNamesByDay(ctx, otherNamed, loc)
	hadStopped := func(k sentKind, now time.Time) bool {
		if !k.overdue(now, loc) || !k.visitedSince(visitors, now, loc) {
			return false
		}
		// Once pug's own name can be judged by itself, its stop is listed under it.
		if end, found := ends[ownName(k.kind)]; found && end.Before(now) {
			now = end
		}
		return !k.takenOver(days[k.kind], now, loc)
	}
	stopped = slices.DeleteFunc(stopped, func(k sentKind) bool { return !hadStopped(k, r.to) || hadStopped(k, since) })
	return stopped, len(kinds), sure, nil
}

// bothNamesByDay returns, by the event's name, what came under each of kinds and under
// pug's own name for it on each day since the first of their four weeks, and how many
// visitors there were. It isn't ok when it couldn't read that. Each event then goes by its
// own name alone, and the caller decides what that is worth. So the failure is logged and
// recorded here and goes no further.
func (r reader) bothNamesByDay(ctx context.Context, kinds []sentKind, loc *time.Location) (days map[string]map[int32]twoNames, ok bool) {
	if len(kinds) == 0 {
		return nil, true
	}
	first := slices.MinFunc(kinds, func(a, b sentKind) int { return cmp.Compare(a.lastDay().day, b.lastDay().day) })
	from := startOf(first.lastDay().day-fourWeeks+1, loc)
	limited, cancel := context.WithTimeout(ctx, takeOverTimeout)
	defer cancel()
	days, err := r.othersByDay(limited, kinds, from, loc)
	if err == nil {
		err = r.addActions(limited, days, kinds, from, loc)
	}
	if err != nil {
		slog.ErrorContext(ctx, "read what came under pug's own names for events that stopped", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, false
	}
	return days, true
}

// readsFrom is how far back this check reads events: as long as a stop is
// reported, and the four weeks before.
func (r reader) readsFrom() time.Time {
	return r.to.Add(-stoppedShown - fourWeeks*24*time.Hour)
}

// fromPeople holds a read to what the project's visitors sent since readsFrom. A
// bot would keep an event going that people no longer send.
func (r reader) fromPeople(more ...chq.Condition) []chq.Condition {
	return append([]chq.Condition{
		chq.Eq("project_id", r.project.ID),
		chq.Gte("occur_time", r.readsFrom()),
		chq.Lt("occur_time", r.to),
		chq.BotFilter(false, ""),
	}, more...)
}

// judgedKinds reads the events that can be judged: those last seen no longer ago
// than stoppedShown, first seen on the first day of their four weeks or before,
// and sent by minVisitors in them.
func (r reader) judgedKinds(ctx context.Context, loc *time.Location) ([]sentKind, error) {
	days := chq.NewQuery().
		Select("kind").
		SelectExpr("toInt32(toDate(occur_time, ?)) AS day", loc.String()).
		Select("uniqState(distinct_id) AS visitors", "max(platform = 'web') AS web", "min(occur_time) AS first", "max(occur_time) AS last").
		From("events").
		Where(r.fromPeople(chq.RawCond("kind NOT IN ('rage_click', 'dead_click')"))...).
		GroupBy("kind", "day")
	dated := chq.NewQuery().
		Select("*", "max(day) OVER (PARTITION BY kind) AS last_day").
		From("days")
	// An event sent only now and then can have been first seen before readsFrom,
	// which the rollup tells without reading those events. A date before the
	// project was created is an import's or a wrong clock's, and shows nothing.
	seenBefore := chq.NewQuery().
		Select("kind").
		From(rollup30m.Table).
		Where(
			chq.Eq("project_id", r.project.ID),
			chq.Eq("dim_name", "$__total__"),
			chq.BotFilter(false, ""),
			chq.Gte("bucket", r.project.CreateTime.UTC()),
			chq.Lt("bucket", r.readsFrom().UTC()),
		)
	inFourWeeks := fmt.Sprintf("day > last_day - %d", fourWeeks)
	kinds := chq.NewQuery().
		Select(
			"kind",
			"uniqMergeIf(visitors, "+inFourWeeks+") AS different",
			"max(web) AS from_web",
			"arraySort(groupArrayIf((day, finalizeAggregation(visitors), first, last), "+inFourWeeks+")) AS sent",
			"max(day) - min(day) AS history",
			"max(last) AS last_seen",
		).
		From("dated").
		GroupBy("kind")
	query, args, err := chq.NewQuery().
		With("days", days).
		With("dated", dated).
		With("kinds", kinds).
		With("seen_before", seenBefore).
		Select("kind", "different", "from_web", "sent.1", "sent.2", "sent.3", "sent.4").
		From("kinds").
		Where(
			chq.Gte("different", minVisitors),
			chq.Or(chq.Gte("history", fourWeeks-1), chq.RawCond("kind IN (SELECT kind FROM seen_before)")),
			chq.Gte("last_seen", r.to.Add(-stoppedShown)),
		).
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of each event's days: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read each event's days: %w", err)
	}
	defer rows.Close()
	var out []sentKind
	for rows.Next() {
		var k sentKind
		var different uint64
		var day []int32
		var visitors []uint64
		var first, last []time.Time
		if err := rows.Scan(&k.kind, &different, &k.web, &day, &visitors, &first, &last); err != nil {
			return nil, fmt.Errorf("scan an event's days: %w", err)
		}
		k.visitors = int64(different)
		for i := range day {
			k.days = append(k.days, sentDay{day: day[i], visitors: int64(visitors[i]), first: first[i], last: last[i]})
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read each event's days: %w", err)
	}
	return out, nil
}

// visitorsByDay reads how many visitors the project had on each day that had any.
func (r reader) visitorsByDay(ctx context.Context, loc *time.Location) (map[int32]int64, error) {
	query, args, err := chq.NewQuery().
		SelectExpr("toInt32(toDate(occur_time, ?)) AS day", loc.String()).
		Select("uniq(distinct_id)").
		From("events").
		Where(r.fromPeople()...).
		GroupBy("day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of the project's visitors: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read the project's visitors: %w", err)
	}
	defer rows.Close()
	out := map[int32]int64{}
	for rows.Next() {
		var day int32
		var visitors uint64
		if err := rows.Scan(&day, &visitors); err != nil {
			return nil, fmt.Errorf("scan a day's visitors: %w", err)
		}
		out[day] = int64(visitors)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the project's visitors: %w", err)
	}
	return out, nil
}

// othersByDay reads, by the name of each of kinds, how many visitors the project had on
// each day since from that had any, and how many of those sent something else than it and
// pug's own name for it.
func (r reader) othersByDay(ctx context.Context, kinds []sentKind, from time.Time, loc *time.Location) (map[string]map[int32]twoNames, error) {
	counts := []string{"uniq(distinct_id)"}
	var names []any
	out := make(map[string]map[int32]twoNames, len(kinds))
	for _, k := range kinds {
		counts = append(counts, "uniqIf(distinct_id, kind NOT IN (?, ?))")
		names = append(names, k.kind, ownName(k.kind))
		out[k.kind] = map[int32]twoNames{}
	}
	query, args, err := chq.NewQuery().
		SelectExpr("toInt32(toDate(occur_time, ?)) AS day", loc.String()).
		SelectExpr("["+strings.Join(counts, ", ")+"]", names...).
		From("events").
		Where(r.fromPeople(chq.Gte("occur_time", from))...).
		GroupBy("day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the query of who sent something else: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read who sent something else: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day int32
		var n []uint64
		if err := rows.Scan(&day, &n); err != nil {
			return nil, fmt.Errorf("scan who sent something else on a day: %w", err)
		}
		for i, k := range kinds {
			out[k.kind][day] = twoNames{visitors: int64(n[0]), others: int64(n[i+1])}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read who sent something else: %w", err)
	}
	return out, nil
}

// addActions adds to days, by the name of each of kinds, what came under it and under
// pug's own name for it on each day since from.
func (r reader) addActions(ctx context.Context, days map[string]map[int32]twoNames, kinds []sentKind, from time.Time, loc *time.Location) error {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = k.kind
	}
	query, args, err := chq.NewQuery().
		With("sent", r.sentUnder(names, loc.String(), from)).
		Select("name", "day", "sum(greatest(n, own_n))", "sum(n)", "sum(own_n)").
		From(eachName).
		GroupBy("name", "day").
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return fmt.Errorf("build the query of what came on each day: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read what came on each day: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var day int32
		var either, old, own uint64
		if err := rows.Scan(&kind, &day, &either, &old, &own); err != nil {
			return fmt.Errorf("scan what came on a day: %w", err)
		}
		days[kind][day] = days[kind][day].plus(twoNames{either: int64(either), old: int64(old), own: int64(own)})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read what came on each day: %w", err)
	}
	return nil
}
