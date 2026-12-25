package weeksummary

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/findings"
	"github.com/pug-sh/pug/internal/core/goals"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/trackinghealth"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	sharedannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	sharedtrackinghealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

const (
	// weeksBefore is how many weeks findings compare one with.
	weeksBefore = 4
	// minWeeks is the fewest of them that make a number usual.
	minWeeks = 2
	// busyWeek is the fewest visitors who don't look automated a project needs, in the week or in one it is compared
	// with, for any of its counts to be judged.
	busyWeek = 50
	// pageView is the event that sources and bursts are about.
	pageView = "page_view"
)

// ErrNotOver is a week that isn't over.
var ErrNotOver = errors.New("weeksummary: the week isn't over")

// errUnsure is a week that isn't sure which events stopped. The read that would tell is recorded where it failed.
var errUnsure = errors.New("an event that stopped may only have been renamed")

// Project is what a summary needs of a project.
type Project struct {
	ID         string
	CreateTime time.Time
	Timezone   string // its reporting zone, "" for UTC
}

// explainer is *findings.Service, but in tests.
type explainer interface {
	Count(ctx context.Context, projectID, timezone string, req *findingsv1.ExplainRequest, now time.Time, values int) (*findingsv1.Finding, error)
	Visitors(ctx context.Context, projectID string, span insights.TimeWindow) (*insightsv1.InsightQuerySpec, error)
}

// Service sums up projects' weeks.
type Service struct {
	counts   *insights.Executor
	findings explainer
	goals    *goals.Service
	health   *trackinghealth.Service
	notes    *annotations.Service
}

func NewService(x *insights.Executor, f *findings.Service, g *goals.Service, health *trackinghealth.Service, notes *annotations.Service) *Service {
	return &Service{counts: x, findings: f, goals: g, health: health, notes: notes}
}

// Summarize sums up the week that holds date, or the last whole one for the zero date. It returns ErrNotOver for a week
// that isn't over, and an error too when it isn't sure which events stopped: it might call the week quiet, or a rename a
// stop.
func (s *Service) Summarize(ctx context.Context, p Project, date, now time.Time) (*findingsv1.WeekSummary, error) {
	summary, sure, err := s.sumUp(ctx, p, date, now)
	if err != nil {
		return nil, err
	}
	if !sure {
		return nil, fmt.Errorf("sum up a week: %w", errUnsure)
	}
	return summary, nil
}

