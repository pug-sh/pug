package ideas

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	sharedideasv1 "github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1"
)

// on is the midnight with which a day begins.
func on(year int, month time.Month, day int) *timestamppb.Timestamp {
	return timestamppb.New(time.Date(year, month, day, 0, 0, 0, 0, time.UTC))
}

// today is a day after the last test of these ideas.
var today = on(2026, 12, 26).AsTime()

func does(kind string, filters ...*commonv1.PropertyFilter) *commonv1.EventFilter {
	return commonv1.EventFilter_builder{Kind: &kind, Filters: filters}.Build()
}

func opens(page string) *commonv1.EventFilter {
	return does("page_view", commonv1.PropertyFilter_builder{
		Property: proto.String("$pathname"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: &page,
	}.Build())
}

func comesBack() *ideasv1.Outcome {
	return ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
}

func reaches(event *commonv1.EventFilter) *ideasv1.Outcome {
	return ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: event}.Build()}.Build()
}

// tested is what a test stores. It has every number there is, whatever the verdict, and no two of them are equal.
func tested(v ideasv1.Verdict) *ideasv1.IdeaTest {
	return ideasv1.IdeaTest_builder{
		TestTime: on(2026, 12, 25), Verdict: &v, ComparisonTime: on(2026, 11, 30),
		Comparison: ideasv1.Comparison_builder{
			DidCount: proto.Int64(450), ReachedShare: proto.Float64(0.34), OthersReachedShare: proto.Float64(0.27),
			RestReachedShare: proto.Float64(0.11), DidReachedShare: proto.Float64(0.33),
			NeededCount: proto.Int64(900), ExpectedTime: on(2027, 2, 10), OthersSameKind: proto.Bool(true),
			Months:  []*ideasv1.MonthComparison{ideasv1.MonthComparison_builder{Month: proto.String("2026-11"), ReachedShare: proto.Float64(0.35)}.Build()},
			Thirds:  []*ideasv1.ThirdComparison{ideasv1.ThirdComparison_builder{StartTime: on(2026, 10, 1), ReachedShare: proto.Float64(0.36)}.Build()},
			Systems: []*ideasv1.SystemComparison{ideasv1.SystemComparison_builder{System: proto.String("Android")}.Build()},
		}.Build(),
		LaterComparison: ideasv1.Comparison_builder{DidCount: proto.Int64(20), NeededCount: proto.Int64(300), ExpectedTime: on(2027, 5, 1)}.Build(),
		ArrivalCount:    proto.Int64(12000), ReachedCount: proto.Int64(3100), FirstArrivalTime: on(2026, 9, 1), CountingStartTime: on(2026, 9, 29),
		CookielessCount: proto.Int64(70), UsualStep: proto.Bool(false), HeldUp: proto.Bool(true),
	}.Build()
}

