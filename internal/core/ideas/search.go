package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/deps/postgres"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	// lately is how long ago somebody did something at most for a search to try it. What nobody does any more nobody can be
	// asked to do.
	lately = 30 * day
	// betweenSearches is how many midnights pass from one search for an outcome to the next, less one.
	betweenSearches = 6 * day
)

// search tries for an outcome what people did, and stores what that says of each thing. now is by the project's clock. When
// anything can't be read or stored it returns the error, which has been logged, and what the last search found stays as it
// was. So it does when another search was stored meanwhile.
func (s *Service) search(ctx context.Context, projectID string, outcome *ideasv1.Outcome, now time.Time) error {
	before, err := s.before(ctx, projectID, outcome)
	if err != nil {
		return broken(ctx, err)
	}
	reading := insights.StopInTime(ctx) // so what was found can still be stored
	p, err := s.periods(reading, projectID, outcome, now)
	if err != nil {
		return err
	}
	q, err := askWho(projectID, outcome, p.year)
	if err != nil {
		return broken(ctx, err)
	}
	who, err := s.count(reading, q)
	if err != nil {
		return err
	}
	found, err := s.candidates(reading, q)
	if err != nil {
		return err
	}
	possible, theirs := could(found, who, p.year.until.Add(-lately), outcome, before.own)
	trials, finds, err := before.try(choose(possible, theirs, before.tried, fewestTry), now)
	if err != nil {
		return broken(ctx, err)
	}
	s.lookTwice(reading, projectID, trials, p)
	hasAnswer := false
	for i, t := range trials {
		if t.err != nil {
			return t.err
		}
		test := t.result(p.counting, now)
		hasAnswer = hasAnswer || answered(test.GetVerdict())
		if finds[i].Test, err = protojson.Marshal(test); err != nil {
			return broken(ctx, fmt.Errorf("encode the test of something that pug tried: %w", err))
		}
	}

	comesBack := outcome.HasSecondWeekReturn()
	result := ideasv1.Search_builder{ArrivalCount: new(int64(who.came.n())), CookielessCount: &who.cookieless}.Build()
	if !p.counting.IsZero() {
		result.SetCountingStartTime(timestamppb.New(p.counting))
	}
	if !hasAnswer {
		needed := firstAnswer(who.came, choose(possible, theirs, before.tried, 0), comesBack) // what it will try once more have come
		if at := p.year.pace(who).when(needed, comesBack); needed > who.came.n() && !at.IsZero() {
			result.SetNeededArrivalCount(roundUp(needed))
			result.SetExpectedTime(timestamppb.New(at))
		}
	}
	data, err := protojson.Marshal(result)
	if err != nil {
		return broken(ctx, fmt.Errorf("encode a search: %w", err))
	}
	search := dbwrite.SaveSearchParams{
		ProjectID: projectID, OutcomeKey: before.outcomeKey, Result: data, SearchTime: postgres.NewTimestamptz(now), LastSearchTime: before.last,
		StepKeys: [][]byte{}, // nil would be null
	}
	if reached := who.came.reached; reached >= fewestReached {
		for _, c := range found {
			if 2*c.did.reached >= reached {
				search.StepKeys = append(search.StepKeys, key(projectID, words(c.event())))
			}
		}
	}
	err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		writes := s.writes.WithTx(tx)
		if err := writes.LockProjectForIdeas(ctx, projectID); err != nil {
			return err
		}
		if saved, err := writes.SaveSearch(ctx, search); err != nil || saved == 0 {
			return err
		}
		for _, find := range finds {
			if err := writes.SaveFind(ctx, find); err != nil {
				return err
			}
		}
		return writes.ForgetOldFinds(ctx, dbwrite.ForgetOldFindsParams{
			ProjectID: projectID, OutcomeKey: before.outcomeKey, TriedBefore: postgres.NewTimestamptz(now.Add(-longest)),
		})
	})
	if err != nil {
		return broken(ctx, fmt.Errorf("store a search of project %s: %w", projectID, err))
	}
	return nil
}

// pace is how fast people came in a window.
func (w window) pace(who counted) pace {
	p := pace{since: who.first}
	if days := w.until.Sub(who.first).Hours() / 24; days > 0 {
		p.perDay = who.came.n() / days
	}
	return p
}

// before is what there is about an outcome when a search for it begins.
type before struct {
	projectID  string
	outcome    []byte // as stored
	outcomeKey []byte
	last       pgtype.Timestamptz     // when the last search ran
	ideas      map[string]dbread.Idea // everything that was ever tried for it, by its key
	own        []stored               // what the project has as ideas
	tried      []thing                // by earlier searches
}

