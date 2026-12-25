package weeksummary

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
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

func bestDay(id string, start, end, peak time.Time) annotationsv1.Annotation_builder {
	b := note(id, annotationsv1.Origin_ORIGIN_MILESTONE, start, end)
	b.Milestone = annotationsv1.MilestoneDetails_builder{
		BestDay: annotationsv1.BestDay_builder{PeakDayStartTime: timestamppb.New(peak)}.Build(),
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
		{"a source from the day before", source(on(3, 8, 9), on(3, 10, 15)), worked, true},
		{"a source that goes on after the week", source(on(3, 15, 23), on(3, 18, 0)), worked, true},
		{"a source that ended as the week began", source(on(3, 7, 9), on(3, 9, 0)), neither, false},
		{"a source from the next Monday", source(on(3, 16, 0), on(3, 17, 0)), neither, false},
		{"best days whose best is in the week", bestDay("best", on(3, 8, 0), on(3, 11, 0), on(3, 10, 0)), worked, true},
		{"best days whose best is the next Monday", bestDay("best", on(3, 15, 0), on(3, 17, 0), on(3, 16, 0)), neither, false},
		{"best days whose best was the Sunday before", bestDay("best", on(3, 8, 0), on(3, 10, 0), on(3, 8, 0)), neither, false},
		{"a page seen before the week, busiest in it", page("/a", 40, on(3, 7, 10), on(3, 12, 0), on(3, 11, 0)), worked, true},
		{"a page seen in the week, busiest after it", page("/a", 40, on(3, 14, 10), on(3, 18, 0), on(3, 17, 0)), neither, false},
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
			good, bad, reason := sortNotes(weekOf(time.UTC, on(3, 11, 0)), []*annotationsv1.Annotation{tc.note.Build()}, "")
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
		bestDay("this Monday", monday, monday.Add(24*time.Hour), monday).Build(),
		page("/this-monday", 40, on(3, 9, 3), on(3, 10, 0), monday).Build(),
		bestDay("next Monday", next, next.Add(24*time.Hour), next).Build(),
	}
	good, _, _ := sortNotes(weekOf(kathmandu, on(3, 9, 0)), notes, "")
	if want := []string{"/this-monday", "this Monday"}; !slices.Equal(ids(good), want) {
		t.Errorf("worked = %v, want %v", ids(good), want)
	}
}

func TestSourcesInOrder(t *testing.T) {
	outcome := func(id string, visitors int64, o annotationsv1.TrafficSourceOutcome_builder) *annotationsv1.Annotation {
		b := source(on(3, 10, 0), on(3, 11, 0))
		b.Id = &id
		b.TrafficSource = annotationsv1.TrafficSourceDetails_builder{VisitorCount: &visitors, Outcome: o.Build()}.Build()
		return b.Build()
	}
	goal := func(id string, reached *int64) *annotationsv1.GoalOutcome {
		return annotationsv1.GoalOutcome_builder{GoalId: &id, VisitorCount: reached}.Build()
	}
	byGoal := func(id string, visitors int64, reached *int64) *annotationsv1.Annotation {
		return outcome(id, visitors, annotationsv1.TrafficSourceOutcome_builder{
			VisitorCount: &visitors, Goals: []*annotationsv1.GoalOutcome{goal("second", proto.Int64(1000-visitors)), goal("first", reached)},
		})
	}
	byStep := func(id string, visitors int64, took *int64) *annotationsv1.Annotation {
		return outcome(id, visitors, annotationsv1.TrafficSourceOutcome_builder{VisitorCount: &visitors, NextStepVisitorCount: took})
	}
	for _, tc := range []struct {
		name, firstGoal string
		notes           []*annotationsv1.Annotation
		want            []string
	}{
		{"by the first goal", "first", []*annotationsv1.Annotation{
			byGoal("A", 100, proto.Int64(2)), byGoal("B", 300, proto.Int64(12)), byGoal("C", 500, nil), byGoal("D", 900, proto.Int64(2)), byGoal("E", 90, proto.Int64(0)),
		}, []string{"B", "D", "A", "E", "C"}},
		{"by next steps", "", []*annotationsv1.Annotation{
			byStep("A", 100, proto.Int64(2)), byStep("B", 300, proto.Int64(12)), byStep("C", 500, nil), byStep("D", 900, proto.Int64(2)), byStep("E", 90, proto.Int64(0)),
		}, []string{"B", "D", "A", "E", "C"}},
		// Next steps aren't the goal, and a note from before the goal has nothing else.
		{"from before the goal", "first", []*annotationsv1.Annotation{
			byStep("A", 900, proto.Int64(50)), byGoal("B", 300, proto.Int64(0)),
		}, []string{"B", "A"}},
		// The notes pass leaves both counts at 0 when it can't count them.
		{"where the count failed", "", []*annotationsv1.Annotation{
			outcome("A", 900, annotationsv1.TrafficSourceOutcome_builder{VisitorCount: proto.Int64(0), NextStepVisitorCount: proto.Int64(0)}),
			byStep("B", 300, proto.Int64(0)),
		}, []string{"B", "A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good, _, _ := sortNotes(weekOf(time.UTC, on(3, 11, 0)), tc.notes, tc.firstGoal)
			if !slices.Equal(ids(good), tc.want) {
				t.Errorf("worked = %v, want %v", ids(good), tc.want)
			}
		})
	}
}

func TestPartsInOrder(t *testing.T) {
	incident := commonannotationsv1.Category_CATEGORY_INCIDENT
	good, bad, _ := sortNotes(weekOf(time.UTC, on(3, 11, 0)), []*annotationsv1.Annotation{
		firstAI(on(3, 9, 10), on(3, 9, 11)).Build(),
		bestDay("an early best", on(3, 9, 0), on(3, 10, 0), on(3, 9, 0)).Build(),
		person("an early incident", incident, on(3, 9, 14), time.Time{}).Build(),
		page("/few", 20, on(3, 9, 10), on(3, 10, 0), on(3, 9, 0)).Build(),
		fall("an early fall", on(3, 9, 15), on(3, 11, 15)).Build(),
		page("/many", 90, on(3, 10, 10), on(3, 11, 0), on(3, 10, 0)).Build(),
		person("a late incident", incident, on(3, 12, 14), time.Time{}).Build(),
		bestDay("a late best", on(3, 13, 0), on(3, 14, 0), on(3, 13, 0)).Build(),
		fall("a late fall", on(3, 13, 0), on(3, 15, 0)).Build(),
		source(on(3, 14, 0), on(3, 15, 0)).Build(),
	}, "")
	if want := []string{"source", "/many", "/few", "a late best", "an early best", "first AI"}; !slices.Equal(ids(good), want) {
		t.Errorf("worked = %v, want %v", ids(good), want)
	}
	if want := []string{"a late fall", "an early fall", "a late incident", "an early incident"}; !slices.Equal(ids(bad), want) {
		t.Errorf("went wrong = %v, want %v", ids(bad), want)
	}
}
