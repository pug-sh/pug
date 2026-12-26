package notes

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/cookieless"
	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/profiles"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

// The next-step rule: docs/architecture/notes-pass.md's "Outcome".
const (
	// stepWindow is how long after a visitor's first page view a next step
	// counts.
	stepWindow = goals.Window
	// pendingWindow is how long after that page view a visitor with no next step
	// counts as pending. The last pass that judges a source's day runs minutes
	// before the next day ends, and that day is an hour short when clocks go
	// forward, so a full stepWindow would leave the day's last visitors pending
	// for good.
	pendingWindow = 22 * time.Hour
)

// question is what a pass asks of a note's visitors: how many reached each of the project's goals or, when it has none, how
// many took a next step.
type question struct {
	goals []goals.Goal
	did   []chq.Condition // the events that reach each goal, or the next steps
}

func ask(projectID string, gs []goals.Goal) (question, error) {
	if len(gs) == 0 {
		return question{did: []chq.Condition{goals.NextStep()}}, nil
	}
	q := question{goals: gs, did: make([]chq.Condition, len(gs))}
	for i, g := range gs {
		var err error
		if q.did[i], err = goals.Condition(g.Event, projectID); err != nil {
			return question{}, fmt.Errorf("goal %s: %w", g.ID, err)
		}
	}
	return q, nil
}

// arrival is how a note's visitors arrive: with an event that events holds, whose
// columns are those of an events scan with the alias e. reaches is whether that
// event can reach a goal itself.
type arrival struct {
	events  []chq.Condition
	reaches bool
}

// landing is how visitors arrive on a site: with a page view, from domain unless
// it is "". Landing on a goal's page isn't reaching it.
func landing(domain string, q question) arrival {
	return arrival{
		events:  []chq.Condition{chq.Eq("e.kind", "page_view"), chq.When(domain != "", chq.Eq("e.referrer_domain", domain))},
		reaches: len(q.goals) == 0,
	}
}

// usualCounted reports whether o has the usual numbers for a project with the goals gs, each as it is now.
func usualCounted(o *annotationsv1.TrafficSourceOutcome, gs []goals.Goal) bool {
	if len(gs) == 0 {
		return o.HasUsualNextStepVisitorsInSpan()
	}
	return slices.EqualFunc(o.GetGoals(), gs, func(counted *annotationsv1.GoalOutcome, g goals.Goal) bool {
		return counted.GetGoalId() == g.ID && counted.GetGoalEtag() == g.Etag()
	})
}

// outcome counts what the visitors from domain to the project over span did: how many reached each of its goals gs or, when
// it has none, how many took a next step, and how many of the project's visitors usually do in as much time. It keeps
// kept's usual counts when they are of the same goals: those of the note's last write, or nil when the note covers more
// time than it did then. With them it keeps which goals get a count, which goes by the kind that most visitors were then:
// only events that arrive late bring the same time more visitors, and those few don't turn a clear majority.
func (r reader) outcome(ctx context.Context, projectID, domain string, created time.Time, loc *time.Location, span coreannotations.Span,
	gs []goals.Goal, kept *annotationsv1.TrafficSourceOutcome,
) (*annotationsv1.TrafficSourceOutcome, error) {
	q, err := ask(projectID, gs)
	if err != nil {
		return nil, err
	}
	spans, err := r.nextSteps(ctx, projectID, landing(domain, q), q, span)
	if err != nil {
		return nil, err
	}
	counts := spans[0]
	o := proto.CloneOf(kept)
	if !usualCounted(kept, gs) {
		if o, err = r.usualOutcome(ctx, projectID, created, loc, span, q, 2*counts.cookieless > counts.visitors); err != nil {
			return nil, err
		}
	}
	o.SetVisitorCount(counts.visitors)
	if len(gs) == 0 {
		o.SetNextStepVisitorCount(counts.did[0])
		o.SetPendingVisitorCount(counts.pending[0])
	}
	for i, g := range o.GetGoals() {
		if g.HasVisitorCount() || counts.did[i] > 0 {
			g.SetVisitorCount(counts.did[i])
			g.SetPendingVisitorCount(counts.pending[i])
		}
	}
	return o, nil
}