func (s *Service) before(ctx context.Context, projectID string, outcome *ideasv1.Outcome) (before, error) {
	b := before{projectID: projectID, outcomeKey: key(projectID, outcomeWords(outcome)), ideas: map[string]dbread.Idea{}}
	searches, err := s.reads.ListIdeaSearches(ctx, projectID)
	if err != nil {
		return before{}, fmt.Errorf("list the searches of project %s: %w", projectID, err)
	}
	for _, search := range searches {
		if slices.Equal(search.OutcomeKey, b.outcomeKey) {
			b.last = search.SearchTime
		}
	}
	rows, err := s.reads.ListIdeasOfOutcome(ctx, dbread.ListIdeasOfOutcomeParams{ProjectID: projectID, OutcomeKey: b.outcomeKey})
	if err != nil {
		return before{}, fmt.Errorf("list what was tried in project %s: %w", projectID, err)
	}
	for _, row := range rows {
		b.ideas[string(row.EventKey)] = row
		if row.Event == nil {
			continue // somebody deleted it
		}
		b.outcome = row.Outcome // ideas about the same outcome have equal ones
		idea, err := decode(row)
		if err != nil {
			return before{}, err
		}
		if !row.DeleteTime.Valid {
			b.own = append(b.own, idea)
		} else if t, ok := thingOf(idea.GetEvent()); ok {
			b.tried = append(b.tried, t)
		}
	}
	if b.outcome == nil {
		b.outcome, err = encode(outcome, "outcome")
	}
	return b, err
}

// try has a trial of each thing and, without its test, what is to be stored of it. What was tried before goes on from there,
// also what somebody had as an idea and deleted. All that is new counts as tried at once.
func (b before) try(things []candidate, now time.Time) ([]*trial, []dbwrite.SaveFindParams, error) {
	rows := make([]dbread.Idea, len(things))
	count := len(b.ideas)
	for i, one := range things {
		event := one.event()
		eventKey := key(b.projectID, words(event))
		data, err := encode(event, "event")
		if err != nil {
			return nil, nil, err
		}
		row, known := b.ideas[string(eventKey)]
		if !known {
			count++
			row = dbread.Idea{ID: xid.New().String(), EventKey: eventKey, CreateTime: postgres.NewTimestamptz(now)}
		}
		row.Event, row.Outcome = data, b.outcome
		rows[i] = row
	}
	trials, finds := make([]*trial, len(rows)), make([]dbwrite.SaveFindParams, len(rows))
	for i, row := range rows {
		if row.TriedCount == 0 {
			row.TriedCount = int32(count)
		}
		idea, err := decode(row)
		if err != nil {
			return nil, nil, err
		}
		trials[i] = &trial{stored: idea, byPug: true}
		finds[i] = dbwrite.SaveFindParams{
			ID: row.ID, ProjectID: b.projectID, Event: row.Event, Outcome: row.Outcome, EventKey: row.EventKey, OutcomeKey: b.outcomeKey,
			TriedCount: row.TriedCount, SearchTime: postgres.NewTimestamptz(now),
		}
	}
	return trials, finds, nil
}

// hunt is a search that is due.
type hunt struct {
	projectID string
	timezone  string    // the project's, as the pass listed it
	now       time.Time // by the project's clock
	outcome   *ideasv1.Outcome
	last      time.Time // when it last ran, zero when it never did
	inVain    bool      // a pass has tried to since
}

// SearchPass has pug look by itself what people do before they come back, and before they reach each of their project's goals.
// Each live project has a search for each of these once a week, in the first pass after its midnight, and a new goal in the
// next pass. Those without a search yet come first, then the longest ago, and those that a pass has tried in vain after all
// others. What it can't start 10 minutes before ctx's deadline waits for the next pass.
//
// It returns an error when not one search worked, unless their projects were only too big for a query. works says whether the
// job is known to search after this pass: a search worked or a project was too big for one, or there was none to run, not even
// one that was tried in vain earlier that day. The others have nothing due for days, so a project that is too big can be all
// there is to go by.
func (s *Service) SearchPass(ctx context.Context, now time.Time) (works bool, err error) {
	due, n, err := s.searchesDue(ctx, now)
	if err != nil {
		return false, err
	}
	for _, h := range due {
		if isLate(ctx) {
			n.left++
			continue
		}
		err := s.attemptSearch(ctx, h)
		if stop := stoppedBy(ctx, err); stop != nil {
			return false, stop
		}
		n.add(err)
	}
	slog.InfoContext(ctx, "looked for ideas", slog.Int("searched", n.worked), slog.Int("failed", n.failed), slog.Int("left", n.left))
	if n.worked == 0 && n.failed > n.tooBig {
		return false, broken(ctx, fmt.Errorf("none of %d searches worked", n.failed))
	}
	return n.worked+n.tooBig > 0 || len(due) == 0, nil
}