// sumUp is Summarize, but returns a week that isn't sure which events stopped too, and tells so. When trackinghealth's
// StoppedIn isn't sure, one that was only renamed may be among them, or one that stopped be missing. It reads one thing
// after another, to go easy on ClickHouse.
func (s *Service) sumUp(ctx context.Context, p Project, date, now time.Time) (summary *findingsv1.WeekSummary, sure bool, err error) {
	loc, err := tzx.Load(p.Timezone)
	if err != nil {
		slog.ErrorContext(ctx, "a project's time zone failed to load", slogx.Error(err), slog.String("project_id", p.ID))
		telemetry.RecordError(ctx, err)
		return nil, false, fmt.Errorf("sum up a week: %w", err)
	}
	if date.IsZero() {
		date = LastWeek(loc, now)
	}
	w, oldest := weekOf(loc, date), weekOf(loc, date.AddDate(0, 0, -7*weeksBefore))
	if w[7].After(now) {
		return nil, false, ErrNotOver
	}

	// The notes of the weeks before tell how many robots came in those.
	notes, err := annotations.ListAll(ctx, s.notes, p.ID, oldest[0], w[7])
	if err != nil {
		return nil, false, fmt.Errorf("sum up a week: %w", err)
	}
	bursts := burstsIn(notes)
	automated := robotsIn(w, bursts)
	notes, automated.pages = withoutAutomatedPages(notes, bursts)
	finding, visitors, busy, err := s.visitors(ctx, p, loc, w, oldest, bursts, now)
	if err != nil {
		return nil, false, fmt.Errorf("sum up a week: visitors: %w", err)
	}
	var sources []weekSource
	sources, automated.sources, err = sourcesIn(w, notes, bursts, p.CreateTime, func(referrer string, part insights.TimeWindow) (int64, error) {
		return s.sent(ctx, p, referrer, part, now)
	})
	if err != nil {
		return nil, false, fmt.Errorf("sum up a week: sources: %w", err)
	}
	weekGoals, firstGoal, err := s.goalCounts(ctx, p, loc, w, busy, bursts, now)
	if err != nil {
		return nil, false, fmt.Errorf("sum up a week: goals: %w", err)
	}
	stopped, sure, err := s.health.StoppedIn(ctx, trackinghealth.Project(p), w[0], w[7])
	if err != nil {
		return nil, false, fmt.Errorf("sum up a week: %w", err)
	}

	sortSources(sources, firstGoal)
	worked, wentWrong, stoodOut := sortNotes(w, notes, sources, visitors)
	stoodOut = stoodOut || len(stopped) > 0 || visitors.HasUsual() && !visitors.GetUsual() || visitors.GetFewerWithoutAutomated()
	for _, g := range weekGoals {
		stoodOut = stoodOut || g.HasUsual() && !g.GetUsual()
	}
	out := findingsv1.WeekSummary_builder{
		TimeZone:      proto.String(loc.String()),
		TimeRange:     w.timeRange(),
		Filling:       proto.Bool(finding.GetFilling()),
		Quiet:         proto.Bool(!stoodOut),
		Visitors:      visitors,
		Worked:        toShared(worked),
		WorkedSources: toWeekSources(sources),
		WentWrong:     toShared(wentWrong),
		StoppedEvents: toStoppedEvents(stopped),
		Goals:         weekGoals,
		ComputeTime:   timestamppb.New(now),
	}
	if visitors.HasUsualVisitorCount() {
		kind := visitors.GetEventKind()
		out.Changes = changes(finding, worked, automated.among(kind), averageRobots(earlierWeeks(loc, finding, kind, bursts)))
	}
	return out.Build(), sure, nil
}

// visitors returns the finding about how many people came in w, what a summary says of it, nil when nobody came in w or the
// weeks before, and whether enough came in one of them for w's counts to be judged. bursts are the project's since oldest,
// the first of those weeks.
func (s *Service) visitors(ctx context.Context, p Project, loc *time.Location, w, oldest week, bursts []annotations.BurstVisitors, now time.Time) (*findingsv1.Finding, *findingsv1.WeekVisitors, bool, error) {
	spec, err := s.findings.Visitors(ctx, p.ID, insights.TimeWindow{From: oldest[0], To: w[7]})
	if err != nil {
		return nil, nil, false, err
	}
	finding, err := s.findings.Count(ctx, p.ID, p.Timezone, about(spec, w), now, movedValues)
	if err != nil {
		return nil, nil, false, err
	}
	kind, total := spec.GetEvents()[0].GetEvent().GetKind(), finding.GetObserved().GetUserCount()
	came := total
	for _, b := range finding.GetBaselineWindows() {
		came += b.GetUserCount()
	}
	if came == 0 {
		return finding, nil, false, nil
	}
	var before []int64 // the people of each earlier week that counts
	var robotsBefore int64
	overnight := false
	days := w.days()
	for _, e := range earlierWeeks(loc, finding, kind, bursts) {
		if people, known := e.people(); known {
			before = append(before, people)
			robotsBefore += e.robots.whole
			overnight = overnight || e.robots.overnight
			days = append(days, e.week.days()...)
		}
	}
	chart := insightsv1.QueryRequest_builder{Spec: spec, Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), Timezone: &p.Timezone}.Build()
	counts, err := s.counts.CountWindows(ctx, p.ID, chart, nil, days, now)
	if err != nil {
		return nil, nil, false, err
	}
	b := findingsv1.WeekVisitors_builder{VisitorCount: &total, DailyVisitorCounts: counts[:7], EventKind: &kind}
	automated := robotsIn(w, bursts).among(kind)
	// A chart can have fewer visitors than a note counted: it estimates a large site's, and events get deleted.
	whole := min(automated.whole, total)
	if whole > 0 {
		b.AutomatedVisitorCount = &whole
	}
	busy := slices.Max(append(before, total-automated.all)) >= busyWeek
	b.UsualVisitorCount, b.Usual = compared(total, automated.all, before, busy)
	if b.UsualVisitorCount != nil {
		// The robots of a burst over the week's edge are still among these, so fewer is certain.
		if busy && b.Usual == nil && sideOf(total-whole, before) < 0 {
			b.FewerWithoutAutomated = proto.Bool(true)
		}
		// A robot that stayed over a midnight is in two of the days, and its burst's note doesn't say how many did.
		if !overnight {
			b.UsualDailyVisitorCount = proto.Float64(float64(max(sum(counts[7:])-robotsBefore, 0)) / float64(len(counts)-7))
		}
	}
	return finding, b.Build(), busy, nil
}

