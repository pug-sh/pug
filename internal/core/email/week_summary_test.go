package email_test

import (
	"html"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/templates"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	trackinghealthv1 "github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1"
)

const (
	weekChartURL       = "https://dashboard.example/p/p1/overview?gr=2"
	weekUnsubscribeURL = "https://api.example/alerts/unsubscribe/week-summary?token=tok"
)

var kolkata = time.FixedZone("IST", 5*60*60+30*60)

// at is a time in 2026, by Kolkata's clock.
func at(month time.Month, day, hour, minute int) *timestamppb.Timestamp {
	return timestamppb.New(time.Date(2026, month, day, hour, minute, 0, 0, kolkata))
}

// weekOf is the week that starts on a Monday in 2026.
func weekOf(month time.Month, monday int) *commonv1.TimeRange {
	return commonv1.TimeRange_builder{From: at(month, monday, 0, 0), To: at(month, monday+7, 0, 0)}.Build()
}

// goodWeek and fewerWeek are the two weeks `pug email preview` shows.
func goodWeek() *findingsv1.WeekSummary {
	return findingsv1.WeekSummary_builder{
		TimeRange: weekOf(time.March, 9),
		Visitors: findingsv1.WeekVisitors_builder{
			VisitorCount: proto.Int64(1240), UsualVisitorCount: proto.Float64(830.4), Usual: proto.Bool(false),
			DailyVisitorCounts: []int64{118, 415, 342, 148, 121, 98, 104}, UsualDailyVisitorCount: proto.Float64(124.6),
		}.Build(),
		Worked: []*annotationsv1.Annotation{
			sourceNote("news.ycombinator.com", 412, at(time.March, 10, 14, 0), at(time.March, 12, 0, 0),
				goalOutcome("Sign up", 34, 0, 6.8), goalOutcome("Book a call", 3, 0, 1)),
			pageNote("/blog/faster-builds", 371, at(time.March, 10, 13, 30)),
			bestDayNote(at(time.March, 10, 0, 0), 415, at(time.January, 14, 0, 0), 301),
		},
		WorkedSources: []*findingsv1.WeekSource{sentInWeek("news.ycombinator.com", 412, true)},
		StoppedEvents: []*trackinghealthv1.StoppedEvent{stoppedEvent("checkout_started", 320, at(time.March, 12, 17, 42))},
		Goals:         []*findingsv1.WeekGoal{weekGoal("Sign up", 61, 24.2, false), weekGoal("Book a call", 4, 5, true)},
		Changes: []*findingsv1.WeekChange{
			change("$referrerDomain", "instagram.com", 35, 120.3),
			change("$country", "IN", 310, 140),
		},
	}.Build()
}

func fewerWeek() *findingsv1.WeekSummary {
	return findingsv1.WeekSummary_builder{
		TimeRange: weekOf(time.April, 13),
		Visitors: findingsv1.WeekVisitors_builder{
			VisitorCount: proto.Int64(540), UsualVisitorCount: proto.Float64(860), Usual: proto.Bool(false),
			DailyVisitorCounts: []int64{92, 88, 84, 80, 75, 62, 71}, UsualDailyVisitorCount: proto.Float64(130),
		}.Build(),
		Goals: []*findingsv1.WeekGoal{weekGoal("Sign up", 9, 26, false), weekGoal("Book a call", 4, 5, true)},
		Changes: []*findingsv1.WeekChange{
			change("$referrerDomain", "google.com", 120, 410, "instagram.com", "linkedin.com"),
			change("$pathname", "/pricing", 38, 126),
		},
	}.Build()
}

// sourceNote has its domain for an id.
func sourceNote(domain string, visitors int64, start, end *timestamppb.Timestamp, goals ...*annotationsv1.GoalOutcome) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{Id: &domain, StartTime: start, EndTime: end, TrafficSource: annotationsv1.TrafficSource_builder{
		ReferrerDomain: &domain, VisitorCount: &visitors,
		Outcome: annotationsv1.TrafficSourceOutcome_builder{VisitorCount: &visitors, Goals: goals}.Build(),
	}.Build()}.Build()
}

func sentInWeek(domain string, visitors int64, stoodOut bool) *findingsv1.WeekSource {
	return findingsv1.WeekSource_builder{AnnotationId: &domain, VisitorCount: &visitors, StoodOut: &stoodOut}.Build()
}

// nextSteps is a source of a project with no goals.
func nextSteps(took, pending int64, usual float64) *annotationsv1.Annotation {
	n := sourceNote("news.example", 412, at(time.March, 10, 14, 0), at(time.March, 11, 0, 0))
	o := n.GetTrafficSource().GetOutcome()
	o.SetNextStepVisitorCount(took)
	o.SetPendingVisitorCount(pending)
	o.SetUsualNextStepVisitorsInSpan(usual)
	return n
}

// goalOutcome is how a source's visitors did on a goal. A usual number below 0 is one pug doesn't know.
func goalOutcome(name string, reached, pending int64, usual float64) *annotationsv1.GoalOutcome {
	b := annotationsv1.GoalOutcome_builder{DisplayName: &name, VisitorCount: &reached, PendingVisitorCount: &pending}
	if usual >= 0 {
		b.UsualVisitorsInSpan = &usual
	}
	return b.Build()
}

func pageNote(path string, visitors int64, firstView *timestamppb.Timestamp) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{StartTime: firstView, PageLaunch: annotationsv1.PageLaunch_builder{
		Path: &path, VisitorCount: &visitors, FirstViewTime: firstView,
	}.Build()}.Build()
}

// contentNote is a note about new content, whose name can be "".
func contentNote(name, id string, visitors int64, peakDay *timestamppb.Timestamp, goals ...*annotationsv1.GoalOutcome) *annotationsv1.Annotation {
	b := annotationsv1.ContentLaunch_builder{ContentId: &id, PeakDayVisitorCount: &visitors, PeakDayStartTime: peakDay, Goals: goals}
	if name != "" {
		b.DisplayName = &name
	}
	return annotationsv1.Annotation_builder{StartTime: peakDay, ContentLaunch: b.Build()}.Build()
}

func bestDayNote(day *timestamppb.Timestamp, visitors int64, before *timestamppb.Timestamp, visitorsBefore int64) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{StartTime: day, BestDay: annotationsv1.BestDay_builder{
		PeakDayStartTime: day, PeakDayVisitorCount: &visitors,
		PreviousBestDayStartTime: before, PreviousBestDayVisitorCount: &visitorsBefore,
	}.Build()}.Build()
}

