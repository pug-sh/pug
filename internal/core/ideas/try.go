package ideas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/postgres"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	// beforeTry is how long before a try those came whom pug sets beside those who came since.
	beforeTry = 28 * day
	// soonest is how long a try runs before pug says that more people do it. Weekends are in any week, and a day says little.
	soonest = 7 * day
	// nightsUntilSure is on how many nights in a row pug has to say that a try doesn't help, or that it can't tell, until that
	// ends it. If the first such night did, pug would give up on 1 in 10 of what does help.
	nightsUntilSure = 14
	// mostSources is how many systems, each with a source, a try looks at: those from where most people came before. Where there
	// are more, somebody makes them up.
	mostSources = 1000
)

// StartTry notes that the project tries to get more people to do what an idea says, from now on. Something that pug tried by
// itself becomes the project's idea, written down by customerID. replaced is the try that ends with that, if any: the one that
// whoever asks has seen running for the same outcome with another idea. While the idea is being tried already, nothing changes. It
// returns ErrNotFound when there is no such idea, ErrTryRunning when another try runs than replaced, ErrLimit as Create does, and
// the error of a read that failed, such as an *insights.LimitError. Then nothing has begun and nothing has ended.
func (s *Service) StartTry(ctx context.Context, projectID, timezone, customerID, id, replaced string, now time.Time) (*ideasv1.Idea, error) {
	failed := func(err error) error {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTryRunning) || errors.Is(err, ErrLimit) {
			return err
		}
		return broken(ctx, fmt.Errorf("start a try of idea %s: %w", id, err))
	}
	// Whoever has seen another try running can get another answer.
	return s.testing.once(ctx, "try "+projectID+"/"+id+"/"+replaced, func() (*ideasv1.Idea, error) {
		idea, err := s.Get(ctx, projectID, id)
		if err != nil || isTried(idea) {
			return idea, err
		}
		if _, err := otherTry(ctx, s.reads, projectID, id, replaced); err != nil { // before pug counts, so that a no comes at once
			return nil, failed(err)
		}
		try, err := s.begin(ctx, projectID, idea, byClock(ctx, projectID, timezone, now))
		if err != nil {
			return nil, err
		}
		state, err := protojson.Marshal(try)
		if err != nil {
			return nil, broken(ctx, fmt.Errorf("encode a try of idea %s: %w", id, err))
		}
		known, err := s.known(ctx, projectID) // first, so that nothing can fail once the try is stored
		if err != nil {
			return nil, err
		}
		var tried stored
		err = pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
			writes := s.writes.WithTx(tx)
			if err := writes.LockProjectForIdeas(ctx, projectID); err != nil {
				return err
			}
			row, err := s.takeUp(ctx, tx, projectID, customerID, id)
			if err != nil {
				return err
			}
			other, err := otherTry(ctx, s.reads.WithTx(tx), projectID, id, replaced) // again, now that nobody else can begin one
			if err != nil {
				return err
			}
			if other.ID != "" {
				if err := writes.EndTry(ctx, dbwrite.EndTryParams{
					ProjectID: projectID, IdeaID: other.IdeaID, ID: other.ID, EndTime: postgres.NewTimestamptz(now),
				}); err != nil {
					return err
				}
			}
			if err := writes.CreateTry(ctx, dbwrite.CreateTryParams{
				ID: xid.New().String(), ProjectID: projectID, IdeaID: id, OutcomeKey: row.OutcomeKey, State: state, StartTime: postgres.NewTimestamptz(now),
			}); err != nil {
				return err
			}
			if tried, err = decode(row); err != nil {
				return err
			}
			// In here, so that nothing is stored when they can't be read.
			known.tries, err = triesOf(ctx, s.reads.WithTx(tx), projectID, id)
			return err
		})
		if err != nil {
			return nil, failed(err)
		}
		known.link(tried.Idea)
		return tried.Idea, nil
	})
}

