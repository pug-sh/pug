package weeksummary

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
)

// note is a note over [start, end), or at start when end is zero.
func note(id string, origin annotationsv1.Origin, start, end time.Time) annotationsv1.Annotation_builder {
	b := annotationsv1.Annotation_builder{Id: &id, Origin: origin.Enum(), StartTime: timestamppb.New(start)}
	if !end.IsZero() {
		b.EndTime = timestamppb.New(end)
	}
	return b
}

func person(id string, category commonannotationsv1.Category, start, end time.Time) annotationsv1.Annotation_builder {
	b := note(id, annotationsv1.Origin_ORIGIN_PERSON, start, end)
	b.Category = category.Enum()
	return b
}

func source(start, end time.Time) annotationsv1.Annotation_builder {
	return note("source", annotationsv1.Origin_ORIGIN_TRAFFIC_SOURCE, start, end)
}

func fall(id string, start, end time.Time) annotationsv1.Annotation_builder {
	return note(id, annotationsv1.Origin_ORIGIN_TRAFFIC_GAP, start, end)
}

func bestDay(id string, visitors int64, start, end, peak time.Time) annotationsv1.Annotation_builder {
	b := note(id, annotationsv1.Origin_ORIGIN_MILESTONE, start, end)
	b.Milestone = annotationsv1.MilestoneDetails_builder{
		BestDay: annotationsv1.BestDay_builder{PeakDayVisitorCount: &visitors, PeakDayStartTime: timestamppb.New(peak)}.Build(),
	}.Build()
	return b
}

func firstAI(start, end time.Time) annotationsv1.Annotation_builder {
	b := note("first AI", annotationsv1.Origin_ORIGIN_MILESTONE, start, end)
	b.Milestone = annotationsv1.MilestoneDetails_builder{FirstAiVisit: &annotationsv1.FirstAiVisit{}}.Build()
	return b
}

func page(id string, visitors int64, start, end, peak time.Time) annotationsv1.Annotation_builder {
	b := note(id, annotationsv1.Origin_ORIGIN_PAGE_LAUNCH, start, end)
	b.PageLaunch = annotationsv1.PageLaunchDetails_builder{Path: &id, VisitorCount: &visitors, PeakDayStartTime: timestamppb.New(peak)}.Build()
	return b
}

func content(id string, visitors int64, start, end, peak time.Time) annotationsv1.Annotation_builder {
	b := note(id, annotationsv1.Origin_ORIGIN_CONTENT_LAUNCH, start, end)
	b.ContentLaunch = annotationsv1.ContentLaunchDetails_builder{ContentId: &id, PeakDayVisitorCount: &visitors, PeakDayStartTime: timestamppb.New(peak)}.Build()
	return b
}

// everyDay is a week with n visitors on each of its days.
func everyDay(n int64) *findingsv1.WeekVisitors {
	return findingsv1.WeekVisitors_builder{VisitorCount: proto.Int64(7 * n), DailyVisitorCounts: slices.Repeat([]int64{n}, 7)}.Build()
}

func ids(notes []*annotationsv1.Annotation) []string {
	out := []string{}
	for _, n := range notes {
		out = append(out, n.GetId())
	}
	return out
}