func firstAINote(visitors int64) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{
		StartTime: at(time.March, 13, 9, 0), FirstAiVisit: annotationsv1.FirstAiVisit_builder{VisitorCount: &visitors}.Build(),
	}.Build()
}

func fallNote(start *timestamppb.Timestamp, first, second int64) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{StartTime: start, TrafficGap: annotationsv1.TrafficGap_builder{
		UsualDailyVisitorCount: proto.Int64(170), FirstDayVisitorCount: &first, SecondDayVisitorCount: &second,
	}.Build()}.Build()
}

func incidentNote(text string, start *timestamppb.Timestamp) *annotationsv1.Annotation {
	return annotationsv1.Annotation_builder{StartTime: start, Text: &text}.Build()
}

func stoppedEvent(kind string, visitors int64, last *timestamppb.Timestamp) *trackinghealthv1.StoppedEvent {
	return trackinghealthv1.StoppedEvent_builder{EventKind: &kind, VisitorCount: &visitors, LastEventTime: last}.Build()
}

func weekGoal(name string, reached int64, usual float64, isUsual bool) *findingsv1.WeekGoal {
	return findingsv1.WeekGoal_builder{DisplayName: &name, VisitorCount: &reached, UsualVisitorCount: &usual, Usual: &isUsual}.Build()
}

func change(property, value string, visitors int64, usual float64, steady ...string) *findingsv1.WeekChange {
	return findingsv1.WeekChange_builder{
		Property: &property, Value: &value, VisitorCount: &visitors, UsualVisitorCount: &usual, SteadyValues: steady,
	}.Build()
}

func newWeek(w *findingsv1.WeekSummary) coreemail.WeekSummary {
	return coreemail.NewWeekSummary("Acme Web", w, kolkata, weekChartURL, weekUnsubscribeURL)
}