// earlierWeek is a week that a finding compares another with.
type earlierWeek struct {
	week     week
	visitors int64 // robots included
	robots   robots
}

// earlierWeeks returns the weeks that count for f, a finding about the people who sent an event of kind.
func earlierWeeks(loc *time.Location, f *findingsv1.Finding, kind string, bursts []annotations.BurstVisitors) []earlierWeek {
	var weeks []earlierWeek
	for _, b := range f.GetBaselineWindows() {
		if !b.HasExclusion() {
			w := weekFrom(loc, b.GetTimeRange())
			weeks = append(weeks, earlierWeek{week: w, visitors: b.GetUserCount(), robots: robotsIn(w, bursts).among(kind)})
		}
	}
	return weeks
}

// people returns how many of e's visitors weren't robots. That isn't known when a burst goes over the week's edge, or when
// the chart has fewer visitors than the bursts.
func (e earlierWeek) people() (n int64, known bool) {
	n = e.visitors - e.robots.whole
	return n, n >= 0 && e.robots.whole == e.robots.all
}

// sent returns how many visitors referrer sent in part, each once, as pug's note about it counts them.
func (s *Service) sent(ctx context.Context, p Project, referrer string, part insights.TimeWindow, now time.Time) (int64, error) {
	chart := insightsv1.QueryRequest_builder{
		Spec:        peopleWho(commonv1.EventFilter_builder{Kind: proto.String(pageView)}.Build()),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), Timezone: &p.Timezone,
	}.Build()
	counts, err := s.counts.CountWindows(ctx, p.ID, chart, &insights.SeriesValue{Property: referrerProperty, Value: referrer}, []insights.TimeWindow{part}, now)
	if err != nil {
		return 0, err
	}
	return counts[0], nil
}

// goalCounts returns how many people reached each of the project's goals in w, and the id of the first goal, "" for
// none. judged is whether enough people came for a goal's count to be judged.
func (s *Service) goalCounts(ctx context.Context, p Project, loc *time.Location, w week, judged bool, bursts []annotations.BurstVisitors, now time.Time) (counts []*findingsv1.WeekGoal, first string, err error) {
	all, err := s.goals.List(ctx, p.ID)
	if err != nil {
		return nil, "", err
	}
	for _, g := range all {
		b := findingsv1.WeekGoal_builder{GoalId: &g.ID, DisplayName: &g.DisplayName}
		finding, err := s.findings.Count(ctx, p.ID, p.Timezone, about(peopleWho(g.Event), w), now, 0)
		switch {
		case errors.Is(err, insights.ErrTooManyRows): // it stays uncounted
		case err != nil:
			return nil, "", err
		default:
			kind, reached := g.Event.GetKind(), finding.GetObserved().GetUserCount()
			var before []int64
			for _, e := range earlierWeeks(loc, finding, kind, bursts) {
				// Nobody knows how many robots reached the goal.
				if e.robots.all == 0 {
					before = append(before, e.visitors)
				}
			}
			b.VisitorCount = &reached
			b.UsualVisitorCount, b.Usual = compared(reached, robotsIn(w, bursts).among(kind).all, before, judged)
		}
		counts = append(counts, b.Build())
	}
	if len(all) > 0 {
		first = all[0].ID
	}
	return counts, first, nil
}