func TestSortNotes(t *testing.T) {
	const (
		neither   = ""
		worked    = "worked"
		wentWrong = "went wrong"
	)
	incident := commonannotationsv1.Category_CATEGORY_INCIDENT
	ongoing := person("incident", incident, on(3, 4, 9), time.Time{})
	ongoing.Ongoing = proto.Bool(true)
	for _, tc := range []struct {
		name   string
		note   annotationsv1.Annotation_builder
		part   string
		reason bool
	}{
		{"a source, which sourcesIn picks", source(on(3, 10, 9), on(3, 11, 0)), neither, false},
		{"best days whose best is in the week", bestDay("best", 90, on(3, 8, 0), on(3, 11, 0), on(3, 10, 0)), worked, true},
		{"best days whose best is the next Monday", bestDay("best", 90, on(3, 15, 0), on(3, 17, 0), on(3, 16, 0)), neither, false},
		{"best days whose best was the Sunday before", bestDay("best", 90, on(3, 8, 0), on(3, 10, 0), on(3, 8, 0)), neither, false},
		{"a page seen before the week, busiest in it", page("/a", 40, on(3, 7, 10), on(3, 12, 0), on(3, 11, 0)), worked, true},
		{"a page seen in the week, busiest after it", page("/a", 40, on(3, 14, 10), on(3, 18, 0), on(3, 17, 0)), neither, false},
		{"new content opened before the week, busiest in it", content("tin-whistle", 40, on(3, 7, 10), on(3, 12, 0), on(3, 11, 0)), worked, true},
		{"new content opened in the week, busiest after it", content("tin-whistle", 40, on(3, 14, 10), on(3, 18, 0), on(3, 17, 0)), neither, false},
		{"the first AI visitors", firstAI(on(3, 13, 10), on(3, 13, 11)), worked, true},
		{"the first AI visitors, who came the week before", firstAI(on(3, 6, 10), on(3, 11, 0)), neither, false},
		// Pug can write one 48 hours after it began.
		{"a fall", fall("fall", on(3, 12, 14), on(3, 16, 5)), wentWrong, true},
		{"a fall from the Saturday before", fall("fall", on(3, 7, 18), on(3, 10, 0)), wentWrong, true},
		{"a fall that Pug sees only the next Monday", fall("fall", on(3, 14, 18), on(3, 16, 18)), wentWrong, false},
		{"a fall that Pug sees as the week ends", fall("fall", on(3, 14, 0), on(3, 16, 0)), wentWrong, true},
		{"a fall that Pug saw as the week began", fall("fall", on(3, 7, 0), on(3, 9, 0)), neither, false},
		{"the same, a day longer", fall("fall", on(3, 7, 0), on(3, 10, 0)), wentWrong, false},
		{"a fall that goes on", fall("fall", on(3, 2, 0), on(3, 20, 0)), wentWrong, false},
		{"an incident a person wrote down", person("incident", incident, on(3, 11, 14), time.Time{}), wentWrong, false},
		{"an incident that goes on", ongoing, wentWrong, false},
		{"an incident of the Sunday before", person("incident", incident, on(3, 8, 14), time.Time{}), neither, false},
		{"a release", person("release", commonannotationsv1.Category_CATEGORY_RELEASE, on(3, 11, 14), time.Time{}), neither, false},
		{"automated traffic", note("burst", annotationsv1.Origin_ORIGIN_BURST, on(3, 11, 14), on(3, 11, 15)), neither, false},
		{"a cookieless shift", note("shift", annotationsv1.Origin_ORIGIN_COOKIELESS_SHIFT, on(3, 11, 0), on(3, 12, 0)), neither, false},
		{"a new version", note("version", annotationsv1.Origin_ORIGIN_RELEASE, on(3, 11, 14), on(3, 11, 15)), neither, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good, bad, reason := sortNotes(weekOf(time.UTC, on(3, 11, 0)), []*annotationsv1.Annotation{tc.note.Build()}, nil, everyDay(100))
			part := neither
			switch {
			case len(good) == 1 && len(bad) == 0:
				part = worked
			case len(good) == 0 && len(bad) == 1:
				part = wentWrong
			case len(good)+len(bad) > 0:
				t.Fatalf("worked = %v and went wrong = %v, want the note in one at most", ids(good), ids(bad))
			}
			if part != tc.part || reason != tc.reason {
				t.Errorf("part = %q, a reason = %t, want %q, %t", part, reason, tc.part, tc.reason)
			}
		})
	}
}

// The notes start a day at the half hour that holds its midnight, 18:00 UTC here, 15 minutes before the week does.
func TestABusiestMondayInKathmandu(t *testing.T) {
	kathmandu := zone(t, "Asia/Kathmandu")
	monday, next := on(3, 8, 18), on(3, 15, 18)
	notes := []*annotationsv1.Annotation{
		bestDay("this Monday", 90, monday, monday.Add(24*time.Hour), monday).Build(),
		page("/this-monday", 40, on(3, 9, 3), on(3, 10, 0), monday).Build(),
		content("tin-whistle", 40, on(3, 9, 3), on(3, 10, 0), monday).Build(),
		bestDay("next Monday", 100, next, next.Add(24*time.Hour), next).Build(),
	}
	good, _, _ := sortNotes(weekOf(kathmandu, on(3, 9, 0)), notes, nil, everyDay(100))
	if want := []string{"/this-monday", "tin-whistle", "this Monday"}; !slices.Equal(ids(good), want) {
		t.Errorf("worked = %v, want %v", ids(good), want)
	}
}