// usualOutcome counts what is usual for the project before a note over span, whatever brought its visitors: how many it
// had over the historyDays before and how many of them did what q asks, and the average of how many did over each of
// spansBefore, when there are any. No visitor from before the project was created counts, since an event dated then is an
// import's or a wrong clock's. A goal gets a visitor count, of none yet, only when somebody of the kind of the note's
// visitors, cookieless or not, reached it in the historyDays: otherwise pug may not see such visitors reach it at all.
func (r reader) usualOutcome(ctx context.Context, projectID string, created time.Time, loc *time.Location, span coreannotations.Span,
	q question, mostlyCookieless bool,
) (*annotationsv1.TrafficSourceOutcome, error) {
	earlier, err := r.spansBefore(ctx, projectID, created, loc, span)
	if err != nil {
		return nil, err
	}
	history := coreannotations.Span{Start: span.Start.Add(-historyDays * 24 * time.Hour), End: span.Start}
	if created.After(history.Start) {
		history.Start = created
	}
	counts, err := r.nextSteps(ctx, projectID, landing("", q), q, append([]coreannotations.Span{history}, earlier...)...)
	if err != nil {
		return nil, err
	}
	before := counts[0]
	o := annotationsv1.TrafficSourceOutcome_builder{UsualVisitorCount: proto.Int64(before.visitors)}
	if len(q.goals) == 0 {
		o.UsualNextStepVisitorCount, o.UsualNextStepVisitorsInSpan = proto.Int64(before.did[0]), average(counts[1:], 0)
	}
	for i, g := range q.goals {
		alike := before.didCookieless[i]
		if !mostlyCookieless {
			alike = before.did[i] - alike
		}
		counted := annotationsv1.GoalOutcome_builder{
			GoalId: proto.String(g.ID), GoalEtag: proto.String(g.Etag()), DisplayName: proto.String(g.DisplayName),
			UsualVisitorsInSpan: average(counts[1:], i),
		}
		if alike > 0 {
			counted.VisitorCount = proto.Int64(0)
		}
		o.Goals = append(o.Goals, counted.Build())
	}
	return o.Build(), nil
}

// average is how many visitors did the ith thing asked about in an average one of counts, or nil when there are none.
func average(counts []stepCounts, i int) *float64 {
	if len(counts) == 0 {
		return nil
	}
	var did int64
	for _, c := range counts {
		did += c.did[i]
	}
	return proto.Float64(float64(did) / float64(len(counts)))
}

// spansBefore returns the earlierSpans of a note over span in the project, none when its site had no page view before the
// note since the project was created.
func (r reader) spansBefore(ctx context.Context, projectID string, created time.Time, loc *time.Location, span coreannotations.Span,
) ([]coreannotations.Span, error) {
	first, err := r.firstPageViews(ctx, []string{projectID}, map[string]time.Time{projectID: created},
		span.Start.Add(-(historyDays+1)*24*time.Hour), span.Start)
	if err != nil {
		return nil, err
	}
	tracked, ok := first[projectID]
	if !ok {
		return nil, nil
	}
	return earlierSpans(span, tracked, loc), nil
}

// earlierSpans returns span's hours on the days before it, latest first: from and to the same local times in loc, a whole
// number of days back and historyDays at most. None overlaps the next, so a span of more than a day has fewer. None starts
// before tracked, when pug began to track the site.
func earlierSpans(span coreannotations.Span, tracked time.Time, loc *time.Location) []coreannotations.Span {
	start, end := span.Start.In(loc), span.End.In(loc)
	next := start
	var spans []coreannotations.Span
	for days := 1; days <= historyDays; days++ {
		earlier := coreannotations.Span{Start: start.AddDate(0, 0, -days), End: end.AddDate(0, 0, -days)}
		if earlier.Start.Before(tracked) {
			break
		}
		// AddDate moves a local time that a clock change skips, so each is checked: it can end after the next one starts,
		// though the others don't, or before it starts itself.
		if earlier.End.After(next) || !earlier.End.After(earlier.Start) {
			continue
		}
		spans = append(spans, earlier)
		next = earlier.Start
	}
	return spans
}

// stepCounts counts visitors, the cookieless ones among them, and, for each thing asked about, those who did it, the
// cookieless ones among those, and those who didn't but still have time to.
type stepCounts struct {
	visitors, cookieless        int64
	did, didCookieless, pending []int64
}

