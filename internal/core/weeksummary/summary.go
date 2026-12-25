package weeksummary

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	// busyWeek is the fewest visitors a project needs, in the week or in one it is compared with, for any of its counts
	// to be judged.
	busyWeek = 50
	// pageView is the event that sources and bursts are about.
	pageView = "page_view"
)

// ErrNotOver is a week that isn't over.
var ErrNotOver = errors.New("weeksummary: the week isn't over")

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
// that isn't over. It reads one thing after another, to go easy on ClickHouse.
func (s *Service) Summarize(ctx context.Context, p Project, date, now time.Time) (*findingsv1.WeekSummary, error) {
	loc, err := tzx.Load(p.Timezone)
	if err != nil {
		slog.ErrorContext(ctx, "a project's time zone failed to load", slogx.Error(err), slog.String("project_id", p.ID))
		telemetry.RecordError(ctx, err)
		return nil, fmt.Errorf("sum up a week: %w", err)
	}
	if date.IsZero() {
		date = LastWeek(loc, now)
	}
	w := weekOf(loc, date)
	if w[7].After(now) {
		return nil, ErrNotOver
	}

	notes, err := annotations.ListAll(ctx, s.notes, p.ID, w[0], w[7])
	if err != nil {
		return nil, fmt.Errorf("sum up a week: %w", err)
	}
	bursts, automated := burstsIn(notes)
	notes, automated.pages = withoutAutomatedPages(notes, bursts)
	finding, visitors, err := s.visitors(ctx, p, loc, date, now, automated)
	if err != nil {
		return nil, fmt.Errorf("sum up a week: visitors: %w", err)
	}
	var sources []weekSource
	sources, automated.sources, err = sourcesIn(w, notes, bursts, p.CreateTime, func(referrer string, part insights.TimeWindow) (int64, error) {
		return s.sent(ctx, p, referrer, part, now)
	})
	if err != nil {
		return nil, fmt.Errorf("sum up a week: sources: %w", err)
	}
	weekGoals, firstGoal, err := s.goalCounts(ctx, p, w, busy(finding), automated, now)
	if err != nil {
		return nil, fmt.Errorf("sum up a week: goals: %w", err)
	}
	stopped, err := s.health.StoppedIn(ctx, trackinghealth.Project(p), w[0], w[7])
	if err != nil {
		return nil, fmt.Errorf("sum up a week: %w", err)
	}

	sortSources(sources, firstGoal)
	var came *int64
	if visitors != nil {
		came = proto.Int64(visitors.GetVisitorCount())
	}
	worked, wentWrong, stoodOut := sortNotes(w, notes, sources, came)
	stoodOut = stoodOut || len(stopped) > 0 || visitors.HasUsual() && !visitors.GetUsual()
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
		out.Changes = changes(finding, worked, automated.among(visitors.GetEventKind()))
	}
	return out.Build(), nil
}

// visitors returns the finding about how many people came in the week that holds date, and what a summary says of it,
// nil when nobody came in that week or the ones before.
func (s *Service) visitors(ctx context.Context, p Project, loc *time.Location, date, now time.Time, automated robots) (*findingsv1.Finding, *findingsv1.WeekVisitors, error) {
	// back is the week so many weeks before this one.
	back := func(weeks int) week { return weekOf(loc, date.AddDate(0, 0, -7*weeks)) }
	w := back(0)
	spec, err := s.findings.Visitors(ctx, p.ID, insights.TimeWindow{From: back(weeksBefore)[0], To: w[7]})
	if err != nil {
		return nil, nil, err
	}
	finding, err := s.findings.Count(ctx, p.ID, p.Timezone, about(spec, w), now, movedValues)
	if err != nil {
		return nil, nil, err
	}
	days, came := w.days(), finding.GetObserved().GetUserCount() > 0
	for _, b := range finding.GetBaselineWindows() {
		came = came || b.GetUserCount() > 0
		if !b.HasExclusion() {
			days = append(days, weekFrom(loc, b.GetTimeRange()).days()...)
		}
	}
	if !came {
		return finding, nil, nil
	}
	chart := insightsv1.QueryRequest_builder{Spec: spec, Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(), Timezone: &p.Timezone}.Build()
	counts, err := s.counts.CountWindows(ctx, p.ID, chart, nil, days, now)
	if err != nil {
		return nil, nil, err
	}
	kind := spec.GetEvents()[0].GetEvent().GetKind()
	automated = automated.among(kind)
	b := findingsv1.WeekVisitors_builder{
		VisitorCount:       proto.Int64(finding.GetObserved().GetUserCount()),
		DailyVisitorCounts: counts[:7],
		EventKind:          &kind,
	}
	if n := min(automated.all, *b.VisitorCount); n > 0 {
		b.AutomatedVisitorCount = &n
	}
	b.UsualVisitorCount, b.Usual = compared(finding, busy(finding), automated.all)
	if b.UsualVisitorCount != nil {
		var sum int64
		for _, n := range counts[7:] {
			sum += n
		}
		b.UsualDailyVisitorCount = proto.Float64(float64(sum) / float64(len(counts)-7))
	}
	return finding, b.Build(), nil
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
func (s *Service) goalCounts(ctx context.Context, p Project, w week, judged bool, automated robots, now time.Time) (counts []*findingsv1.WeekGoal, first string, err error) {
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
			b.VisitorCount = proto.Int64(finding.GetObserved().GetUserCount())
			b.UsualVisitorCount, b.Usual = compared(finding, judged, automated.among(g.Event.GetKind()).all)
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

// compared returns the usual number of the people f counts and, when judged, whether the week's is within its usual
// range. Both are nil when fewer than minWeeks of the weeks before count, and the second also when the automated ones among
// them make the difference.
func compared(f *findingsv1.Finding, judged bool, automated int64) (usualCount *float64, isUsual *bool) {
	var weeks []int64
	for _, b := range f.GetBaselineWindows() {
		if !b.HasExclusion() {
			weeks = append(weeks, b.GetUserCount())
		}
	}
	if len(weeks) < minWeeks {
		return nil, nil
	}
	if side, sure := judge(f.GetObserved().GetUserCount(), automated, weeks); judged && sure {
		isUsual = proto.Bool(side == 0)
	}
	return proto.Float64(f.GetObserved().GetBaseline()), isUsual
}

// busy reports whether visitors has a week, of the one it is about and those that count, in which busyWeek people came.
func busy(visitors *findingsv1.Finding) bool {
	if visitors.GetObserved().GetUserCount() >= busyWeek {
		return true
	}
	for _, b := range visitors.GetBaselineWindows() {
		if !b.HasExclusion() && b.GetUserCount() >= busyWeek {
			return true
		}
	}
	return false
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