// The later of two best days passed the earlier. A server's events can make a day better than the chart of its visitors shows.
func TestTheBestDay(t *testing.T) {
	monday := bestDay("Monday", 80, on(3, 9, 0), on(3, 10, 0), on(3, 9, 0)).Build()
	thursday := bestDay("Thursday", 100, on(3, 12, 0), on(3, 13, 0), on(3, 12, 0)).Build()
	came := func(all, onThursday int64) *findingsv1.WeekVisitors {
		return findingsv1.WeekVisitors_builder{VisitorCount: &all, DailyVisitorCounts: []int64{80, 0, 0, onThursday, 0, 0, 0}}.Build()
	}
	for _, tc := range []struct {
		name     string
		visitors *findingsv1.WeekVisitors
		want     []string
	}{
		{"of two", came(430, 90), []string{"Thursday"}},
		{"with all of the week's visitors", came(100, 90), []string{"Thursday"}},
		{"with more than came in the week", came(99, 90), []string{}},
		{"with twice as many as its chart", came(430, 50), []string{"Thursday"}},
		{"with over twice as many", came(430, 49), []string{}},
		{"where nobody saw a page in five weeks", nil, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good, _, reason := sortNotes(weekOf(time.UTC, on(3, 11, 0)), []*annotationsv1.Annotation{monday, thursday}, nil, tc.visitors)
			if !slices.Equal(ids(good), tc.want) || reason != (len(tc.want) > 0) {
				t.Errorf("worked = %v, a reason = %t, want %v", ids(good), reason, tc.want)
			}
		})
	}
}

// Tuesday starts 15 minutes after its note does, which is still on the Monday.
func TestTheBestDayInKathmandu(t *testing.T) {
	tuesday := on(3, 9, 18)
	best := bestDay("Tuesday", 90, tuesday, tuesday.Add(24*time.Hour), tuesday).Build()
	visitors := findingsv1.WeekVisitors_builder{VisitorCount: proto.Int64(120), DailyVisitorCounts: []int64{30, 90, 0, 0, 0, 0, 0}}.Build()
	good, _, _ := sortNotes(weekOf(zone(t, "Asia/Kathmandu"), on(3, 9, 0)), []*annotationsv1.Annotation{best}, nil, visitors)
	if len(good) != 1 {
		t.Errorf("worked = %v, want the day, whose own chart has as many", ids(good))
	}
}