// Each verdict has the numbers beside it that mean something then, and none that would only look like an answer.
func TestVerdicts(t *testing.T) {
	found := func(v sharedideasv1.Verdict) *sharedideasv1.IdeaTest {
		return sharedideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: &v, VerdictTime: on(2026, 11, 30), DidCount: proto.Int64(450),
		}.Build()
	}
	answer := func(v sharedideasv1.Verdict) *sharedideasv1.IdeaTest {
		test := found(v)
		test.SetReachedShare(0.34)
		test.SetOthersReachedShare(0.27)
		return test
	}
	waiting := found(sharedideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE)
	waiting.SetNeededCount(900)
	waiting.SetAnswerTime(on(2027, 2, 10))
	want := map[ideasv1.Verdict]*sharedideasv1.IdeaTest{
		ideasv1.Verdict_VERDICT_HOLDS_UP:           answer(sharedideasv1.Verdict_VERDICT_HOLDS_UP),
		ideasv1.Verdict_VERDICT_ONLY_KEEN:          answer(sharedideasv1.Verdict_VERDICT_ONLY_KEEN),
		ideasv1.Verdict_VERDICT_NO_DIFFERENCE:      answer(sharedideasv1.Verdict_VERDICT_NO_DIFFERENCE),
		ideasv1.Verdict_VERDICT_OTHER_WAY:          answer(sharedideasv1.Verdict_VERDICT_OTHER_WAY),
		ideasv1.Verdict_VERDICT_NOT_THROUGHOUT:     answer(sharedideasv1.Verdict_VERDICT_NOT_THROUGHOUT),
		ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP: answer(sharedideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP),
		ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY:   found(sharedideasv1.Verdict_VERDICT_ALMOST_EVERYBODY),
		ideasv1.Verdict_VERDICT_CANNOT_TELL:        found(sharedideasv1.Verdict_VERDICT_CANNOT_TELL),
		ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE:  waiting,
		ideasv1.Verdict_VERDICT_UNSPECIFIED:        found(sharedideasv1.Verdict_VERDICT_UNSPECIFIED),
	}
	for n, name := range ideasv1.Verdict_name {
		v := ideasv1.Verdict(n)
		if want[v] == nil {
			t.Errorf("%s is new: say here what assistants read then, and in shared.ideas.v1 what it means", name)
			continue
		}
		idea := ideasv1.Idea_builder{Outcome: comesBack(), Test: tested(v)}.Build()
		if got := ideaToRPC(idea, today).GetTest(); !proto.Equal(got, want[v]) {
			t.Errorf("%s: assistants read\n%v\nwant\n%v", name, got, want[v])
		}
	}
}

// Too few did it to say how many it takes, or that many would take more than a year. An assistant reads neither as 0.
func TestWhatNobodyCanSayYet(t *testing.T) {
	test := func(numbers ideasv1.Comparison_builder) *ideasv1.Idea {
		return ideasv1.Idea_builder{Outcome: comesBack(), Test: ideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(), ComparisonTime: on(2026, 12, 25),
			Comparison: numbers.Build(), CountingStartTime: on(2026, 9, 29), UsualStep: proto.Bool(false), HeldUp: proto.Bool(false),
		}.Build()}.Build()
	}
	more := sharedideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum()
	for _, c := range []struct {
		name string
		idea *ideasv1.Idea
		want *sharedideasv1.IdeaTest
	}{
		{"how many it takes", test(ideasv1.Comparison_builder{DidCount: proto.Int64(9)}), sharedideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: more, VerdictTime: on(2026, 12, 25), DidCount: proto.Int64(9),
		}.Build()},
		{"when that will be", test(ideasv1.Comparison_builder{DidCount: proto.Int64(40), NeededCount: proto.Int64(5000)}), sharedideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: more, VerdictTime: on(2026, 12, 25), DidCount: proto.Int64(40), NeededCount: proto.Int64(5000),
		}.Build()},
		{"anything, since nobody did it", test(ideasv1.Comparison_builder{DidCount: proto.Int64(0)}), sharedideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: more, VerdictTime: on(2026, 12, 25), DidCount: proto.Int64(0),
		}.Build()},
	} {
		if got := ideaToRPC(c.idea, today).GetTest(); !proto.Equal(got, c.want) {
			t.Errorf("nobody can say %s: assistants read\n%v\nwant\n%v", c.name, got, c.want)
		}
	}
}

