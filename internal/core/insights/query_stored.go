package insights

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/core/insights/tilecache"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// pace is what the tile cache makes of how long a query takes.
type pace struct {
	slow   time.Duration // its answer is stored, and others wait for it instead of running it too
	listed time.Duration // over this, pug cron tiles keeps its question warm
	follow time.Duration // how often a request looks at the run it waits for
	renew  time.Duration // how often a run renews its lock
}

var defaultPace = pace{slow: time.Second, listed: 3 * time.Second, follow: 250 * time.Millisecond, renew: tilecache.RenewEvery}

// asked is one request for a question whose answer may be stored.
type asked struct {
	svc       *Service
	executor  *Executor
	projectID string
	req       *insightsv1.QueryRequest
	question  tilecache.Question
	// now is when the request came in, to the millisecond Redis holds. Its answer counts from
	// then, as its window ends then, even if it waited for another run first.
	now   time.Time
	since time.Time // the same moment, on the clock that runs
}

// time is the current time, to the millisecond Redis holds. It goes on from now, which a test
// may set to any day.
func (a *asked) time() time.Time {
	return a.now.Add(time.Since(a.since)).Truncate(time.Millisecond)
}

// Query answers req, as it stands at now. With max_age, a stored answer that is young enough
// comes back at once, and the answer of a slow query is stored for whoever asks next.
// Without it, the query runs and Redis isn't touched.
//
// It counts req's saved events by the events they stand for now, and says what each is called.
// A change of one makes another question, so no answer from before it comes back. req stays as it
// is, and a stored answer has no names. It fails with a *savedevents.MissingError for a saved
// event that the project doesn't have.
func (s *Service) Query(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.QueryResponse, error) {
	ctx = StopInTime(ctx)
	req, names, err := s.fillIn(ctx, projectID, req)
	if err != nil {
		return nil, err
	}
	resp, err := s.query(ctx, projectID, req, now)
	if err != nil || len(names) == 0 {
		return resp, err
	}
	resp.SetEventNames(names)
	return resp, nil
}

// FillIn returns a copy of spec that holds the events which its saved events stand for now, and what each of those is called,
// by its kind in spec. It fails as Query does for a saved event that the project doesn't have.
func (s *Service) FillIn(ctx context.Context, projectID string, spec *insightsv1.InsightQuerySpec) (*insightsv1.InsightQuerySpec, map[string]string, error) {
	if s.savedEvents == nil {
		return spec, nil, nil
	}
	return s.savedEvents.Fill(ctx, projectID, spec)
}

// fillIn is FillIn for a whole request.
func (s *Service) fillIn(ctx context.Context, projectID string, req *insightsv1.QueryRequest) (*insightsv1.QueryRequest, map[string]string, error) {
	spec, names, err := s.FillIn(ctx, projectID, req.GetSpec())
	if err != nil || len(names) == 0 {
		return req, nil, err
	}
	if err := CheckSpecSize(spec); err != nil {
		return nil, nil, err
	}
	req = proto.CloneOf(req)
	req.SetSpec(spec)
	return req, names, nil
}

