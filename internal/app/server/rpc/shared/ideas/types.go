package ideas

import (
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreideas "github.com/pug-sh/pug/internal/core/ideas"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	sharedideasv1 "github.com/pug-sh/pug/internal/gen/proto/shared/ideas/v1"
)

// ideaToRPC returns an idea as assistants read it at now. What the idea doesn't have is left out, or they would take an empty
// name or a false for something that was said.
func ideaToRPC(idea *ideasv1.Idea, now time.Time) *sharedideasv1.Idea {
	out := sharedideasv1.Idea_builder{
		Id:          proto.String(idea.GetId()),
		DisplayName: proto.ValueOrNil(idea.GetDisplayName() != "", idea.GetDisplayName),
		Event:       idea.GetEvent(),
		GoalId:      proto.ValueOrNil(idea.GetGoalId() != "", idea.GetGoalId),
		Test:        testToRPC(idea, now),
	}
	switch outcome := idea.GetOutcome(); outcome.WhichKind() {
	case ideasv1.Outcome_SecondWeekReturn_case:
		out.Outcome = sharedideasv1.Outcome_OUTCOME_SECOND_WEEK_RETURN.Enum()
	case ideasv1.Outcome_SameDayEvent_case:
		out.Outcome = sharedideasv1.Outcome_OUTCOME_SAME_DAY_EVENT.Enum()
		out.OutcomeEvent = outcome.GetSameDayEvent().GetEvent()
	case ideasv1.Outcome_Kind_not_set_case: // one that only a newer version knows
	}
	return out.Build()
}

// testToRPC returns what an idea's test found, or nil before there is one. It has only the numbers that mean something beside
// its verdict, since the others would read like an answer.
func testToRPC(idea *ideasv1.Idea, now time.Time) *sharedideasv1.IdeaTest {
	if !idea.HasTest() {
		return nil
	}
	test := idea.GetTest()
	out := sharedideasv1.IdeaTest_builder{
		TestTime:          test.GetTestTime(),
		VerdictTime:       test.GetComparisonTime(),
		UsualStep:         proto.ValueOrNil(test.GetUsualStep(), test.GetUsualStep),
		LaterArrivalsOnly: proto.ValueOrNil(test.HasEarlierComparison(), test.HasEarlierComparison),
	}
	switch obstacle, until := coreideas.ObstacleTo(idea, now); obstacle {
	case coreideas.TooNew:
		out.Verdict = sharedideasv1.Verdict_VERDICT_NOT_TESTABLE_YET.Enum()
		out.AnswerTime = timestamppb.New(until)
		return out.Build()
	case coreideas.NoCookies:
		out.Verdict = sharedideasv1.Verdict_VERDICT_NOT_TESTABLE_HERE.Enum()
		return out.Build()
	case coreideas.NoObstacle:
	}
	verdict, compares := verdictToRPC(test.GetVerdict())
	numbers := test.GetComparison()
	out.Verdict = &verdict
	out.DidCount = proto.ValueOrNil(numbers.HasDidCount(), numbers.GetDidCount)
	if compares {
		out.ReachedShare = proto.ValueOrNil(numbers.HasReachedShare(), numbers.GetReachedShare)
		out.OthersReachedShare = proto.ValueOrNil(numbers.HasOthersReachedShare(), numbers.GetOthersReachedShare)
	}
	if verdict == sharedideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE {
		out.NeededCount = proto.ValueOrNil(numbers.HasNeededCount(), numbers.GetNeededCount)
		out.AnswerTime = numbers.GetExpectedTime()
	}
	return out.Build()
}

// verdictToRPC returns a verdict by its shared name, and whether it is about the difference between the two shares.
func verdictToRPC(v ideasv1.Verdict) (verdict sharedideasv1.Verdict, compares bool) {
	switch v {
	case ideasv1.Verdict_VERDICT_HOLDS_UP:
		return sharedideasv1.Verdict_VERDICT_HOLDS_UP, true
	case ideasv1.Verdict_VERDICT_ONLY_KEEN:
		return sharedideasv1.Verdict_VERDICT_ONLY_KEEN, true
	case ideasv1.Verdict_VERDICT_NO_DIFFERENCE:
		return sharedideasv1.Verdict_VERDICT_NO_DIFFERENCE, true
	case ideasv1.Verdict_VERDICT_OTHER_WAY:
		return sharedideasv1.Verdict_VERDICT_OTHER_WAY, true
	case ideasv1.Verdict_VERDICT_NOT_THROUGHOUT:
		return sharedideasv1.Verdict_VERDICT_NOT_THROUGHOUT, true
	case ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP:
		return sharedideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP, true
	case ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY:
		return sharedideasv1.Verdict_VERDICT_ALMOST_EVERYBODY, false
	case ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE:
		return sharedideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, false
	case ideasv1.Verdict_VERDICT_CANNOT_TELL:
		return sharedideasv1.Verdict_VERDICT_CANNOT_TELL, false
	case ideasv1.Verdict_VERDICT_UNSPECIFIED:
	}
	return sharedideasv1.Verdict_VERDICT_UNSPECIFIED, false // one that only a newer version knows
}