func TestSourcesIn(t *testing.T) {
	w := weekOf(time.UTC, on(3, 11, 0))
	burst := func(referred int64, at time.Time) []annotations.BurstVisitors {
		return []annotations.BurstVisitors{{Span: annotations.Span{Start: at, End: at.Add(time.Minute)}, Count: 500, Referred: referred}}
	}
	for _, tc := range []struct {
		name       string
		start, end time.Time // of a surge of 300 visitors, in a project with 100 on a usual day
		bursts     []annotations.BurstVisitors
		sent       int64  // in the part of it that the week holds
		want       string // what it sent in the week, and whether it stood out
	}{
		{"all in the week", on(3, 9, 0), on(3, 16, 0), nil, -1, "300 stood out"},
		{"since the day before", on(3, 8, 20), on(3, 10, 15), nil, 20, "20 stood out"},
		{"since the day before, with less than a fifth of a usual day", on(3, 8, 20), on(3, 10, 15), nil, 19, "19"},
		{"since the day before, and nobody in the week", on(3, 8, 20), on(3, 10, 15), nil, 0, ""},
		{"into the week after", on(3, 15, 23), on(3, 18, 0), nil, 20, "20 stood out"},
		{"since before the week and past it", on(3, 8, 20), on(3, 18, 0), nil, 280, "280 stood out"},
		{"over as the week began", on(3, 7, 9), on(3, 9, 0), nil, -1, ""},
		{"from the next Monday", on(3, 16, 0), on(3, 17, 0), nil, -1, ""},
		{"half of it robots", on(3, 10, 9), on(3, 11, 0), burst(150, on(3, 10, 10)), -1, "robots"},
		{"less than half of it robots", on(3, 10, 9), on(3, 11, 0), burst(149, on(3, 10, 10)), -1, "300 stood out"},
		{"half of its part in the week robots", on(3, 8, 20), on(3, 10, 15), burst(10, on(3, 9, 10)), 20, "robots"},
		{"its other part robots", on(3, 8, 20), on(3, 10, 15), burst(280, on(3, 8, 21)), 20, "20 stood out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := source(tc.start, tc.end)
			n.TrafficSource = annotationsv1.TrafficSourceDetails_builder{
				ReferrerDomain: proto.String("news.example"), VisitorCount: proto.Int64(300),
				Outcome: annotationsv1.TrafficSourceOutcome_builder{UsualVisitorCount: proto.Int64(28 * 100)}.Build(),
			}.Build()
			notes := []*annotationsv1.Annotation{fall("fall", on(3, 10, 0), on(3, 12, 0)).Build(), n.Build()}
			sources, robots, err := sourcesIn(w, notes, tc.bursts, on(1, 1, 0), func(referrer string, part insights.TimeWindow) (int64, error) {
				want := insights.TimeWindow{From: tc.start, To: tc.end}
				if want.From.Before(w[0]) {
					want.From = w[0]
				}
				if want.To.After(w[7]) {
					want.To = w[7]
				}
				if tc.sent < 0 || referrer != "news.example" || part != want {
					t.Errorf("counts %s in %v, want %v, or nothing for all of a surge", referrer, part, want)
				}
				return tc.sent, nil
			})
			if err != nil {
				t.Fatalf("sourcesIn: %v", err)
			}
			var got []string
			for _, s := range sources {
				got = append(got, strconv.FormatInt(s.visitors, 10))
				if s.stoodOut {
					got = append(got, "stood out")
				}
			}
			if slices.Equal(robots, []string{"news.example"}) {
				got = append(got, "robots")
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("the source = %q, want %q", strings.Join(got, " "), tc.want)
			}
		})
	}
	broken := errors.New("broken")
	_, _, err := sourcesIn(w, []*annotationsv1.Annotation{source(on(3, 8, 20), on(3, 10, 0)).Build()}, nil, on(1, 1, 0),
		func(string, insights.TimeWindow) (int64, error) { return 0, broken })
	if !errors.Is(err, broken) {
		t.Errorf("sourcesIn = %v, want the count's error", err)
	}
}

// crowd is a burst of n visitors, 50 of whom came with a referrer.
func crowd(n int64, start, end time.Time) annotations.BurstVisitors {
	return annotations.BurstVisitors{Span: annotations.Span{Start: start, End: end}, Count: n, Referred: 50}
}

func TestBurstsIn(t *testing.T) {
	burst := func(visitors int64, start, end time.Time) *annotationsv1.Annotation {
		n := note("burst", annotationsv1.Origin_ORIGIN_BURST, start, end)
		n.Burst = annotationsv1.BurstDetails_builder{NewVisitorCount: &visitors, ReferredVisitorCount: proto.Int64(50)}.Build()
		return n.Build()
	}
	got := burstsIn([]*annotationsv1.Annotation{
		burst(70, on(3, 10, 9), on(3, 10, 10)), source(on(3, 10, 9), on(3, 11, 0)).Build(), burst(200, on(3, 12, 9), on(3, 12, 10)),
	})
	if want := []annotations.BurstVisitors{crowd(70, on(3, 10, 9), on(3, 10, 10)), crowd(200, on(3, 12, 9), on(3, 12, 10))}; !slices.Equal(got, want) {
		t.Errorf("burstsIn = %v, want %v", got, want)
	}
}