// peopleWho counts the people who sent event, each once.
func peopleWho(event *commonv1.EventFilter) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event:       event,
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_UNIQUE_USERS.Enum(),
		}.Build()},
		IncludeCookieless: proto.Bool(true),
	}.Build()
}

// about asks for spec's count in w beside the weeks before.
func about(spec *insightsv1.InsightQuerySpec, w week) *findingsv1.ExplainRequest {
	return findingsv1.ExplainRequest_builder{
		Spec: spec, TimeRange: w.timeRange(), Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

// compared returns the usual number of people, by before, those of each earlier week that counts, and when judged, whether
// n, the week's, is within its usual range. Both are nil with fewer than minWeeks of those. The second is also nil when it
// would be another without automated of the week's people.
func compared(n, automated int64, before []int64, judged bool) (usualCount *float64, isUsual *bool) {
	if len(before) < minWeeks {
		return nil, nil
	}
	if side := sideOf(n, before); judged && side == sideOf(max(n-automated, 0), before) {
		isUsual = proto.Bool(side == 0)
	}
	return proto.Float64(float64(sum(before)) / float64(len(before))), isUsual
}

func sum(counts []int64) int64 {
	var total int64
	for _, n := range counts {
		total += n
	}
	return total
}

func toShared(notes []*annotationsv1.Annotation) []*sharedannotationsv1.Annotation {
	var out []*sharedannotationsv1.Annotation
	for _, n := range notes {
		out = append(out, annotations.ToShared(n))
	}
	return out
}

func toWeekSources(sources []weekSource) []*findingsv1.WeekSource {
	var out []*findingsv1.WeekSource
	for _, s := range sources {
		out = append(out, findingsv1.WeekSource_builder{
			AnnotationId: proto.String(s.note.GetId()), VisitorCount: &s.visitors, StoodOut: &s.stoodOut,
		}.Build())
	}
	return out
}

func toStoppedEvents(stopped []trackinghealth.Stopped) []*sharedtrackinghealthv1.StoppedEvent {
	var out []*sharedtrackinghealthv1.StoppedEvent
	for _, e := range stopped {
		out = append(out, sharedtrackinghealthv1.StoppedEvent_builder{
			EventKind:     &e.Kind,
			VisitorCount:  &e.Visitors,
			LastEventTime: timestamppb.New(e.LastSeen),
			AutoCaptured:  &e.AutoCaptured,
			LastRelease:   e.LastRelease,
		}.Build())
	}
	return out
}

func (w week) timeRange() *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: timestamppb.New(w[0]), To: timestamppb.New(w[7])}.Build()
}

// weekFrom returns r, a week that a finding compared another with. Its ends are r's, which are at 1:00 where the other's
// are, for a Monday whose midnight the clocks skipped.
func weekFrom(loc *time.Location, r *commonv1.TimeRange) week {
	from := r.GetFrom().AsTime()
	y, m, d := from.In(loc).Date()
	w := weekOf(loc, time.Date(y, m, d, 0, 0, 0, 0, time.UTC))
	w[0], w[7] = from, r.GetTo().AsTime()
	return w
}

// days returns the seven days of w.
func (w week) days() []insights.TimeWindow {
	days := make([]insights.TimeWindow, 7)
	for i := range days {
		days[i] = insights.TimeWindow{From: w[i], To: w[i+1]}
	}
	return days
}