// query is Query for a request whose saved events are filled in.
func (s *Service) query(ctx context.Context, projectID string, req *insightsv1.QueryRequest, now time.Time) (*insightsv1.QueryResponse, error) {
	if !req.HasMaxAge() {
		return ExecuteQuery(ctx, s.executor, projectID, req, now)
	}
	a := &asked{svc: s, executor: s.executor, projectID: projectID, req: req, now: now.Truncate(time.Millisecond), since: time.Now()}
	question, ok := tilecache.NewQuestion(projectID, req, now)
	if !ok {
		return a.runAlone(ctx)
	}
	a.question = question

	maxAge := question.MaxAge(req.GetMaxAge().AsDuration())
	viewed, waited := now, false
	for {
		st, err := s.tiles.Look(ctx, question, viewed)
		if err != nil {
			return a.withoutRedis(ctx, err)
		}
		if st.Answer != nil && maxAge > 0 && now.Sub(st.Answer.GetComputedAt().AsTime()) <= maxAge {
			return st.Answer, nil
		}
		if st.Run.IsZero() {
			if st.Answer == nil && !st.Listed && !waited {
				return a.run(ctx, st, tilecache.Run{}) // never been slow
			}
			run, held, err := s.tiles.Lock(ctx, question, a.now)
			switch {
			case err != nil:
				return a.withoutRedis(ctx, err)
			case held:
				return a.run(ctx, st, run)
			case run.IsZero():
				continue // whoever held it let go just now
			}
			st.Run = run
		}

		p, err := a.follow(ctx, st.Run)
		switch {
		case errors.Is(err, errOutOfTime):
			slog.WarnContext(ctx, "the run this request waited for took too long",
				slog.String("project_id", projectID), slog.String("question", question.ID()))
			return nil, err
		case err != nil:
			return a.withoutRedis(ctx, err)
		case p.Answer != nil:
			return p.Answer, nil
		case p.End == tilecache.EndTooSlow:
			return nil, errTooSlow
		case p.End == tilecache.EndTooMuchMemory:
			return nil, errTooMuchMemory
		case p.End == tilecache.EndFailed:
			// Whoever ran it logged why, maybe on another server.
			slog.WarnContext(ctx, "the run this request waited for failed",
				slog.String("project_id", projectID), slog.String("question", question.ID()))
			return nil, errors.New("query failed")
		case p.End == tilecache.EndNotStored:
			return a.runAlone(ctx)
		}
		// The run was cut off or got no turn, its answer lacks a part, or it was the cron's and failed.
		// One of those who waited for it runs the question now, and the others wait again.
		viewed, waited = time.Time{}, true
	}
}

// withoutRedis answers a request whose use of Redis failed with err, as if there were no
// tile cache.
func (a *asked) withoutRedis(ctx context.Context, err error) (*insightsv1.QueryResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	a.warn(ctx, err)
	return a.runAlone(ctx)
}

// warn logs a failure of the tile cache, which no answer depends on.
func (a *asked) warn(ctx context.Context, err error) {
	slog.WarnContext(ctx, "the tile cache failed", slogx.Error(err), slog.String("project_id", a.projectID))
}

// runAlone runs the query without storing its answer or telling anyone.
func (a *asked) runAlone(ctx context.Context) (*insightsv1.QueryResponse, error) {
	resp, err := ExecuteQuery(ctx, a.executor, a.projectID, a.req, a.now)
	if err != nil {
		return nil, err
	}
	resp.SetComputedAt(timestamppb.New(a.now))
	return resp, nil
}

// follow waits for run, or a later one, to end. It returns an empty Progress when one of those
// waiting has to run the question, and errOutOfTime when this request can't wait any longer.
func (a *asked) follow(ctx context.Context, run tilecache.Run) (tilecache.Progress, error) {
	tick := time.NewTicker(a.svc.pace.follow)
	defer tick.Stop()
	var stop <-chan time.Time
	if at, ok := stopTime(ctx); ok {
		stop = time.After(time.Until(at))
	}
	for {
		select {
		case <-ctx.Done():
			return tilecache.Progress{}, ctx.Err()
		case <-stop:
			return tilecache.Progress{}, errOutOfTime
		case <-tick.C:
		}
		p, err := a.svc.tiles.Follow(ctx, a.question, run)
		if err != nil || p.Answer != nil || p.End != "" || p.Run.IsZero() {
			return p, err
		}
		run = p.Run
	}
}