// Both ends of a burst are a visitor's arrival.
func TestRobotsIn(t *testing.T) {
	inWeek := crowd(200, on(3, 12, 9), on(3, 12, 10))
	for _, tc := range []struct {
		name  string
		burst annotations.BurstVisitors
		want  robots
	}{
		{"in the week", crowd(70, on(3, 10, 9), on(3, 10, 10)), robots{all: 270, whole: 270, referred: 100}},
		{"from its first moment", crowd(70, on(3, 9, 0), on(3, 9, 1)), robots{all: 270, whole: 270, referred: 100}},
		{"over a midnight", crowd(70, on(3, 10, 23), on(3, 11, 1)), robots{all: 270, whole: 270, referred: 100, overnight: true}},
		{"until a midnight", crowd(70, on(3, 10, 23), on(3, 11, 0)), robots{all: 270, whole: 270, referred: 100, overnight: true}},
		{"since a midnight", crowd(70, on(3, 11, 0), on(3, 11, 1)), robots{all: 270, whole: 270, referred: 100}},
		{"since the day before", crowd(70, on(3, 8, 23), on(3, 9, 1)), robots{all: 270, whole: 200, referred: 100, overnight: true}},
		{"until its first moment", crowd(70, on(3, 8, 23), on(3, 9, 0)), robots{all: 270, whole: 200, referred: 100, overnight: true}},
		{"until the next week's first moment", crowd(70, on(3, 15, 23), on(3, 16, 0)), robots{all: 270, whole: 200, referred: 100, overnight: true}},
		{"before the week", crowd(70, on(3, 8, 22), on(3, 8, 23)), robots{all: 200, whole: 200, referred: 50}},
		{"from the next week's first moment", crowd(70, on(3, 16, 0), on(3, 16, 1)), robots{all: 200, whole: 200, referred: 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := robotsIn(weekOf(time.UTC, on(3, 11, 0)), []annotations.BurstVisitors{tc.burst, inWeek})
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(robots{})); diff != "" {
				t.Errorf("robotsIn (-want +got):\n%s", diff)
			}
		})
	}
}