func TestNewWeekSummary(t *testing.T) {
	for _, tc := range []struct {
		name string
		week *findingsv1.WeekSummary
		want coreemail.WeekSummary
	}{
		{"a week that went well", goodWeek(), coreemail.WeekSummary{
			Subject:  "Acme Web had 1,240 visitors last week, more than usual",
			Preview:  "news.ycombinator.com sent 412. checkout_started has stopped.",
			Headline: "Acme Web had 1,240 visitors last week, more than usual",
			Lead:     "Monday, Mar 9 to Sunday, Mar 15. Usually about 830.",
			Days:     []int64{118, 415, 342, 148, 121, 98, 104}, UsualDay: 125,
			Parts: []templates.WeekPart{
				{Title: "What worked", Rows: []templates.WeekRow{
					{Name: "news.ycombinator.com", Number: "412 visitors", About: "Tuesday and Wednesday. Sign up: 34 of them, on top of the usual 7.", FromVisitors: true},
					{Name: "/blog/faster-builds", Number: "371 visitors", About: "A new page, first seen on Tuesday.", FromVisitors: true},
					{Name: "Best day yet: Tuesday", Number: "415 visitors", About: "The best before was 301, on Jan 14."},
				}},
				{Title: "What went wrong", Rows: []templates.WeekRow{
					{Name: "checkout_started has stopped", About: "Last seen on Thursday. 320 visitors sent it in the 4 weeks before.", FromVisitors: true},
				}},
				{Title: "Your goals", Counts: true, Rows: []templates.WeekRow{
					{Name: "Sign up", Number: "61", Usual: "24"},
					{Name: "Book a call", Number: "4", Usual: "5"},
				}},
				{Title: "What else moved", Counts: true, Rows: []templates.WeekRow{
					{Name: "instagram.com", Number: "35", Usual: "120", FromVisitors: true},
					{Name: "India", Number: "310", Usual: "140"},
				}},
			},
			Footer:   "You get an email on a Monday when something stood out on Acme Web the week before.",
			ChartURL: weekChartURL, UnsubscribeURL: weekUnsubscribeURL,
		}},
		{"a week with fewer visitors", fewerWeek(), coreemail.WeekSummary{
			Subject:  "Acme Web had 540 visitors last week, fewer than usual",
			Preview:  "google.com sent 120, usually about 410.",
			Headline: "Acme Web had 540 visitors last week, fewer than usual",
			Lead:     "Monday, Apr 13 to Sunday, Apr 19. Usually about 860.",
			Days:     []int64{92, 88, 84, 80, 75, 62, 71}, UsualDay: 130,
			Parts: []templates.WeekPart{
				{Title: "What moved most", Counts: true, Rows: []templates.WeekRow{
					{Name: "google.com", Number: "120", Usual: "410", FromVisitors: true},
					{Name: "/pricing", Number: "38", Usual: "126", FromVisitors: true},
				}, Steady: []string{"instagram.com", "linkedin.com"}},
				{Title: "Your goals", Counts: true, Rows: []templates.WeekRow{
					{Name: "Sign up", Number: "9", Usual: "26"},
					{Name: "Book a call", Number: "4", Usual: "5"},
				}},
			},
			Footer:   "You get an email on a Monday when something stood out on Acme Web the week before.",
			ChartURL: weekChartURL, UnsubscribeURL: weekUnsubscribeURL,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, newWeek(tc.week)); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

func TestWeekHeadline(t *testing.T) {
	const dates = "Monday, Mar 9 to Sunday, Mar 15."
	for _, tc := range []struct {
		visitors       *findingsv1.WeekVisitors
		headline, lead string
	}{
		{weekVisitors(1240, 1190, proto.Bool(true)), "Acme Web had 1,240 visitors last week, as usual", dates + " Usually about 1,190."},
		{weekVisitors(31, 28, nil), "Acme Web had 31 visitors last week", dates + " Usually about 28."},
		{weekVisitors(1, 0.2, nil), "Acme Web had 1 visitor last week", dates + " Usually none."},
		{weekVisitors(60, -1, nil), "Acme Web had 60 visitors last week", dates},
		{weekVisitors(0, 830, proto.Bool(false)), "Acme Web had no visitors last week", dates + " Usually about 830."},
		{withRobots(weekVisitors(1600, 700, nil), 900), "Acme Web had 1,600 visitors last week",
			dates + " Usually about 700. About 900 of last week's visitors look automated, which leaves about 700."},
		{withRobots(weekVisitors(960, -1, nil), 900), "Acme Web had 960 visitors last week",
			dates + " About 900 of last week's visitors look automated, which leaves about 60."},
		{fewerWithout(withRobots(weekVisitors(1600, 1700, nil), 900)), "Acme Web had 1,600 visitors last week",
			dates + " Usually about 1,700. About 900 of last week's visitors look automated, which leaves about 700, fewer than usual."},
		{fewerWithout(withRobots(weekVisitors(900, 700, nil), 900)), "Acme Web had 900 visitors last week",
			dates + " Usually about 700. All of last week's visitors look automated, so fewer people came than usual."},
		{withRobots(weekVisitors(900, -1, nil), 900), "Acme Web had 900 visitors last week",
			dates + " All of last week's visitors look automated."},
		{nil, "Last week on Acme Web", dates},
	} {
		got := newWeek(findingsv1.WeekSummary_builder{TimeRange: weekOf(time.March, 9), Visitors: tc.visitors}.Build())
		if got.Headline != tc.headline || got.Lead != tc.lead {
			t.Errorf("%q, %q; want %q, %q", got.Headline, got.Lead, tc.headline, tc.lead)
		}
	}
}

// weekVisitors has no usual number for one below 0.
func weekVisitors(n int64, usual float64, isUsual *bool) *findingsv1.WeekVisitors {
	b := findingsv1.WeekVisitors_builder{VisitorCount: &n, Usual: isUsual}
	if usual >= 0 {
		b.UsualVisitorCount = &usual
	}
	return b.Build()
}

func withRobots(v *findingsv1.WeekVisitors, n int64) *findingsv1.WeekVisitors {
	v.SetAutomatedVisitorCount(n)
	return v
}

func fewerWithout(v *findingsv1.WeekVisitors) *findingsv1.WeekVisitors {
	v.SetFewerWithoutAutomated(true)
	return v
}

// usualWeek has as many visitors as usual, so its subject is about something else. Unless b says what its sources sent
// in the week, it holds all of their surges.
func usualWeek(b findingsv1.WeekSummary_builder) *findingsv1.WeekSummary {
	b.TimeRange = weekOf(time.March, 9)
	b.Visitors = weekVisitors(540, 550, proto.Bool(true))
	if b.WorkedSources == nil {
		for _, n := range b.Worked {
			if n.HasTrafficSource() {
				b.WorkedSources = append(b.WorkedSources, sentInWeek(n.GetId(), n.GetTrafficSource().GetVisitorCount(), true))
			}
		}
	}
	return b.Build()
}

func TestWeekSubject(t *testing.T) {
	var (
		source  = sourceNote("news.example", 412, at(time.March, 10, 14, 0), at(time.March, 11, 0, 0))
		sunday  = sourceNote("search.example", 340, at(time.March, 8, 20, 0), at(time.March, 9, 6, 0))
		page    = pageNote("/launch", 371, at(time.March, 10, 13, 30))
		content = contentNote("Harbour Lights", "harbour-lights", 1240, at(time.March, 10, 0, 0))
		best    = bestDayNote(at(time.March, 10, 0, 0), 415, at(time.January, 14, 0, 0), 301)
		fall    = fallNote(at(time.March, 12, 14, 30), 0, 3)
		oldFall = fallNote(at(time.March, 5, 14, 30), 0, 3)
		event   = stoppedEvent("checkout_started", 320, at(time.March, 12, 17, 42))
		goal    = weekGoal("Sign up", 34, 61, false)
		moved   = change("$referrerDomain", "google.com", 120, 410)
		bestCut = proto.CloneOf(best)
		newGoal = proto.CloneOf(goal)
	)
	bestCut.GetBestDay().SetHistoryCut(true)
	newGoal.ClearUsual()
	newGoal.ClearUsualVisitorCount()
	const visitors = "Acme Web had 540 visitors last week, as usual."
	for _, tc := range []struct {
		name             string
		week             findingsv1.WeekSummary_builder
		subject, preview string
	}{
		{"a fall before all else", findingsv1.WeekSummary_builder{
			WentWrong: []*annotationsv1.Annotation{fall}, StoppedEvents: []*trackinghealthv1.StoppedEvent{event}, Worked: []*annotationsv1.Annotation{source},
		}, "Visitors to Acme Web fell far below usual last week", "news.example sent 412. checkout_started has stopped."},
		// The week before told of a fall whose second day ended in it.
		{"a fall that isn't news", findingsv1.WeekSummary_builder{
			WentWrong: []*annotationsv1.Annotation{oldFall}, Worked: []*annotationsv1.Annotation{source},
		}, "news.example sent 412 visitors to Acme Web", visitors},
		{"a fall whose second day ends as the week began", findingsv1.WeekSummary_builder{
			WentWrong: []*annotationsv1.Annotation{fallNote(at(time.March, 7, 0, 0), 0, 3)}, Worked: []*annotationsv1.Annotation{source},
		}, "news.example sent 412 visitors to Acme Web", visitors},
		{"a fall whose second day ends as the week does", findingsv1.WeekSummary_builder{
			WentWrong: []*annotationsv1.Annotation{fallNote(at(time.March, 14, 0, 0), 0, 3)}, Worked: []*annotationsv1.Annotation{source},
		}, "Visitors to Acme Web fell far below usual last week", "news.example sent 412."},
		{"a fall whose second day ends in the week after", findingsv1.WeekSummary_builder{
			WentWrong: []*annotationsv1.Annotation{fallNote(at(time.March, 14, 14, 30), 0, 3)}, Worked: []*annotationsv1.Annotation{source},
		}, "news.example sent 412 visitors to Acme Web", visitors},
		{"an event that stopped", findingsv1.WeekSummary_builder{
			StoppedEvents: []*trackinghealthv1.StoppedEvent{event}, Worked: []*annotationsv1.Annotation{source}, Goals: []*findingsv1.WeekGoal{goal},
		}, "checkout_started has stopped on Acme Web", "news.example sent 412."},
		// Anyone can send one for four weeks and stop, so the subject names only what can't be an address or a sentence.
		{"an event whose name can be an address", findingsv1.WeekSummary_builder{
			StoppedEvents: []*trackinghealthv1.StoppedEvent{stoppedEvent("login.example.com", 320, at(time.March, 12, 17, 42))}, Goals: []*findingsv1.WeekGoal{goal},
		}, "An event has stopped on Acme Web", "Sign up: 34, usually about 61."},
		{"an event with a long name", findingsv1.WeekSummary_builder{
			WentWrong:     []*annotationsv1.Annotation{fall},
			StoppedEvents: []*trackinghealthv1.StoppedEvent{stoppedEvent(strings.Repeat("a", 33), 320, at(time.March, 12, 17, 42))},
		}, "Visitors to Acme Web fell far below usual last week", "An event has stopped."},
		{"an event with the longest name", findingsv1.WeekSummary_builder{
			WentWrong:     []*annotationsv1.Annotation{fall},
			StoppedEvents: []*trackinghealthv1.StoppedEvent{stoppedEvent(strings.Repeat("a", 30)+"-9", 320, at(time.March, 12, 17, 42))},
		}, "Visitors to Acme Web fell far below usual last week", strings.Repeat("a", 30) + "-9 has stopped."},
		{"a source", findingsv1.WeekSummary_builder{
			Worked: []*annotationsv1.Annotation{source, page}, Goals: []*findingsv1.WeekGoal{goal},
		}, "news.example sent 412 visitors to Acme Web", "A new page drew 371."},
		{"a source, by what it sent in the week", findingsv1.WeekSummary_builder{
			Worked: []*annotationsv1.Annotation{sunday}, WorkedSources: []*findingsv1.WeekSource{sentInWeek("search.example", 140, true)},
		}, "search.example sent 140 visitors to Acme Web", visitors},
		{"the same beside a fall", findingsv1.WeekSummary_builder{
			Worked: []*annotationsv1.Annotation{sunday}, WorkedSources: []*findingsv1.WeekSource{sentInWeek("search.example", 140, true)},
			WentWrong: []*annotationsv1.Annotation{fall},
		}, "Visitors to Acme Web fell far below usual last week", "search.example sent 140."},
		{"a source that didn't stand out is never a subject", findingsv1.WeekSummary_builder{
			Worked: []*annotationsv1.Annotation{sunday}, WorkedSources: []*findingsv1.WeekSource{sentInWeek("search.example", 4, false)},
			Goals: []*findingsv1.WeekGoal{goal},
		}, "Sign up on Acme Web: 34 people last week, fewer than usual", visitors},
		{"a new page", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{page, best}},
			"A new page drew 371 visitors on Acme Web", "Best day yet: Tuesday."},
		// Anyone with an app's public key can choose its name.
		{"new content, which an inbox doesn't name", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{content, best}},
			"New content drew 1,240 visitors on Acme Web", "Best day yet: Tuesday."},
		{"a page before new content", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{page, content}},
			"A new page drew 371 visitors on Acme Web", "New content drew 1,240."},
		{"two pieces of new content", findingsv1.WeekSummary_builder{
			Worked: []*annotationsv1.Annotation{content, contentNote("Salt Road", "salt-road", 1100, at(time.March, 11, 0, 0))},
		}, "New content drew 1,240 visitors on Acme Web", "Other new content drew 1,100."},
		{"a best day", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{best, firstAINote(18)}},
			"Tuesday was the best day yet for Acme Web", "First visitors from AI assistants."},
		{"a best day in over a year", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{bestCut}},
			"Tuesday was the best day in over a year for Acme Web", visitors},
		{"visitors from assistants", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{firstAINote(18)}, Goals: []*findingsv1.WeekGoal{goal}},
			"Acme Web had its first visitors from AI assistants", "Sign up: 34, usually about 61."},
		{"one visitor from an assistant", findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{firstAINote(1)}},
			"Acme Web had its first visitor from an AI assistant", visitors},
		{"a goal, and what moved is never a subject", findingsv1.WeekSummary_builder{
			Goals: []*findingsv1.WeekGoal{weekGoal("Book a call", 4, 5, true), goal}, Changes: []*findingsv1.WeekChange{moved},
		}, "Sign up on Acme Web: 34 people last week, fewer than usual", "google.com sent 120, usually about 410."},
		{"a goal nobody reached", findingsv1.WeekSummary_builder{Goals: []*findingsv1.WeekGoal{weekGoal("Sign up", 0, 61, false), weekGoal("Book a call", 1, 0.2, false)}},
			"Sign up on Acme Web: nobody last week, fewer than usual", "Book a call: 1, usually none."},
		{"a goal with no usual number is never a subject", findingsv1.WeekSummary_builder{Goals: []*findingsv1.WeekGoal{newGoal}, Changes: []*findingsv1.WeekChange{moved}},
			"Acme Web had 540 visitors last week, as usual", "google.com sent 120, usually about 410."},
		{"an incident is never a subject", findingsv1.WeekSummary_builder{
			WentWrong: []*annotationsv1.Annotation{incidentNote("Checkout broke", at(time.March, 11, 14, 10))}, Worked: []*annotationsv1.Annotation{page},
		}, "A new page drew 371 visitors on Acme Web", visitors},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newWeek(usualWeek(tc.week))
			if got.Subject != tc.subject || got.Preview != tc.preview {
				t.Errorf("%q, %q; want %q, %q", got.Subject, got.Preview, tc.subject, tc.preview)
			}
		})
	}
	t.Run("nothing but the visitors", func(t *testing.T) {
		got := newWeek(findingsv1.WeekSummary_builder{TimeRange: weekOf(time.March, 9), Visitors: weekVisitors(540, 860, proto.Bool(false))}.Build())
		if want := "Monday, Mar 9 to Sunday, Mar 15. Usually about 860."; got.Subject != got.Headline || got.Preview != want {
			t.Errorf("%q, %q; want the headline and %q", got.Subject, got.Preview, want)
		}
	})
}