// otherTry is the try that has to end before one of an idea can begin: the one that runs for the same outcome with another idea. It
// is empty when none does, and there is an ErrTryRunning when it isn't replaced, the one that somebody agreed to end.
func otherTry(ctx context.Context, reads *dbread.Queries, projectID, id, replaced string) (dbread.GetOtherTryRow, error) {
	other, err := reads.GetOtherTry(ctx, dbread.GetOtherTryParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return other, nil
	}
	if err == nil && other.ID != replaced {
		err = ErrTryRunning
	}
	return other, err
}

// takeUp returns an idea that is the project's own from now on, if it wasn't yet, and that nobody deletes before tx has ended.
// Whoever calls it holds the project's lock.
func (s *Service) takeUp(ctx context.Context, tx pgx.Tx, projectID, customerID, id string) (dbread.Idea, error) {
	writes := s.writes.WithTx(tx)
	row, err := writes.LockIdeaOrFind(ctx, dbwrite.LockIdeaOrFindParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbread.Idea{}, ErrNotFound // somebody deleted it meanwhile
	}
	if err != nil || !row.DeleteTime.Valid {
		return dbread.Idea(row), err
	}
	n, err := s.reads.WithTx(tx).CountIdeas(ctx, dbread.CountIdeasParams{ProjectID: projectID, OutcomeKey: row.OutcomeKey})
	if err != nil {
		return dbread.Idea{}, err
	}
	if n.Kept >= MaxPerProject {
		return dbread.Idea{}, ErrLimit
	}
	taken, err := writes.RestoreIdea(ctx, dbwrite.RestoreIdeaParams{
		ProjectID: projectID, ID: id, Event: row.Event, Outcome: row.Outcome, CreatedBy: postgres.NewText(customerID),
	})
	return dbread.Idea(taken), err
}

// StopTry ends a try of an idea. What it said so far stays with the idea. When that one has ended already, nothing changes, also
// when somebody has begun another one since. It returns ErrNotFound when there is no such idea.
func (s *Service) StopTry(ctx context.Context, projectID, id, tryID string, now time.Time) (*ideasv1.Idea, error) {
	err := s.writes.EndTry(ctx, dbwrite.EndTryParams{ProjectID: projectID, IdeaID: id, ID: tryID, EndTime: postgres.NewTimestamptz(now)})
	if err != nil {
		return nil, broken(ctx, fmt.Errorf("stop try %s: %w", tryID, err))
	}
	return s.Get(ctx, projectID, id)
}

// isTried is whether a try of an idea runs. That needn't be the newest: another can have begun and ended while pug still counted for
// this one.
func isTried(idea *ideasv1.Idea) bool {
	return slices.ContainsFunc(idea.GetTries(), func(try *ideasv1.Try) bool { return !try.HasEndTime() })
}

// triesOf reads the tries of some of the project's ideas, by the idea, the newest first.
func triesOf(ctx context.Context, reads *dbread.Queries, projectID string, ids ...string) (map[string][]*ideasv1.Try, error) {
	rows, err := reads.ListTries(ctx, dbread.ListTriesParams{ProjectID: projectID, IdeaIds: ids})
	if err != nil {
		return nil, fmt.Errorf("list tries of project %s: %w", projectID, err)
	}
	out := map[string][]*ideasv1.Try{}
	for _, row := range rows {
		try, err := tryOf(row)
		if err != nil {
			return nil, err
		}
		out[row.IdeaID] = append(out[row.IdeaID], try)
	}
	return out, nil
}