// A week that a burst reaches into over its edge tells nothing of how many people came, nor does one whose chart has fewer
// visitors than its bursts.
func TestEarlierWeeks(t *testing.T) {
	earlier := func(monday time.Time, visitors int64) findingsv1.BaselineWindow_builder {
		return findingsv1.BaselineWindow_builder{UserCount: &visitors, TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(monday), To: timestamppb.New(monday.AddDate(0, 0, 7)),
		}.Build()}
	}
	leftOut := earlier(on(2, 16, 0), 900)
	leftOut.Exclusion = findingsv1.Exclusion_EXCLUSION_NOTE.Enum()
	visitors := findingsv1.Finding_builder{BaselineWindows: []*findingsv1.BaselineWindow{
		earlier(on(3, 2, 0), 480).Build(), earlier(on(2, 23, 0), 400).Build(), leftOut.Build(), earlier(on(2, 9, 0), 100).Build(),
	}}.Build()
	inOne, overAnEdge := crowd(270, on(3, 3, 14), on(3, 3, 15)), crowd(60, on(3, 1, 23), on(3, 2, 1))
	all, tooMany := crowd(100, on(2, 10, 9), on(2, 10, 10)), crowd(101, on(2, 10, 9), on(2, 10, 10))
	for _, tc := range []struct {
		name    string
		kind    string
		bursts  []annotations.BurstVisitors
		people  []int64 // of the weeks that tell
		average robots
	}{
		{"no robots", "page_view", nil, []int64{480, 400, 100}, robots{}},
		{"in one", "page_view", []annotations.BurstVisitors{inOne}, []int64{210, 400, 100}, robots{all: 90, referred: 17}},
		{"over an edge", "page_view", []annotations.BurstVisitors{overAnEdge}, []int64{100}, robots{all: 40, referred: 34}},
		{"nobody else", "page_view", []annotations.BurstVisitors{all}, []int64{480, 400, 0}, robots{all: 34, referred: 17}},
		{"more than its chart has", "page_view", []annotations.BurstVisitors{tooMany}, []int64{480, 400}, robots{all: 34, referred: 17}},
		{"another event", "screen_view", []annotations.BurstVisitors{inOne, overAnEdge, tooMany}, []int64{480, 400, 100}, robots{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			weeks := earlierWeeks(time.UTC, visitors, tc.kind, tc.bursts)
			var people []int64
			for _, e := range weeks {
				if n, known := e.people(); known {
					people = append(people, n)
				}
			}
			if !slices.Equal(people, tc.people) {
				t.Errorf("the people = %v, want %v", people, tc.people)
			}
			if diff := cmp.Diff(tc.average, averageRobots(weeks), cmp.AllowUnexported(robots{})); diff != "" {
				t.Errorf("averageRobots (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWithoutAutomatedPages(t *testing.T) {
	tuesday, thursday := on(3, 10, 0), on(3, 12, 0)
	notes := []*annotationsv1.Annotation{
		page("/robots", 100, tuesday, thursday, tuesday).Build(),
		page("/people", 101, tuesday, thursday, tuesday).Build(),
		page("/later", 40, thursday, on(3, 13, 0), thursday).Build(),
		source(tuesday, thursday).Build(),
	}
	rest, automated := withoutAutomatedPages(notes, []annotations.BurstVisitors{
		{Span: annotations.Span{Start: on(3, 11, 9), End: on(3, 11, 10)}, Count: 50},
	})
	if want := []string{"/people", "/later", "source"}; !slices.Equal(ids(rest), want) || !slices.Equal(automated, []string{"/robots"}) {
		t.Errorf("withoutAutomatedPages = %v and %v, want %v and /robots", ids(rest), automated, want)
	}
}

func TestSortSources(t *testing.T) {
	// sent has all of its surge in the week, and most of its visitors reached a second goal.
	sent := func(id string, visitors int64, o annotationsv1.TrafficSourceOutcome_builder) weekSource {
		b := source(on(3, 10, 0), on(3, 11, 0))
		b.Id = &id
		b.TrafficSource = annotationsv1.TrafficSourceDetails_builder{VisitorCount: &visitors, Outcome: o.Build()}.Build()
		return weekSource{note: b.Build(), visitors: visitors, stoodOut: true}
	}
	goal := func(id string, reached *int64) *annotationsv1.GoalOutcome {
		return annotationsv1.GoalOutcome_builder{GoalId: &id, VisitorCount: reached}.Build()
	}
	byGoal := func(id string, visitors int64, reached *int64) weekSource {
		return sent(id, visitors, annotationsv1.TrafficSourceOutcome_builder{
			VisitorCount: &visitors, Goals: []*annotationsv1.GoalOutcome{goal("second", proto.Int64(1000-visitors)), goal("first", reached)},
		})
	}
	byStep := func(id string, visitors int64, took *int64) weekSource {
		return sent(id, visitors, annotationsv1.TrafficSourceOutcome_builder{VisitorCount: &visitors, NextStepVisitorCount: took})
	}
	// part has only so many of a surge's visitors in the week.
	part := func(s weekSource, visitors int64, stoodOut bool) weekSource {
		s.visitors, s.stoodOut = visitors, stoodOut
		return s
	}
	for _, tc := range []struct {
		name, firstGoal string
		sources         []weekSource
		want            []string
	}{
		{"by the first goal", "first", []weekSource{
			byGoal("A", 100, proto.Int64(2)), byGoal("B", 300, proto.Int64(12)), byGoal("C", 500, nil), byGoal("D", 900, proto.Int64(2)), byGoal("E", 90, proto.Int64(0)),
		}, []string{"B", "D", "A", "E", "C"}},
		{"by next steps", "", []weekSource{
			byStep("A", 100, proto.Int64(2)), byStep("B", 300, proto.Int64(12)), byStep("C", 500, nil), byStep("D", 900, proto.Int64(2)), byStep("E", 90, proto.Int64(0)),
		}, []string{"B", "D", "A", "E", "C"}},
		// Next steps aren't the goal, and a note from before the goal has nothing else.
		{"from before the goal", "first", []weekSource{
			byStep("A", 900, proto.Int64(50)), byGoal("B", 300, proto.Int64(0)),
		}, []string{"B", "A"}},
		// The notes pass leaves both counts at 0 when it can't count them.
		{"where the count failed", "", []weekSource{
			sent("A", 900, annotationsv1.TrafficSourceOutcome_builder{VisitorCount: proto.Int64(0), NextStepVisitorCount: proto.Int64(0)}),
			byStep("B", 300, proto.Int64(0)),
		}, []string{"B", "A"}},
		// A tenth of A's visitors came in the week, so about 4 of the 40 who reached the goal.
		{"by the week's part of a surge", "first", []weekSource{
			part(byGoal("A", 1000, proto.Int64(40)), 100, true), byGoal("B", 200, proto.Int64(5)), byGoal("C", 200, proto.Int64(3)),
		}, []string{"B", "A", "C"}},
		{"by the week's visitors, where none reached it", "first", []weekSource{
			part(byGoal("A", 1000, proto.Int64(0)), 100, true), byGoal("B", 200, proto.Int64(0)),
			part(byGoal("C", 1000, nil), 100, true), byGoal("D", 200, nil),
		}, []string{"B", "A", "D", "C"}},
		{"one that didn't stand out last", "first", []weekSource{
			part(byGoal("A", 1000, proto.Int64(900)), 900, false), byGoal("B", 20, nil),
		}, []string{"B", "A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sortSources(tc.sources, tc.firstGoal)
			var got []string
			for _, s := range tc.sources {
				got = append(got, s.note.GetId())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("sources = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPartsInOrder(t *testing.T) {
	incident := commonannotationsv1.Category_CATEGORY_INCIDENT
	left := source(on(3, 8, 20), on(3, 9, 6))
	left.Id = proto.String("what is left of a source")
	good, bad, reason := sortNotes(weekOf(time.UTC, on(3, 11, 0)), []*annotationsv1.Annotation{
		firstAI(on(3, 9, 10), on(3, 9, 11)).Build(),
		person("an early incident", incident, on(3, 9, 14), time.Time{}).Build(),
		content("harbour-lights", 30, on(3, 9, 10), on(3, 10, 0), on(3, 9, 0)).Build(),
		page("/few", 20, on(3, 9, 10), on(3, 10, 0), on(3, 9, 0)).Build(),
		fall("an early fall", on(3, 9, 15), on(3, 11, 15)).Build(),
		page("/many", 90, on(3, 10, 10), on(3, 11, 0), on(3, 10, 0)).Build(),
		person("a late incident", incident, on(3, 12, 14), time.Time{}).Build(),
		content("salt-road", 80, on(3, 12, 10), on(3, 13, 0), on(3, 12, 0)).Build(),
		bestDay("best", 90, on(3, 13, 0), on(3, 14, 0), on(3, 13, 0)).Build(),
		fall("a late fall", on(3, 13, 0), on(3, 15, 0)).Build(),
	}, []weekSource{{note: source(on(3, 14, 0), on(3, 15, 0)).Build(), stoodOut: true}, {note: left.Build()}}, everyDay(100))
	if want := []string{"source", "/many", "/few", "salt-road", "harbour-lights", "best", "first AI", "what is left of a source"}; !slices.Equal(ids(good), want) || !reason {
		t.Errorf("worked = %v, a reason = %t, want %v, and one", ids(good), reason, want)
	}
	if want := []string{"a late fall", "an early fall", "a late incident", "an early incident"}; !slices.Equal(ids(bad), want) {
		t.Errorf("went wrong = %v, want %v", ids(bad), want)
	}
}

func TestWhatIsLeftOfASourceIsNoReason(t *testing.T) {
	w, left := weekOf(time.UTC, on(3, 11, 0)), source(on(3, 8, 20), on(3, 9, 6)).Build()
	if good, _, reason := sortNotes(w, nil, []weekSource{{note: left, visitors: 4}}, nil); len(good) != 1 || reason {
		t.Errorf("worked = %v, a reason = %t, want it told and no reason", ids(good), reason)
	}
	if _, _, reason := sortNotes(w, nil, []weekSource{{note: left, visitors: 40, stoodOut: true}}, nil); !reason {
		t.Error("a source that stood out is no reason")
	}
}