// Wherever an inbox shows how many visitors came, it says how many of them look automated.
func TestWeekInboxWithRobots(t *testing.T) {
	const dates = "Monday, Mar 9 to Sunday, Mar 15. Usually about 210."
	source := sourceNote("news.example", 412, at(time.March, 10, 14, 0), at(time.March, 11, 0, 0))
	page := pageNote("/launch", 371, at(time.March, 10, 13, 30))
	fall := fallNote(at(time.March, 11, 0, 0), 0, 0)
	hidden, lifted := fewerWithout(withRobots(weekVisitors(333, 210, nil), 270)), withRobots(weekVisitors(480, 210, nil), 270)
	for _, tc := range []struct {
		name             string
		visitors         *findingsv1.WeekVisitors
		worked, wrong    []*annotationsv1.Annotation
		subject, preview string
	}{
		{"fewer people than usual", hidden, nil, nil,
			"Acme Web had 333 visitors last week", "About 270 of them look automated, which leaves about 63, fewer than usual. " + dates},
		{"nobody else", fewerWithout(withRobots(weekVisitors(270, 210, nil), 270)), nil, nil,
			"Acme Web had 270 visitors last week", "All of them look automated, so fewer people came than usual. " + dates},
		{"a good week", withRobots(weekVisitors(690, 210, proto.Bool(false)), 270), []*annotationsv1.Annotation{source}, nil,
			"Acme Web had 690 visitors last week, more than usual", "About 270 of them look automated, which leaves about 420. news.example sent 412."},
		{"fewer people than usual, and more to tell", hidden, []*annotationsv1.Annotation{source}, nil, "Acme Web had 333 visitors last week",
			"About 270 of them look automated, which leaves about 63, fewer than usual. news.example sent 412."},
		{"a fall that pug noted", hidden, nil, []*annotationsv1.Annotation{fall}, "Visitors to Acme Web fell far below usual last week",
			"Acme Web had 333 visitors last week. About 270 of them look automated, which leaves about 63, fewer than usual."},
		{"a fall that pug noted, and more to tell", hidden, []*annotationsv1.Annotation{source}, []*annotationsv1.Annotation{fall},
			"Visitors to Acme Web fell far below usual last week", "news.example sent 412."},
		{"another subject", lifted, []*annotationsv1.Annotation{source}, nil, "news.example sent 412 visitors to Acme Web",
			"Acme Web had 480 visitors last week. About 270 of them look automated, which leaves about 210."},
		{"another subject, and more to tell", lifted, []*annotationsv1.Annotation{source, page}, nil,
			"news.example sent 412 visitors to Acme Web", "A new page drew 371."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newWeek(findingsv1.WeekSummary_builder{
				TimeRange: weekOf(time.March, 9), Visitors: tc.visitors, Worked: tc.worked, WentWrong: tc.wrong,
				WorkedSources: []*findingsv1.WeekSource{sentInWeek("news.example", 412, true)},
			}.Build())
			if got.Subject != tc.subject || got.Preview != tc.preview {
				t.Errorf("%q, %q; want %q, %q", got.Subject, got.Preview, tc.subject, tc.preview)
			}
		})
	}
}