// Where nobody counts, assistants read that, rather than that more people are needed. It ends once the first people who
// count have their second week behind them, also when nobody has tested the idea since.
func TestNotTestable(t *testing.T) {
	idea := func(countingFrom *timestamppb.Timestamp) *ideasv1.Idea {
		return ideasv1.Idea_builder{Outcome: comesBack(), Test: ideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(), ComparisonTime: on(2026, 12, 25),
			Comparison: ideasv1.Comparison_builder{DidCount: proto.Int64(0)}.Build(), CountingStartTime: countingFrom,
			CookielessCount: proto.Int64(70), UsualStep: proto.Bool(false), HeldUp: proto.Bool(false),
		}.Build()}.Build()
	}
	yet := sharedideasv1.IdeaTest_builder{
		TestTime: on(2026, 12, 25), Verdict: sharedideasv1.Verdict_VERDICT_NOT_TESTABLE_YET.Enum(), VerdictTime: on(2026, 12, 25),
		AnswerTime: on(2027, 1, 19),
	}.Build()
	for _, c := range []struct {
		name string
		idea *ideasv1.Idea
		now  time.Time
		want *sharedideasv1.IdeaTest
	}{
		{"in a project's first weeks", idea(on(2027, 1, 5)), today, yet},
		{"on the last day of them", idea(on(2027, 1, 5)), on(2027, 1, 19).AsTime().Add(-time.Second), yet},
		{"after them", idea(on(2027, 1, 5)), on(2027, 1, 19).AsTime(), sharedideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: sharedideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(), VerdictTime: on(2026, 12, 25),
			DidCount: proto.Int64(0),
		}.Build()},
		{"where all visitors come without cookies", idea(nil), today, sharedideasv1.IdeaTest_builder{
			TestTime: on(2026, 12, 25), Verdict: sharedideasv1.Verdict_VERDICT_NOT_TESTABLE_HERE.Enum(), VerdictTime: on(2026, 12, 25),
		}.Build()},
	} {
		if got := ideaToRPC(c.idea, c.now).GetTest(); !proto.Equal(got, c.want) {
			t.Errorf("%s: assistants read\n%v\nwant\n%v", c.name, got, c.want)
		}
	}
}

// What an idea doesn't have is left out, so that nobody reads an empty name or a false as something said.
func TestIdeas(t *testing.T) {
	step := tested(ideasv1.Verdict_VERDICT_HOLDS_UP)
	step.SetUsualStep(true)
	step.SetEarlierComparison(ideasv1.Comparison_builder{DidCount: proto.Int64(80), ReachedShare: proto.Float64(0.5)}.Build())
	for _, c := range []struct {
		name string
		idea *ideasv1.Idea
		want *sharedideasv1.Idea
	}{
		{
			"with everything there is",
			ideasv1.Idea_builder{
				Id: proto.String("idea0000000000000006"), DisplayName: proto.String("The sign-up page"), Event: opens("/signup"),
				Outcome: reaches(does("signup")), CreateTime: on(2026, 10, 1), GoalId: proto.String("goal0000000000000001"),
				OutcomeGoalId: proto.String("goal0000000000000002"), Test: step,
			}.Build(),
			sharedideasv1.Idea_builder{
				Id: proto.String("idea0000000000000006"), DisplayName: proto.String("The sign-up page"), Event: opens("/signup"),
				Outcome: sharedideasv1.Outcome_OUTCOME_SAME_DAY_EVENT.Enum(), OutcomeEvent: does("signup"), GoalId: proto.String("goal0000000000000001"),
				Test: sharedideasv1.IdeaTest_builder{
					TestTime: on(2026, 12, 25), Verdict: sharedideasv1.Verdict_VERDICT_HOLDS_UP.Enum(), VerdictTime: on(2026, 11, 30),
					DidCount: proto.Int64(450), ReachedShare: proto.Float64(0.34), OthersReachedShare: proto.Float64(0.27),
					UsualStep: proto.Bool(true), LaterArrivalsOnly: proto.Bool(true),
				}.Build(),
			}.Build(),
		},
		{
			"that nobody named or tested, and that isn't a goal",
			ideasv1.Idea_builder{
				Id: proto.String("idea0000000000000012"), DisplayName: proto.String(""), Event: does("feedback_sent"), Outcome: comesBack(),
				CreateTime: on(2026, 12, 24), GoalId: proto.String(""), OutcomeGoalId: proto.String(""),
			}.Build(),
			sharedideasv1.Idea_builder{
				Id: proto.String("idea0000000000000012"), Event: does("feedback_sent"), Outcome: sharedideasv1.Outcome_OUTCOME_SECOND_WEEK_RETURN.Enum(),
			}.Build(),
		},
	} {
		if got := ideaToRPC(c.idea, today); !proto.Equal(got, c.want) {
			t.Errorf("an idea %s: assistants read\n%v\nwant\n%v", c.name, got, c.want)
		}
	}
}