// tryOf is a try as it is returned.
func tryOf(row dbread.IdeaTry) (*ideasv1.Try, error) {
	try := &ideasv1.Try{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(row.State, try); err != nil {
		return nil, fmt.Errorf("decode try %s: %w", row.ID, err)
	}
	try.SetId(row.ID)
	try.SetStartTime(timestamppb.New(row.StartTime.Time))
	if row.EndTime.Valid {
		try.SetEndTime(timestamppb.New(row.EndTime.Time))
	}
	return try, nil
}

// begin is a try of an idea that begins now, which is by the project's clock: how many came in the weeks before and how many
// of them did it, and when pug can probably say whether it helps.
func (s *Service) begin(ctx context.Context, projectID string, idea *ideasv1.Idea, now time.Time) (*ideasv1.Try, error) {
	reading := insights.StopInTime(ctx) // so that the try can still be stored
	p, err := s.periods(reading, projectID, idea.GetOutcome(), now)
	if err != nil {
		return nil, err
	}
	n := night{start: now, now: now, comesBack: idea.GetOutcome().HasSecondWeekReturn(), seen: now}
	if err := s.turnouts(reading, projectID, idea, p.counting, &n); err != nil {
		return nil, err
	}
	err = s.read(reading, projectID, []stored{{Idea: idea, tries: 1}}, p.recent, func(c crowd, _ counted) {
		n.says = look(c, n.asks(), p.recent.until).everybody
	})
	if err != nil {
		return nil, err
	}
	return n.first(), nil
}

// follow is a try after a look at those who came since it began. was is what it was before, and now is by the project's clock.
func (s *Service) follow(ctx context.Context, projectID string, idea *ideasv1.Idea, was followed, now time.Time) (followed, error) {
	reading := insights.StopInTime(ctx) // so that what it says can still be stored
	p, err := s.periods(reading, projectID, idea.GetOutcome(), now)
	if err != nil {
		return followed{}, err
	}
	n := night{
		start: was.GetStartTime().AsTime().In(now.Location()), now: now, comesBack: idea.GetOutcome().HasSecondWeekReturn(), seen: p.recent.until,
	}
	if err := s.turnouts(reading, projectID, idea, p.counting, &n); err != nil {
		return followed{}, err
	}
	// People are read by whole days. Who came before it began on its first day is left out after that.
	since := window{latest(midnight(n.start, 0), p.counting), p.recent.until}
	if !since.from.Before(since.until) {
		return n.after(was), nil
	}
	err = s.read(reading, projectID, []stored{{Idea: idea, tries: 1}}, since, func(c crowd, _ counted) {
		n.says = look(c, n.asks(), since.until).later
	})
	if err != nil {
		return followed{}, err
	}
	return n.after(was), nil
}

// followed is a try as it is stored. endingNights is on how many nights in a row pug has said by now what ends it after two weeks.
type followed struct {
	*ideasv1.Try
	endingNights int32
}

// isOver is whether a try that began at start has run for as long as pug follows one.
func isOver(start, now time.Time) bool { return !now.Before(start.Add(longest)) }

// giveUp says of a try that nobody can tell whether it helps, and no more how many people or how long that would take.
func (f followed) giveUp() {
	f.SetResult(ideasv1.TryResult_TRY_RESULT_CANNOT_TELL)
	if c := f.GetComparison(); c != nil {
		c.ClearNeededCount()
		c.ClearExpectedTime()
	}
}

// night is what pug knows of a try one night, or as it begins.
type night struct {
	start, now    time.Time // by the project's clock
	comesBack     bool      // the outcome is coming back
	from, until   time.Time // when those came who are in days and sources
	days, sources []turnout
	people        float64   // how many did it since, each counted once
	says          finding   // of those who came since it began, or, as it begins, of those who came lately
	seen          time.Time // until when those came since it began whom says is about
}

// asks is what a test asks about a try. It is one idea by itself, and is looked at night after night.
func (n night) asks() asked {
	return asked{tries: 1, again: true, comesBack: n.comesBack, written: n.start}
}

// What a row of turnouts is about, by which of the day and the system it isn't grouped by. The one about everybody is by neither.
const (
	ofDay    = 0b01
	ofSource = 0b10
)

// turnouts reads who came in the weeks before a try began and since, and who of them did it. New people count from counting on,
// and once their first day is over. Where it is new, the weeks before begin with it.
func (s *Service) turnouts(ctx context.Context, projectID string, idea *ideasv1.Idea, counting time.Time, n *night) error {
	n.from, n.until = midnight(n.start, beforeTry), midnight(n.now, 0)
	if n.comesBack {
		n.from, n.until = latest(n.from, counting), midnight(n.now, day)
	}
	if !n.from.Before(n.until) {
		return nil
	}
	q, err := ask(projectID, []stored{{Idea: idea}}, window{n.from, n.until})
	if err != nil {
		return broken(ctx, err)
	}
	possible, err := s.possibleFrom(ctx, q, idea.GetEvent().GetKind(), window{n.from, midnight(n.start, 0)})
	if err != nil {
		return err
	}
	n.from = latest(n.from, possible)
	start := n.start.UnixMilli()
	query := q.query().
		With("turnout", chq.NewQuery().
			Select("person", "os", "channel", "bitTest(did, 0) AS does").
			SelectExpr("came >= ? AS since", start).
			SelectExpr("toInt64(toDate(fromUnixTimestamp64Milli(came), ?)) AS local_day", q.zone().String()).
			From("arrivals").
			Where(
				chq.Gte("came", n.from.UnixMilli()),
				// Who came before it began on its first day belongs to neither.
				chq.Or(chq.Lt("came", midnight(n.start, 0).UnixMilli()), chq.Gte("came", start)),
			)).
		Select("toUInt8(grouping(local_day, os)) AS part",
			"countIf(NOT since) AS came_before", "countIf(NOT since AND does)", "countIf(since)", "countIf(since AND does)",
			"uniqExactIf(person, since AND does)").
		From("turnout").
		GroupBy("GROUPING SETS ((local_day), (os, channel), ())").
		OrderBy("part", "came_before DESC", "os", "channel").
		LimitBy(mostSources, "part").
		WithStandardGrouping()
	return s.each(ctx, "how many do it", projectID, query, func(rows driver.Rows) error {
		var (
			part                                               uint8
			cameBefore, didBefore, cameSince, didSince, people uint64
		)
		if err := rows.Scan(&part, &cameBefore, &didBefore, &cameSince, &didSince, &people); err != nil {
			return err
		}
		t := turnout{headcount{float64(cameBefore), float64(didBefore)}, headcount{float64(cameSince), float64(didSince)}}
		switch part {
		case ofDay:
			n.days = append(n.days, t)
		case ofSource:
			n.sources = append(n.sources, t)
		default:
			n.people = float64(people)
		}
		return nil
	})
}

// possibleFrom is from when on people could do something that is new in the weeks before a try: the hour by which 1 in 10 of those
// who did it in them had. That isn't the first of them, since somebody always tries it out before, and some clocks are slow. It is
// zero when nobody did it, when they took no more than a quarter of the time, as with anything that was always there, and when that
// was on the last day. Then it came with the try, and too few came since to compare with.
func (s *Service) possibleFrom(ctx context.Context, q question, kind string, w window) (time.Time, error) {
	query := profiles.WithIdentityUnion(chq.NewQuery(), q.projectID).
		With("done", q.scan(w.from, w.until, kind).Where(q.did[0])).
		With("firsts", chq.NewQuery().Select("min(at) AS did_at").From("done").GroupBy("person", "day")).
		Select("quantileExact(0.1)(did_at)").
		From("firsts")
	var tenth int64
	err := s.each(ctx, "from when on they could do it", q.projectID, query, func(rows driver.Rows) error { return rows.Scan(&tenth) })
	from := time.UnixMilli(tenth)
	if err != nil || from.Sub(w.from) <= w.until.Sub(w.from)/4 || w.until.Sub(from) < day {
		return time.Time{}, err
	}
	return from.Truncate(time.Hour), nil
}

func (h headcount) count() *ideasv1.TryCount {
	return ideasv1.TryCount_builder{ArrivalCount: new(int64(h.came)), DidCount: new(int64(h.did))}.Build()
}

// first is a try as it begins.
func (n night) first() *ideasv1.Try {
	c := ideasv1.Comparison_builder{DidCount: new(int64(0))}.Build()
	n.expect(c, roundUp(n.says.takes(n.half())), false)
	return ideasv1.Try_builder{
		Before: total(n.days).before.count(), Since: headcount{}.count(), MoreDoIt: new(false),
		Verdict: ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE.Enum(), Comparison: c,
	}.Build()
}

// after is a try after a night, by what it was before.
func (n night) after(was followed) followed {
	verdict, c := n.says.verdict, n.says.comparison
	if c == nil { // nobody counts yet
		verdict, c = ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, ideasv1.Comparison_builder{DidCount: new(int64(0))}.Build()
	}
	brief(c)
	most := c.GetNeededCount() // that an answer takes, as for an idea
	c.ClearNeededCount()
	c.ClearExpectedTime()
	came := total(n.days)
	before, more := came.before.count(), n.until.Sub(n.start) >= soonest && moreDoIt(n.days, n.sources, n.people, was.GetMoreDoIt())
	if came.before.came == 0 { // their events can be deleted by now
		before, more = was.GetBefore(), was.GetMoreDoIt()
	}
	try := followed{Try: ideasv1.Try_builder{Before: before, Since: came.since.count(), MoreDoIt: &more, Verdict: &verdict, Comparison: c}.Build()}

	end := endsWith(verdict)
	switch {
	case verdict == ideasv1.Verdict_VERDICT_HOLDS_UP && more:
		try.SetResult(ideasv1.TryResult_TRY_RESULT_WORKS)
	case end != ideasv1.TryResult_TRY_RESULT_UNSPECIFIED:
		try.endingNights = was.endingNights + 1
		if left := nightsUntilSure - try.endingNights; left > 0 {
			c.SetExpectedTime(timestamppb.New(midnight(n.now, -time.Duration(left)*day)))
		} else {
			try.SetResult(end)
		}
	case verdict == ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE:
		needed := was.GetComparison().GetNeededCount() // while too few came since to know better
		if n.says.enough || needed == 0 {
			needed = roundUp(n.says.takes(n.half()))
		}
		if needed <= c.GetDidCount() { // an answer was as likely as not by now, and there is none
			needed = most
		}
		n.expect(c, needed, more)
	}
	if !try.HasResult() && isOver(n.start, n.now) {
		try.giveUp()
	}
	return try
}

// endsWith is what comes of a try when those who came since it began have had this verdict for two weeks. It is unspecified when
// the try goes on.
func endsWith(v ideasv1.Verdict) ideasv1.TryResult {
	switch v {
	case ideasv1.Verdict_VERDICT_ONLY_KEEN, ideasv1.Verdict_VERDICT_NO_DIFFERENCE, ideasv1.Verdict_VERDICT_OTHER_WAY:
		return ideasv1.TryResult_TRY_RESULT_DID_NOT_HELP
	case ideasv1.Verdict_VERDICT_CANNOT_TELL, ideasv1.Verdict_VERDICT_ALMOST_EVERYBODY:
		return ideasv1.TryResult_TRY_RESULT_CANNOT_TELL
	case ideasv1.Verdict_VERDICT_UNSPECIFIED, ideasv1.Verdict_VERDICT_HOLDS_UP, ideasv1.Verdict_VERDICT_NOT_THROUGHOUT,
		ideasv1.Verdict_VERDICT_NEEDS_MORE_PEOPLE, ideasv1.Verdict_VERDICT_STOPPED_HOLDING_UP:
	}
	return ideasv1.TryResult_TRY_RESULT_UNSPECIFIED
}

// half is how many standard errors a range goes to either side with which an answer is about as likely as not. The whole range
// would name a day for 1 in 25 tries only. For a goal it takes half as many people, since one comparison decides there and not two.
func (n night) half() float64 {
	z := wider * width(1) / 2
	if !n.comesBack {
		z /= math.Sqrt2
	}
	return z
}

// expect says how many have to have done it for an answer, and when they will have, at the pace of the weeks before the try and
// since. It goes by the time since alone once more people do it, and when nobody came before. It names no day that is more than a
// year after the start.
func (n night) expect(c *ideasv1.Comparison, needed int64, more bool) {
	if needed == 0 {
		return
	}
	c.SetNeededCount(needed)
	p := pace{since: latest(n.start, n.seen)}
	came, from := total(n.days), n.from
	did := came.since.did
	if more || came.before.came == 0 {
		from = n.start
	} else {
		did += came.before.did
	}
	if days := n.until.Sub(from).Hours() / 24; days > 0 {
		p.perDay = did / days
	}
	at := p.when(float64(needed-c.GetDidCount()), n.comesBack)
	if !at.IsZero() && !at.After(n.start.Add(longest)) {
		c.SetExpectedTime(timestamppb.New(at))
	}
}

// TryPass looks at each try of a live project that runs and has no result yet, once a day: in the first pass after its
// project's midnight. Those that were looked at the longest ago come first. What it can't start 10 minutes before ctx's
// deadline waits for the next pass, and what it can't read for the next night. It returns an error when it could look at none
// of them, unless their projects were only too big for a query.
func (s *Service) TryPass(ctx context.Context, now time.Time) error {
	rows, err := s.reads.ListOpenTries(ctx)
	if err != nil {
		return broken(ctx, fmt.Errorf("list the tries that run: %w", err))
	}
	var n tally
	for _, row := range rows {
		if isLate(ctx) {
			n.left++
			continue
		}
		err := s.attemptTry(ctx, row, byClock(ctx, row.Idea.ProjectID, row.ReportingTimezone, now))
		if stop := stoppedBy(ctx, err); stop != nil {
			return stop
		}
		n.add(err)
	}
	slog.InfoContext(ctx, "looked at what projects try", slog.Int("looked", n.worked), slog.Int("failed", n.failed), slog.Int("left", n.left))
	if n.worked == 0 && n.failed > n.tooBig {
		return broken(ctx, fmt.Errorf("none of %d tries could be looked at", n.failed))
	}
	return nil
}

// attemptTry marks a try as looked at, and then looks at it. When it can't, it returns why, and the try stays as it was, unless its
// year is over: another night changes nothing about that. It returns ErrNotFound when the try isn't to be looked at now: a pass has
// looked at it today, it has ended or got its result meanwhile, its project was deleted or has got another time zone, or only a newer
// version knows its outcome.
func (s *Service) attemptTry(ctx context.Context, row dbread.ListOpenTriesRow, now time.Time) error {
	id, at := row.TryID, postgres.NewTimestamptz(now)
	marked, err := s.writes.MarkTryLooked(ctx, dbwrite.MarkTryLookedParams{
		ID: id, LookTime: at, Midnight: postgres.NewTimestamptz(midnight(now, 0)), ReportingTimezone: row.ReportingTimezone,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return broken(ctx, fmt.Errorf("mark the next try: %w", err))
	}
	last, err := tryOf(dbread.IdeaTry(marked))
	if err != nil {
		return broken(ctx, err)
	}
	was := followed{Try: last, endingNights: marked.EndingNights}
	idea, err := decode(row.Idea)
	if err != nil {
		return broken(ctx, err)
	}
	if !idea.GetOutcome().HasKind() {
		return ErrNotFound
	}
	try, unread := s.follow(ctx, marked.ProjectID, idea.Idea, was, now)
	if unread != nil {
		if !isOver(was.GetStartTime().AsTime(), now) {
			return unread
		}
		try = was
		try.giveUp()
		try.ClearId()
		try.ClearStartTime() // the row has both
	}
	state, err := protojson.Marshal(try.Try)
	if err != nil {
		return broken(ctx, fmt.Errorf("encode try %s: %w", id, err))
	}
	if err := s.writes.SaveTry(ctx, dbwrite.SaveTryParams{ID: id, State: state, EndingNights: try.endingNights, LookTime: at}); err != nil {
		return broken(ctx, fmt.Errorf("store try %s: %w", id, err))
	}
	return unread
}