func TestWeekPreviewOfWhatMoved(t *testing.T) {
	for _, tc := range []struct {
		change *findingsv1.WeekChange
		want   string
	}{
		{change("$referrerDomain", "google.com", 0, 410), "google.com sent none, usually about 410."},
		{change("$pathname", "/pricing", 38, 126), "One page drew 38, usually about 126."},
		{change("$country", "IN", 310, 0.4), "India: 310, usually none."},
		{change("$referrerDomain", "IN", 310, 140), "IN sent 310, usually about 140."},
		{change("$referrerDomain", "a\r\nb.example", 38, 126), "ab.example sent 38, usually about 126."},
		// Not a country's code, so someone sent it.
		{change("$country", "Atlantis", 310, 140), "One country: 310, usually about 140."},
	} {
		if got := newWeek(usualWeek(findingsv1.WeekSummary_builder{Changes: []*findingsv1.WeekChange{tc.change}})); got.Preview != tc.want {
			t.Errorf("Preview = %q, want %q", got.Preview, tc.want)
		}
	}
}

func TestWeekRows(t *testing.T) {
	tuesday, wednesday, saturday := at(time.March, 10, 14, 0), at(time.March, 11, 0, 0), at(time.March, 14, 0, 0)
	sent := func(about string) templates.WeekRow {
		return templates.WeekRow{Name: "news.example", Number: "412 visitors", About: about, FromVisitors: true}
	}
	source := func(start, end *timestamppb.Timestamp, goals ...*annotationsv1.GoalOutcome) *annotationsv1.Annotation {
		return sourceNote("news.example", 412, start, end, goals...)
	}
	newContent := func(name, about string) templates.WeekRow {
		return templates.WeekRow{Name: name, Number: "1,240 visitors", About: about, FromVisitors: true}
	}
	uncounted := annotationsv1.GoalOutcome_builder{DisplayName: proto.String("Sign up")}.Build()
	noRobots := bestDayNote(at(time.March, 10, 0, 0), 415, at(time.January, 14, 0, 0), 301)
	noRobots.GetBestDay().SetBurstsLeftOut(true)
	for _, tc := range []struct {
		name string
		note *annotationsv1.Annotation
		want templates.WeekRow
	}{
		{"a source, for a day", source(tuesday, wednesday), sent("Tuesday.")},
		{"for four", source(tuesday, saturday), sent("Tuesday to Friday.")},
		{"into the next week, with nobody new in it", source(at(time.March, 15, 9, 0), at(time.March, 16, 6, 0)), sent("Mar 15 and Mar 16.")},
		{"with a goal that usually nobody reaches", source(tuesday, wednesday, goalOutcome("Sign up", 34, 0, 0.3)),
			sent("Tuesday. Sign up: 34 of them, usually none.")},
		{"with a goal they can still reach", source(tuesday, wednesday, goalOutcome("Sign up", 34, 5, -1)),
			sent("Tuesday. Sign up: 34 of them so far.")},
		{"with a goal nobody reached", source(tuesday, wednesday, uncounted, goalOutcome("Sign up", 0, 0, 7)),
			sent("Tuesday. Sign up: none of them.")},
		{"with one of two goals reached", source(tuesday, wednesday, goalOutcome("Book a call", 0, 0, 7), goalOutcome("Sign up", 2, 0, 1)),
			sent("Tuesday. Sign up: 2 of them, on top of the usual 1.")},
		{"with a goal pug couldn't count", source(tuesday, wednesday, uncounted), sent("Tuesday.")},
		{"with next steps", nextSteps(34, 0, 2.4), sent("Tuesday. 34 of them took a next step, on top of the usual 2.")},
		{"with next steps they can still take", nextSteps(34, 5, 0), sent("Tuesday. 34 of them have taken a next step so far, usually none.")},
		{"with one so far", nextSteps(1, 5, 0), sent("Tuesday. 1 of them has taken a next step so far, usually none.")},
		{"with no next steps", nextSteps(0, 0, 2.4), sent("Tuesday. None of them took a next step.")},
		{"where nobody takes one", nextSteps(0, 0, 0.3), sent("Tuesday.")},

		{"a page from before the week", pageNote("/launch", 1, at(time.March, 6, 9, 0)),
			templates.WeekRow{Name: "/launch", Number: "1 visitor", About: "A new page, first seen on Mar 6.", FromVisitors: true}},
		{"new content", contentNote("Harbour Lights", "harbour-lights", 1240, at(time.March, 10, 0, 0)),
			newContent("Harbour Lights", "New content in the app, on its busiest day, Tuesday.")},
		{"new content with no name", contentNote("", "10452", 1240, at(time.March, 10, 0, 0)),
			newContent("10452", "New content in the app, on its busiest day, Tuesday.")},
		{"with an id that nobody can read either", contentNote("", "7f9c24e5-2f31-4b07-9d3e-5a1c8b6f0e42", 1240, at(time.March, 10, 0, 0)),
			newContent("New content", "In the app, on its busiest day, Tuesday.")},
		{"with two goals reached, and one that pug saw nobody reach",
			contentNote("Harbour Lights", "harbour-lights", 1240, at(time.March, 10, 0, 0), uncounted, goalOutcome("Book a call", 3, 0, -1), goalOutcome("Pay", 9, 0, -1)),
			newContent("Harbour Lights", "New content in the app, on its busiest day, Tuesday. Book a call: 3 of them.")},
		{"with a goal they can still reach", contentNote("Harbour Lights", "harbour-lights", 1240, at(time.March, 10, 0, 0), goalOutcome("Pay", 9, 5, -1)),
			newContent("Harbour Lights", "New content in the app, on its busiest day, Tuesday. Pay: 9 of them so far.")},
		{"with a goal that pug saw nobody reach", contentNote("Harbour Lights", "harbour-lights", 1240, at(time.March, 10, 0, 0), uncounted),
			newContent("Harbour Lights", "New content in the app, on its busiest day, Tuesday.")},

		{"a best day after one last year", annotationsv1.Annotation_builder{BestDay: annotationsv1.BestDay_builder{
			PeakDayStartTime: at(time.March, 10, 0, 0), PeakDayVisitorCount: proto.Int64(1415), HistoryCut: proto.Bool(true),
			PreviousBestDayStartTime:    timestamppb.New(time.Date(2025, time.December, 20, 0, 0, 0, 0, kolkata)),
			PreviousBestDayVisitorCount: proto.Int64(1301),
		}.Build()}.Build(), templates.WeekRow{
			Name: "Best day in over a year: Tuesday", Number: "1,415 visitors", About: "The best before was 1,301, on Dec 20, 2025.",
		}},
		// The chart above it shows them.
		{"a best day beside automated visitors", noRobots, templates.WeekRow{
			Name: "Best day yet: Tuesday", Number: "415 visitors", About: "The best before was 301, on Jan 14. Visitors who look automated aren't counted.",
		}},
		{"visitors from assistants", firstAINote(18),
			templates.WeekRow{Name: "First visitors from AI assistants", Number: "18 visitors", About: "First seen on Friday."}},

		{"a fall", fallNote(at(time.March, 12, 14, 30), 0, 3), templates.WeekRow{
			Name: "Visitors fell far below usual", About: "None in the 24 hours from Thursday, 2:30 PM, and 3 in the next. Usually about 170 a day.",
		}},
		{"a fall from before the week", fallNote(at(time.March, 6, 14, 30), 12, 0), templates.WeekRow{
			Name: "Visitors fell far below usual", About: "12 in the 24 hours from Mar 6, 2:30 PM, and none in the next. Usually about 170 a day.",
		}},
		{"an incident", incidentNote("Checkout broke\r\n\nThe provider was down.\nMore about it", at(time.March, 11, 14, 10)),
			templates.WeekRow{Name: "Checkout broke", About: "Wednesday, 2:10 PM. The provider was down."}},
		{"an incident in one line", incidentNote("Checkout broke", at(time.March, 6, 14, 10)),
			templates.WeekRow{Name: "Checkout broke", About: "Mar 6, 2:10 PM."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := findingsv1.WeekSummary_builder{Worked: []*annotationsv1.Annotation{tc.note}}
			if tc.note.HasTrafficGap() || tc.note.HasText() {
				b.Worked, b.WentWrong = nil, b.Worked
			}
			got := newWeek(usualWeek(b))
			if len(got.Parts) != 1 {
				t.Fatalf("%d parts, want 1", len(got.Parts))
			}
			if diff := cmp.Diff([]templates.WeekRow{tc.want}, got.Parts[0].Rows); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

// A surge that the week holds a part of says what it sent in the week, and how much that was of it. What its visitors did is
// counted among all of them.
func TestWeekRowOfASurgeOverItsEdge(t *testing.T) {
	surge := func(goals ...*annotationsv1.GoalOutcome) *annotationsv1.Annotation {
		return sourceNote("news.example", 1412, at(time.March, 6, 9, 0), at(time.March, 12, 23, 30), goals...)
	}
	steps := surge()
	steps.GetTrafficSource().GetOutcome().SetNextStepVisitorCount(34)
	steps.GetTrafficSource().GetOutcome().SetUsualNextStepVisitorsInSpan(2.4)
	for _, tc := range []struct {
		name string
		note *annotationsv1.Annotation
		did  string
	}{
		{"with a goal", surge(goalOutcome("Sign up", 34, 0, 7)), " Sign up: 34 of the 1,412, on top of the usual 7."},
		{"with a goal nobody reached", surge(goalOutcome("Sign up", 0, 0, 7)), " Sign up: none of the 1,412."},
		{"with next steps", steps, " 34 of the 1,412 took a next step, on top of the usual 2."},
		{"with neither", surge(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := newWeek(usualWeek(findingsv1.WeekSummary_builder{
				Worked: []*annotationsv1.Annotation{tc.note}, WorkedSources: []*findingsv1.WeekSource{sentInWeek("news.example", 340, true)},
			}))
			want := []templates.WeekRow{{
				Name: "news.example", Number: "340 visitors", FromVisitors: true, About: "Mar 6 to Mar 12. 1,412 in all." + tc.did,
			}}
			if diff := cmp.Diff(want, got.Parts[0].Rows); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

// A week stored before pug counted what each source sent in it doesn't have that number, and an email about it doesn't make
// one up.
func TestWeekRowOfASourceNotCountedInTheWeek(t *testing.T) {
	note := sourceNote("news.example", 412, at(time.March, 10, 14, 0), at(time.March, 11, 0, 0), goalOutcome("Sign up", 34, 0, 7))
	got := newWeek(findingsv1.WeekSummary_builder{TimeRange: weekOf(time.March, 9), Worked: []*annotationsv1.Annotation{note}}.Build())
	want := []templates.WeekRow{{
		Name: "news.example", FromVisitors: true, About: "Tuesday. 412 in all. Sign up: 34 of the 412, on top of the usual 7.",
	}}
	if diff := cmp.Diff(want, got.Parts[0].Rows); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

// Pug's notes start a day at the half hour that holds its midnight, which in Kathmandu is 15 minutes early.
func TestWeekDaysInKathmandu(t *testing.T) {
	kathmandu := time.FixedZone("+0545", 5*60*60+45*60)
	day := func(d int) *timestamppb.Timestamp {
		return timestamppb.New(time.Date(2026, time.March, d, 0, 0, 0, 0, kathmandu).Truncate(30 * time.Minute))
	}
	monday := time.Date(2026, time.March, 9, 0, 0, 0, 0, kathmandu)
	got := coreemail.NewWeekSummary("Acme Web", findingsv1.WeekSummary_builder{
		TimeRange: commonv1.TimeRange_builder{From: timestamppb.New(monday), To: timestamppb.New(monday.AddDate(0, 0, 7))}.Build(),
		Worked: []*annotationsv1.Annotation{
			sourceNote("news.example", 412, day(9), day(11)), contentNote("", "10452", 1240, day(10)), bestDayNote(day(9), 415, day(2), 301),
		},
		WorkedSources: []*findingsv1.WeekSource{sentInWeek("news.example", 412, true)},
	}.Build(), kathmandu, weekChartURL, weekUnsubscribeURL)
	want := []templates.WeekRow{
		{Name: "news.example", Number: "412 visitors", About: "Monday and Tuesday.", FromVisitors: true},
		{Name: "10452", Number: "1,240 visitors", About: "New content in the app, on its busiest day, Tuesday.", FromVisitors: true},
		{Name: "Best day yet: Monday", Number: "415 visitors", About: "The best before was 301, on Mar 2."},
	}
	if diff := cmp.Diff(want, got.Parts[0].Rows); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
}

func TestWeekParts(t *testing.T) {
	source := func(domain string) *annotationsv1.Annotation {
		return sourceNote(domain, 40, at(time.March, 10, 14, 0), at(time.March, 11, 0, 0))
	}
	uncounted := findingsv1.WeekGoal_builder{DisplayName: proto.String("Pay")}.Build()
	uncompared := findingsv1.WeekGoal_builder{DisplayName: proto.String("Sign up"), VisitorCount: proto.Int64(3)}.Build()
	got := newWeek(usualWeek(findingsv1.WeekSummary_builder{
		Worked:        []*annotationsv1.Annotation{source("a.example"), source("b.example"), source("c.example"), source("d.example")},
		WentWrong:     []*annotationsv1.Annotation{fallNote(at(time.March, 12, 14, 30), 0, 3), incidentNote("Checkout broke", at(time.March, 11, 14, 10))},
		StoppedEvents: []*trackinghealthv1.StoppedEvent{stoppedEvent("checkout_started", 320, at(time.March, 5, 17, 42))},
		Goals:         []*findingsv1.WeekGoal{uncounted, uncompared},
	}))
	type part struct {
		title string
		names []string
	}
	var parts []part
	for _, p := range got.Parts {
		var names []string
		for _, r := range p.Rows {
			names = append(names, r.Name)
		}
		parts = append(parts, part{p.Title, names})
	}
	want := []part{
		{"What worked", []string{"a.example", "b.example", "c.example"}},
		{"What went wrong", []string{"Visitors fell far below usual", "checkout_started has stopped", "Checkout broke"}},
		{"Your goals", []string{"Sign up"}},
	}
	if diff := cmp.Diff(want, parts, cmp.AllowUnexported(part{})); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	if about := got.Parts[1].Rows[1].About; about != "Last seen on Mar 5. 320 visitors sent it in the 4 weeks before." {
		t.Errorf("an event last seen before the week: %q", about)
	}
	if usual := got.Parts[2].Rows[0].Usual; usual != "" {
		t.Errorf("a goal with no usual number has %q", usual)
	}
}

func TestSendWeekSummary(t *testing.T) {
	cap := &captureProvider{}
	if err := newAlertService(t, cap).SendWeekSummary(t.Context(), "to@example.com", newWeek(goodWeek()), "key-1"); err != nil {
		t.Fatalf("SendWeekSummary: %v", err)
	}
	got := cap.got
	if got.To != "to@example.com" || got.From != "alerts@operator.com" || got.ReplyTo != "reply@operator.com" || got.IdempotencyKey != "key-1" {
		t.Errorf("sent to %q from %q, reply to %q, with key %q", got.To, got.From, got.ReplyTo, got.IdempotencyKey)
	}
	if want := "Acme Web had 1,240 visitors last week, more than usual"; got.Subject != want {
		t.Errorf("Subject = %q, want %q", got.Subject, want)
	}
	if got.UnsubscribeURL != weekUnsubscribeURL {
		t.Errorf("UnsubscribeURL = %q, want %q", got.UnsubscribeURL, weekUnsubscribeURL)
	}
	const chart = `<a [^>]*href="https://dashboard\.example/p/p1/overview\?gr=2"[^>]*>`
	for _, want := range []string{
		`<title>Acme Web had 1,240 visitors last week, more than usual</title>`,
		`<span [^>]*>news\.ycombinator\.com sent 412\. checkout_started has stopped\.</span>`, // the preview an inbox shows
		`<h1 [^>]*>Acme Web had 1,240 visitors last week, more than usual</h1>`,
		`<p [^>]*>Monday, Mar 9 to Sunday, Mar 15\. Usually about 830\.</p>`,
		`<td [^>]*>\s*Visitors a day\s*</td>`,
		`>usual</td>`, `>125</td>`, `>Mon</td>`, `>Sun</td>`,
		`<td [^>]*>\s*What worked\s*</td>`,
		`<td [^>]*>\s*` + chart + `news\.ycombinator\.com</a>\s*</td>\s*<td [^>]*>412 visitors</td>`,
		`<td [^>]*>Tuesday and Wednesday\. Sign up: 34 of them, on top of the usual 7\.</td>`,
		`<td [^>]*>Last week</td>\s*<td [^>]*>Usually</td>`,
		`<td [^>]*>\s*Sign up\s*</td>\s*<td [^>]*>61</td>\s*<td [^>]*>24</td>`,
		chart + `Open the chart</a>`,
		`You get an email on a Monday when something stood out on Acme Web the week before\. <a [^>]*href="https://api\.example/alerts/unsubscribe/week-summary\?token=tok"[^>]*>Unsubscribe</a>`,
	} {
		if !regexp.MustCompile(want).MatchString(got.HTMLBody) {
			t.Errorf("HTML body doesn't match %s: %s", want, got.HTMLBody)
		}
	}
	if want := `Acme Web had 1,240 visitors last week, more than usual

Monday, Mar 9 to Sunday, Mar 15. Usually about 830.

Visitors a day, Monday to Sunday: 118, 415, 342, 148, 121, 98, 104. Usually 125.

What worked:

- news.ycombinator.com, 412 visitors. Tuesday and Wednesday. Sign up: 34 of them, on top of the usual 7.
- /blog/faster-builds, 371 visitors. A new page, first seen on Tuesday.
- Best day yet: Tuesday, 415 visitors. The best before was 301, on Jan 14.

What went wrong:

- checkout_started has stopped. Last seen on Thursday. 320 visitors sent it in the 4 weeks before.

Your goals:

- Sign up: 61, usually 24
- Book a call: 4, usually 5

What else moved:

- instagram.com: 35, usually 120
- India: 310, usually 140

Open the chart:

https://dashboard.example/p/p1/overview?gr=2

You get an email on a Monday when something stood out on Acme Web the week before. Unsubscribe:

https://api.example/alerts/unsubscribe/week-summary?token=tok
`; got.TextBody != want {
		t.Errorf("text body (-want +got):\n%s", cmp.Diff(want, got.TextBody))
	}
}

func TestRenderWeekOfFewerVisitors(t *testing.T) {
	body, text, err := newTestRenderer().WeekSummary(t.Context(), newWeek(fewerWeek()))
	if err != nil {
		t.Fatalf("WeekSummary: %v", err)
	}
	if want := "- /pricing: 38, usually 126\n\ninstagram.com and linkedin.com stayed about the same.\n\nYour goals:\n"; !strings.Contains(text, want) {
		t.Errorf("text body lacks %q: %s", want, text)
	}
	if got := strings.Join(strings.Fields(visibleText(body)), " "); !strings.Contains(got, "instagram.com and linkedin.com stayed about the same. Your goals") {
		t.Errorf("HTML body doesn't say what stayed the same: %s", got)
	}
}

func TestRenderWeekWithAnIncident(t *testing.T) {
	a := newWeek(usualWeek(findingsv1.WeekSummary_builder{
		WentWrong: []*annotationsv1.Annotation{incidentNote("Checkout was down.", at(time.March, 11, 14, 10))},
	}))
	_, text, err := newTestRenderer().WeekSummary(t.Context(), a)
	if err != nil {
		t.Fatalf("WeekSummary: %v", err)
	}
	if want := "What went wrong:\n\n- Checkout was down. Wednesday, 2:10 PM.\n\n"; !strings.Contains(text, want) {
		t.Errorf("text body lacks %q: %s", want, text)
	}
}

// A project in its first weeks has nothing to compare a day with.
func TestRenderWeekWithoutAUsualDay(t *testing.T) {
	for name, days := range map[string][]int64{"some visitors": {3, 0, 12, 1, 0, 0, 2}, "none": make([]int64, 7)} {
		body, text, err := newTestRenderer().WeekSummary(t.Context(), coreemail.WeekSummary{
			Headline: "Acme Web had 18 visitors last week", Days: days, ChartURL: weekChartURL, UnsubscribeURL: weekUnsubscribeURL,
		})
		if err != nil {
			t.Fatalf("%s: WeekSummary: %v", name, err)
		}
		if got := strings.Count(body, "background-color:"+templates.ColorChart); got != 7 {
			t.Errorf("%s: %d columns, want 7: %s", name, got, body)
		}
		if strings.Contains(body, "dashed") || strings.Contains(strings.ToLower(visibleText(body)), "usual") || strings.Contains(strings.ToLower(text), "usual") {
			t.Errorf("%s: a usual day that isn't known: %s\n%s", name, body, text)
		}
	}
}

// Anyone can send a project events from any domain, path and event name, so none may add markup or a link, nor a mail
// app make one of them.
func TestWeekSummaryNames(t *testing.T) {
	cap := &captureProvider{}
	path := "/" + strings.Repeat("a", 252)
	a := coreemail.NewWeekSummary("Acme\r\nBcc: x", usualWeek(findingsv1.WeekSummary_builder{
		Worked: []*annotationsv1.Annotation{
			sourceNote("evil.example/<b>x</b>", 40, at(time.March, 10, 14, 0), at(time.March, 11, 0, 0)),
			pageNote(path, 40, at(time.March, 10, 14, 0)),
			contentNote("Watch <b>now</b>\r\nBcc: films.example", "10452", 40, at(time.March, 10, 0, 0)),
		},
		StoppedEvents: []*trackinghealthv1.StoppedEvent{stoppedEvent("login.example.com", 40, at(time.March, 10, 14, 0))},
		Changes: []*findingsv1.WeekChange{
			change("$country", "geo.example", 40, 400), change("$referrerDomain", "moved.example", 40, 400, "steady.example", "still.example"),
		},
	}), kolkata, weekChartURL, weekUnsubscribeURL)
	if err := newAlertService(t, cap).SendWeekSummary(t.Context(), "to@example.com", a, "key-1"); err != nil {
		t.Fatalf("SendWeekSummary: %v", err)
	}
	got := cap.got
	if strings.Contains(got.HTMLBody, "<b>") || strings.ContainsAny(got.Subject, "\r\n") || strings.Contains(got.TextBody, "\nBcc:") {
		t.Errorf("hostile names got through: %q %s\n%s", got.Subject, got.HTMLBody, got.TextBody)
	}
	if inbox := a.Subject + " " + a.Preview; strings.Contains(inbox, "/aaa") || strings.Contains(inbox, "login") || strings.Contains(inbox, "Watch") {
		t.Errorf("an inbox shows a page's, an event's or new content's name: %q", inbox)
	}
	for _, m := range regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(got.HTMLBody, -1) {
		if link := html.UnescapeString(m[1]); link != weekChartURL && link != weekUnsubscribeURL {
			t.Errorf("the email links to %s", link)
		}
	}
	for _, name := range []string{
		"evil.example/&lt;b&gt;x&lt;/b&gt;", path[:120], "Watch &lt;b&gt;now&lt;/b&gt;Bcc: films.example", "login.example.com has stopped",
		"geo.example", "moved.example", "steady.example", "still.example",
	} {
		if !regexp.MustCompile(`<a [^>]*>` + regexp.QuoteMeta(name) + `</a>`).MatchString(got.HTMLBody) {
			t.Errorf("%q isn't inside a link to the chart, so a mail app may make its own: %s", name, got.HTMLBody)
		}
	}
}
