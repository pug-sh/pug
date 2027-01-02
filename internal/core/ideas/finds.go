package ideas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/goals"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// Searches returns what pug tried by itself: for coming back first, and then for the project's goals. Those without a search
// yet aren't among them. What it tried comes without what Get says beyond that, and first what the largest share of people did.
func (s *Service) Searches(ctx context.Context, projectID string) ([]*ideasv1.Search, error) {
	// All of it is of one moment. Else a search that is stored meanwhile would put what it found beside what the last one counted.
	tx, err := s.pg.Begin(ctx)
	if err == nil {
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, "set transaction isolation level repeatable read, read only")
	}
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("begin to read the searches of project %s: %w", projectID, err))
	}
	return NewService(tx, s.ch, goals.NewService(tx, s.ch)).searches(ctx, projectID)
}

func (s *Service) searches(ctx context.Context, projectID string) ([]*ideasv1.Search, error) {
	known, err := s.known(ctx, projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.reads.ListFinds(ctx, projectID)
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("list what pug tried in project %s: %w", projectID, err))
	}
	finds := map[string][]*ideasv1.Idea{} // by the outcome's key
	for _, row := range rows {
		find, err := decode(row)
		if err != nil {
			return nil, broken(ctx, err)
		}
		for _, c := range []*ideasv1.Comparison{find.GetTest().GetComparison(), find.GetTest().GetEarlierComparison(), find.GetTest().GetLaterComparison()} {
			brief(c)
		}
		known.link(find.Idea)
		finds[string(row.OutcomeKey)] = append(finds[string(row.OutcomeKey)], find.Idea)
	}
	own, err := s.saved(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var out []*ideasv1.Search
	for _, outcome := range outcomes(known.goals) {
		outcomeKey := key(projectID, outcomeWords(outcome))
		row, searched := known.searches[string(outcomeKey)]
		if !searched {
			continue
		}
		search := &ideasv1.Search{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.Result, search); err != nil {
			return nil, broken(ctx, fmt.Errorf("decode a search of project %s: %w", projectID, err))
		}
		search.SetOutcome(outcome)
		if goal := known.goalOf(outcome); goal != "" {
			search.SetOutcomeGoalId(goal)
		}
		search.SetSearchTime(timestamppb.New(row.SearchTime.Time))
		search.SetFinds(finds[string(outcomeKey)])
		// The counts alone are of 90 days for some and of a year for others.
		share := func(f *ideasv1.Idea) float64 {
			return float64(f.GetTest().GetDidCount()) / float64(max(1, f.GetTest().GetArrivalCount()))
		}
		slices.SortFunc(search.GetFinds(), func(a, b *ideasv1.Idea) int {
			return cmp.Or(cmp.Compare(share(b), share(a)), cmp.Compare(a.GetId(), b.GetId()))
		})
		tried := len(search.GetFinds())
		for _, idea := range own {
			if slices.Equal(outcomeWords(idea.GetOutcome()), outcomeWords(outcome)) {
				tried++
			}
		}
		search.SetTriedCount(int64(tried))
		out = append(out, search)
	}
	return out, nil
}

// brief takes out of a comparison what stands behind its verdict, which is most of its size.
func brief(c *ideasv1.Comparison) {
	if c != nil {
		c.SetMonths(nil)
		c.SetThirds(nil)
		c.SetSystems(nil)
	}
}

// Get returns one of the project's ideas, or something that pug tried. It returns ErrNotFound when there is no such.
func (s *Service) Get(ctx context.Context, projectID, id string) (*ideasv1.Idea, error) {
	row, err := s.reads.GetIdeaOrFind(ctx, dbread.GetIdeaOrFindParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("read idea %s: %w", id, err))
	}
	idea, err := decode(row)
	if err != nil {
		return nil, broken(ctx, err)
	}
	if !idea.GetOutcome().HasKind() {
		return nil, ErrNotFound
	}
	known, err := s.known(ctx, projectID)
	if err != nil {
		return nil, err
	}
	known.link(idea.Idea)
	return idea.Idea, nil
}

// known is what a project wants and tries, and what is known there of everything that people do.
type known struct {
	projectID string
	goals     []goals.Goal
	searches  map[string]dbread.IdeaSearch // the last one for each outcome, by its key
	holdsUp   map[string]bool              // by an outcome's key and the key of what holds up for it
	tries     map[string][]*ideasv1.Try    // by the idea, the newest first
}