// run runs the question for a viewer, who may hold its lock. before is what Redis held on it.
func (a *asked) run(ctx context.Context, before tilecache.State, lock tilecache.Run) (*insightsv1.QueryResponse, error) {
	if before.Gen != "" {
		// The project had an erasure within a day. ClickHouse's query cache can hold an answer
		// from before it for a minute, and this one may be stored for a day.
		a.executor = a.executor.with(clickhouse.Settings{"enable_reads_from_query_cache": 0})
	}
	r := a.timed(ctx, lock)
	// The viewer may have left, but those waiting and the cron still have to hear of the run.
	after := context.WithoutCancel(ctx)
	end, err := a.record(after, before, r, ctx.Err() != nil)
	if !r.lock.IsZero() {
		err = errors.Join(err, a.svc.tiles.Unlock(after, a.question, r.lock, end))
	}
	if err != nil {
		a.warn(after, err)
	}
	return r.resp, r.err
}

// record stores the answer of a viewer's run, and puts its question on the cron's list if it
// took long enough. It returns how the run ended for those waiting, which is empty when its
// answer is there for them, or when one of them has to run it: the viewer left or ran out of time,
// the query got no turn on this server or stalled, or the answer lacks a part.
func (a *asked) record(ctx context.Context, before tilecache.State, r ran, left bool) (tilecache.End, error) {
	fast := r.took < a.svc.pace.slow
	switch {
	case r.err != nil && left:
		return "", a.list(ctx, r.took)
	// The cron asks one question at a time and gives it longer, so there these two may finish.
	case errors.Is(r.err, errTooSlow):
		return tilecache.EndTooSlow, a.list(ctx, r.took)
	case errors.Is(r.err, errTooManyQueries), errors.Is(r.err, errOutOfTime):
		return "", a.svc.tiles.Add(ctx, a.question, a.now)
	case errors.Is(r.err, errTooMuchMemory):
		return tilecache.EndTooMuchMemory, nil
	case r.err != nil:
		return tilecache.EndFailed, nil
	case r.partial:
		return "", a.list(ctx, r.took)
	case tilecache.TooBig(r.resp):
		return tilecache.EndNotStored, a.svc.tiles.Drop(ctx, a.question)
	case fast && before.Answer == nil && r.lock.IsZero():
		return tilecache.EndNotStored, nil // a fast tile stays live, and nobody waits for this one
	}
	stored, err := a.svc.tiles.Put(ctx, a.question, before.Gen, r.resp, fast, a.time())
	if err == nil {
		err = a.list(ctx, r.took)
	}
	if !stored {
		return tilecache.EndNotStored, err
	}
	return "", err
}

// list puts the question on the cron's list if its run took long enough.
func (a *asked) list(ctx context.Context, took time.Duration) error {
	if took <= a.svc.pace.listed {
		return nil
	}
	return a.svc.tiles.Add(ctx, a.question, a.now)
}

// ran is how a run of a question went.
type ran struct {
	resp    *insightsv1.QueryResponse
	err     error
	partial bool          // resp lacks what a second query adds, such as names, so the next viewer should run the question again
	took    time.Duration // without the wait for a turn
	lock    tilecache.Run // zero when the run holds none
}

// timed runs the question under lock. Without one, it takes one once the run proves slow.
func (a *asked) timed(ctx context.Context, lock tilecache.Run) ran {
	release := a.hold(ctx, lock)
	defer release() // for a panic, or the lock would be renewed for good

	executor := *a.executor
	executor.partial = new(atomic.Bool)
	executor.ch.spent = new(spent)
	began := time.Now()
	resp, err := ExecuteQuery(ctx, &executor, a.projectID, a.req, a.now)
	r := ran{resp: resp, err: err, partial: executor.partial.Load(), took: executor.ch.spent.cost(time.Since(began)), lock: release()}
	if err == nil {
		resp.SetComputedAt(timestamppb.New(a.now))
	}
	return r
}