// nextSteps counts, for each of spans, the project's distinct visitors who arrive
// in it, as a has it, and those of them who did each thing that q asks about
// within stepWindow of the first event they arrived with, so up to a stepWindow
// after the span. A visitor who arrives in several spans counts in each. A
// visitor is a distinct id, as in the note's own count, but a step is its
// person's: identify() gives a visitor another id, under which they sign up or
// buy. It reads events, those that ingest didn't tag as a bot's.
func (r reader) nextSteps(ctx context.Context, projectID string, a arrival, q question, spans ...coreannotations.Span) ([]stepCounts, error) {
	from, to := spans[0].Start, spans[0].End
	starts, ends := make([]int64, len(spans)), make([]int64, len(spans))
	for i, span := range spans {
		starts[i], ends[i] = span.Start.UnixMilli(), span.End.UnixMilli()
		if span.Start.Before(from) {
			from = span.Start
		}
		if span.End.After(to) {
			to = span.End
		}
	}
	until := to.Add(stepWindow)
	if r.now.Before(until) {
		until = r.now // a look into the past doesn't know yet what they did next
	}
	after := ">"
	if a.reaches {
		after = ">="
	}
	did, args := make([]string, len(q.did)), []any{len(q.did) + 1}
	for i, cond := range q.did {
		did[i] = cond.SQL()
		args = append(args, cond.Args()...)
	}
	arrivals := chq.NewQuery().
		Select("e.distinct_id AS distinct_id", profiles.IdentityUserKeyExpr()+" AS user_key", "min(e.occur_time) AS arrived_at").
		SelectExpr("arrayJoin(arrayFilter((n, since, until) -> toUnixTimestamp64Milli(e.occur_time) >= since AND toUnixTimestamp64Milli(e.occur_time) < until, "+
			"arrayEnumerate(?), ?, ?)) AS span", starts, starts, ends).
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", to.UTC()),
		).
		Where(a.events...).
		GroupBy("distinct_id", "user_key", "span")
	// Each arrival with each thing asked about, by its number from 1.
	pairs := chq.NewQuery().
		Select("*").
		SelectExpr("toUInt64(arrayJoin(range(1, ?))) AS asked", len(q.did)+1).
		From("arrivals")
	steps := chq.NewQuery().
		Select(profiles.IdentityUserKeyExpr()+" AS user_key", "e.occur_time AS occur_time").
		SelectExpr("toUInt64(arrayJoin(arrayFilter((n, did) -> did, range(1, ?), ["+strings.Join(did, ", ")+"]))) AS asked", args...).
		From(profiles.IdentityJoinedEvents()).
		Where(
			chq.Eq("e.project_id", projectID),
			chq.BotFilter(false, "e"),
			chq.Gte("e.occur_time", from.UTC()),
			chq.Lt("e.occur_time", until.UTC()),
			chq.Or(q.did...),
		)
	// ASOF: each arrival meets only its person's first step after it. Meeting every step of theirs would cost a person with
	// many ids as many rows as their ids times their steps, and a site that identifies everyone as one user has such a person.
	visitors := chq.NewQuery().
		Select("a.span AS span", "a.asked AS asked", "a.arrived_at AS arrived_at",
			"startsWith(a.distinct_id, '"+cookieless.IDPrefix+"') AS cookieless").
		SelectExpr("s.occur_time "+after+" a.arrived_at AND s.occur_time < a.arrived_at + toIntervalSecond(?) AS did",
			int64(stepWindow/time.Second)).
		From(fmt.Sprintf("pairs AS a ASOF LEFT JOIN steps AS s ON s.asked = a.asked AND s.user_key = a.user_key AND s.occur_time %s a.arrived_at", after))
	inTime := chq.Gt("arrived_at", r.now.Add(-pendingWindow))
	query, args, err := profiles.WithIdentityUnion(chq.NewQuery(), projectID).
		With("arrivals", arrivals).
		With("pairs", pairs).
		With("steps", steps).
		With("visitors", visitors).
		Select("span", "asked", "count()", "countIf(cookieless)", "countIf(did)", "countIf(did AND cookieless)").
		SelectExpr("countIf(NOT did AND "+inTime.SQL()+")", inTime.Args()...).
		From("visitors").
		GroupBy("span", "asked").
		WithJoinDefaults().
		WithMaxMemoryUsage(readMaxMemory).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build the next steps query: %w", err)
	}
	rows, err := r.ch.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read next steps: %w", err)
	}
	defer rows.Close()
	out := make([]stepCounts, len(spans)) // zeros for a span with no visitors, which has no row
	for i := range out {
		out[i].did, out[i].didCookieless, out[i].pending = make([]int64, len(did)), make([]int64, len(did)), make([]int64, len(did))
	}
	for rows.Next() {
		var (
			span                                                             uint32 // from 1, as arrayEnumerate counts
			thing, visited, visitedCookieless, does, doesCookieless, pending uint64
		)
		if err := rows.Scan(&span, &thing, &visited, &visitedCookieless, &does, &doesCookieless, &pending); err != nil {
			return nil, fmt.Errorf("scan next steps: %w", err)
		}
		c := &out[span-1]
		c.visitors, c.cookieless = int64(visited), int64(visitedCookieless)
		c.did[thing-1], c.didCookieless[thing-1], c.pending[thing-1] = int64(does), int64(doesCookieless), int64(pending)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read next steps: %w", err)
	}
	return out, nil
}