func (s *Service) known(ctx context.Context, projectID string) (known, error) {
	k := known{projectID: projectID, searches: map[string]dbread.IdeaSearch{}, holdsUp: map[string]bool{}, tries: map[string][]*ideasv1.Try{}}
	var err error
	if k.goals, err = s.goals.List(ctx, projectID); err != nil {
		return known{}, err
	}
	searches, err := s.reads.ListIdeaSearches(ctx, projectID)
	if err != nil {
		return known{}, broken(ctx, fmt.Errorf("list the searches of project %s: %w", projectID, err))
	}
	for _, row := range searches {
		k.searches[string(row.OutcomeKey)] = row
	}
	holding, err := s.reads.ListWhatHoldsUp(ctx, projectID)
	if err != nil {
		return known{}, broken(ctx, fmt.Errorf("list what holds up in project %s: %w", projectID, err))
	}
	for _, row := range holding {
		event := &commonv1.EventFilter{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.Event, event); err != nil {
			return known{}, broken(ctx, fmt.Errorf("decode what holds up in project %s: %w", projectID, err))
		}
		k.holdsUp[string(row.OutcomeKey)+string(k.eventKey(event))] = true
	}
	tries, err := s.reads.ListTries(ctx, projectID)
	if err != nil {
		return known{}, broken(ctx, fmt.Errorf("list the tries of project %s: %w", projectID, err))
	}
	for _, row := range tries {
		try, err := tryOf(row)
		if err != nil {
			return known{}, broken(ctx, err)
		}
		k.tries[row.IdeaID] = append(k.tries[row.IdeaID], try)
	}
	return k, nil
}

// outcomes are what pug tries things for: coming back, and reaching each goal. Two goals can have the same event, and are one then.
func outcomes(wanted []goals.Goal) []*ideasv1.Outcome {
	out := []*ideasv1.Outcome{returning()}
	for _, g := range wanted {
		outcome := reaching(g)
		if !slices.ContainsFunc(out, func(o *ideasv1.Outcome) bool { return slices.Equal(outcomeWords(o), outcomeWords(outcome)) }) {
			out = append(out, outcome)
		}
	}
	return out
}

func returning() *ideasv1.Outcome {
	return ideasv1.Outcome_builder{SecondWeekReturn: &ideasv1.SecondWeekReturn{}}.Build()
}

func reaching(g goals.Goal) *ideasv1.Outcome {
	return ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: g.Event}.Build()}.Build()
}

// eventKey is the key of an event as pug writes it, so that it is the same however somebody wrote it.
func (k known) eventKey(event *commonv1.EventFilter) []byte {
	return key(k.projectID, words(canonical(event)))
}

// canonical is an event as pug writes it, when it is about a thing.
func canonical(event *commonv1.EventFilter) *commonv1.EventFilter {
	if t, ok := thingOf(event); ok {
		return t.event()
	}
	return event
}

// goalOf is the goal that has an outcome's event, and "" when none has.
func (k known) goalOf(outcome *ideasv1.Outcome) string {
	for _, g := range k.goals {
		if outcome.HasSameDayEvent() && same(g.Event, outcome.GetSameDayEvent().GetEvent()) {
			return g.ID
		}
	}
	return ""
}

// link says of an idea how the project tried it, which of its goals have the idea's event and its outcome's, for which most
// people had done this before they reached them, and for what else it holds up.
func (k known) link(idea *ideasv1.Idea) {
	idea.SetTries(k.tries[idea.GetId()])
	if goal := k.goalOf(idea.GetOutcome()); goal != "" {
		idea.SetOutcomeGoalId(goal)
	}
	event := k.eventKey(idea.GetEvent())
	own := outcomeWords(idea.GetOutcome())
	holdsUp := func(outcome *ideasv1.Outcome) bool {
		words := outcomeWords(outcome)
		return !slices.Equal(words, own) && k.holdsUp[string(key(k.projectID, words))+string(event)]
	}
	if holdsUp(returning()) {
		idea.SetHoldsUpForSecondWeekReturn(true)
	}
	var stepTo, holdsUpFor []string
	for _, g := range k.goals {
		if slices.Equal(k.eventKey(g.Event), event) && !idea.HasGoalId() {
			idea.SetGoalId(g.ID)
		}
		outcome := reaching(g)
		search := k.searches[string(key(k.projectID, outcomeWords(outcome)))]
		if slices.ContainsFunc(search.StepKeys, func(step []byte) bool { return slices.Equal(step, event) }) {
			stepTo = append(stepTo, g.ID)
		}
		if holdsUp(outcome) {
			holdsUpFor = append(holdsUpFor, g.ID)
		}
	}
	idea.SetStepToGoalIds(stepTo)
	idea.SetHoldsUpForGoalIds(holdsUpFor)
}