// hold renews lock until release is called, which returns it. A zero lock is taken once the
// run has proved slow, unless someone else holds it by then.
func (a *asked) hold(ctx context.Context, lock tilecache.Run) (release func() tilecache.Run) {
	// The goroutine ends between two calls to Redis, never by canceling one: a lock could be
	// taken and its answer lost, and others would then wait 30 seconds for nobody.
	ctx = context.WithoutCancel(ctx)
	done, held := make(chan struct{}), make(chan tilecache.Run, 1)
	go func() {
		defer func() { held <- lock }()
		wait := a.svc.pace.renew
		if lock.IsZero() {
			wait = a.svc.pace.slow
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-done:
				return
			case <-timer.C:
			}
			var err error
			if !lock.IsZero() {
				err = a.svc.tiles.Renew(ctx, a.question, lock)
			} else {
				var ok bool
				if lock, ok, err = a.svc.tiles.Lock(ctx, a.question, a.now); !ok {
					lock = tilecache.Run{}
				}
			}
			if err != nil {
				a.warn(ctx, err)
			}
			if lock.IsZero() {
				return
			}
			timer.Reset(a.svc.pace.renew)
		}
	}()
	return sync.OnceValue(func() tilecache.Run {
		close(done)
		return <-held
	})
}

// Outcome is what came of a question the cron asked.
type Outcome int

const (
	OutcomeStored Outcome = iota // the new answer is stored
	OutcomeBusy                  // nothing ran, because someone is running the question already
	OutcomeFast                  // it took under a second, so its tile is live again
	OutcomeTooBig                // its answer is too big to store, so its tile is live again
	OutcomeFailed                // the query failed, or its answer lacks a part
	OutcomeCutOff                // ctx ended first, or the query hit its memory limit
	OutcomeErased                // an erasure came in between, so the new answer isn't stored
)

// Refresh runs req for pug cron tiles, as it stands at now, and stores its answer. Its saved
// events are filled in already. ClickHouse runs its queries one after the other, each on at most
// threads threads, and without its query cache, so took is what the tile really costs. The error
// is Redis's: a failed query is an Outcome.
func (s *Service) Refresh(ctx context.Context, projectID string, req *insightsv1.QueryRequest, threads int, now time.Time) (outcome Outcome, took time.Duration, err error) {
	question, ok := tilecache.NewQuestion(projectID, req, now)
	if !ok {
		return OutcomeFailed, 0, nil
	}
	a := &asked{svc: s, executor: s.executor.ForCron(threads, 0), projectID: projectID, req: req, question: question, now: now.Truncate(time.Millisecond), since: time.Now()}
	st, err := s.tiles.Look(ctx, question, time.Time{})
	if err != nil {
		return 0, 0, err
	}
	lock, held, err := s.tiles.Lock(ctx, question, a.now)
	if err != nil {
		return 0, 0, err
	}
	if !held {
		return OutcomeBusy, 0, nil
	}

	r := a.timed(ctx, lock)
	after := context.WithoutCancel(ctx)
	end := tilecache.EndNotStored
	switch {
	case r.err != nil && ctx.Err() != nil, errors.Is(r.err, errTooMuchMemory):
		outcome, end = OutcomeCutOff, ""
	case r.err != nil || r.partial:
		outcome, end = OutcomeFailed, "" // a viewer waiting for it can use all the cores
	case r.took < s.pace.slow:
		outcome, err = OutcomeFast, s.tiles.Drop(after, question)
	case tilecache.TooBig(r.resp):
		outcome, err = OutcomeTooBig, s.tiles.Drop(after, question)
	default:
		var stored bool
		if stored, err = s.tiles.Put(after, question, st.Gen, r.resp, false, a.time()); stored {
			end = ""
		} else {
			outcome = OutcomeErased
		}
	}
	return outcome, r.took, errors.Join(err, s.tiles.Unlock(after, question, r.lock, end))
}

// Cores is how many threads ClickHouse gives a query.
func (s *Service) Cores(ctx context.Context) (int, error) { return s.executor.Cores(ctx) }