// attemptSearch marks a search and then runs it. A stored search takes the mark away, so it stays on one that can't be run, also
// when that brings the whole pass down, and the next one tries it last. It returns ErrNotFound when the search isn't to be run
// in this pass any more.
func (s *Service) attemptSearch(ctx context.Context, h hunt) error {
	marked, err := s.writes.MarkSearchAttempted(ctx, dbwrite.MarkSearchAttemptedParams{
		ProjectID: h.projectID, OutcomeKey: key(h.projectID, outcomeWords(h.outcome)), AttemptTime: postgres.NewTimestamptz(h.now),
		ReportingTimezone: h.timezone, SearchedBefore: postgres.NewTimestamptz(midnight(h.now, betweenSearches)),
		Midnight: postgres.NewTimestamptz(midnight(h.now, 0)),
	})
	if err != nil {
		return broken(ctx, fmt.Errorf("mark the next search: %w", err))
	}
	if marked == 0 {
		return ErrNotFound
	}
	return s.search(ctx, h.projectID, h.outcome, h.now)
}

// searchesDue returns the searches that are due, in the order of their turns. Those that were tried in vain today are among them,
// and attemptSearch leaves them. Projects whose goals can't be read have failed already. A project that was made today has no day
// to look at.
func (s *Service) searchesDue(ctx context.Context, now time.Time) (due []hunt, n tally, err error) {
	projects, err := s.reads.ListLiveProjectTimezones(ctx)
	if err != nil {
		return nil, tally{}, broken(ctx, fmt.Errorf("list the projects to search: %w", err))
	}
	rows, err := s.reads.ListSearchTimes(ctx)
	if err != nil {
		return nil, tally{}, broken(ctx, fmt.Errorf("list the last searches: %w", err))
	}
	searched := map[string]dbread.ListSearchTimesRow{} // by the outcome's key, which is another one in each project
	for _, row := range rows {
		searched[string(row.OutcomeKey)] = row
	}
	for _, p := range projects {
		clock := byClock(ctx, p.ID, p.ReportingTimezone, now)
		if !p.CreateTime.Time.Before(midnight(clock, 0)) {
			continue
		}
		goals, err := s.goals.List(ctx, p.ID)
		if err != nil {
			n.add(err)
			continue
		}
		for _, outcome := range outcomes(goals) {
			last := searched[string(key(p.ID, outcomeWords(outcome)))] // without any time for what was never searched for
			if at := last.SearchTime.Time; at.Before(midnight(clock, betweenSearches)) {
				due = append(due, hunt{
					projectID: p.ID, timezone: p.ReportingTimezone, now: clock, outcome: outcome, last: at, inVain: last.AttemptTime.Valid,
				})
			}
		}
	}
	slices.SortStableFunc(due, func(a, b hunt) int {
		if a.inVain != b.inVain {
			if b.inVain {
				return -1
			}
			return 1
		}
		return a.last.Compare(b.last)
	})
	return due, n, nil
}

// ForgetGoals takes out what pug tried for goals that their projects no longer have, since a goal's filters can name a person. The
// job does it in every run, also in one that searches nothing. It goes on past a project where it fails, and returns that error.
func (s *Service) ForgetGoals(ctx context.Context) error {
	rows, err := s.reads.ListSearchTimes(ctx)
	if err != nil {
		return broken(ctx, fmt.Errorf("list the last searches: %w", err))
	}
	searched := map[string]bool{}
	for _, row := range rows {
		searched[row.ProjectID] = true
	}
	var failed []error
	for _, projectID := range slices.Sorted(maps.Keys(searched)) {
		goals, err := s.goals.List(ctx, projectID)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		var keys [][]byte
		for _, outcome := range outcomes(goals) {
			keys = append(keys, key(projectID, outcomeWords(outcome)))
		}
		if err := s.writes.ForgetOutcomes(ctx, dbwrite.ForgetOutcomesParams{ProjectID: projectID, OutcomeKeys: keys}); err != nil {
			failed = append(failed, broken(ctx, fmt.Errorf("forget the goals that project %s no longer has: %w", projectID, err)))
		}
	}
	return errors.Join(failed...)
}
