package endpoints

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	coreauth "github.com/pug-sh/pug/internal/core/auth"
	"github.com/pug-sh/pug/internal/deps/postgres"
	emailworkerv1 "github.com/pug-sh/pug/internal/gen/proto/workers/email/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	checksAtOnce = 16
	// checksLast is how long a pass goes on checking endpoints, and dropsLast how long it has Cloudflare delete names before.
	// The next pass starts with those that are left.
	checksLast = 2 * time.Minute
	dropsLast  = 30 * time.Second
	// When proxies of this many orgs, and of half of all where one worked, fail in one pass, the fault is pug's own. It counts
	// orgs, since one customer's site can take the proxies of several projects down with it. Names, which come another way,
	// count by themselves.
	oursFrom = 3
)

// Queue hands an email to the worker that sends it.
type Queue func(ctx context.Context, job *emailworkerv1.EmailJob) error

// Watcher checks endpoints without being asked, and tells their people what they have yet to hear.
type Watcher struct {
	pg      *pgxpool.Pool
	read    *dbread.Queries
	write   *dbwrite.Queries
	checker Checker
	ownURL  string
	queue   Queue
	// for one pass
	checkTime, dropTime time.Duration
}

// NewWatcher takes the address at which pug answers itself as ownURL, as https://api.example.com, or "" when nobody has set it.
func NewWatcher(pg *pgxpool.Pool, checker Checker, ownURL string, queue Queue) *Watcher {
	return &Watcher{
		pg: pg, read: dbread.New(pg), write: dbwrite.New(pg), checker: checker, ownURL: strings.TrimRight(ownURL, "/"), queue: queue,
		checkTime: checksLast, dropTime: dropsLast,
	}
}

// Due is what a pass has to do, each part with the longest waiting first.
type Due struct {
	Endpoints []dbread.ListDueEndpointsRow // to check
	Names     []string                     // for Cloudflare to delete, unless a project needs them
}

// ErrNamesWait is what a pass returns that did everything except what Cloudflare failed to do for some names.
var ErrNamesWait = errors.New("some names wait for Cloudflare, and everything else is done")

// Recipient is somebody who may hear of an endpoint.
type Recipient = dbread.ListEndpointRecipientsRow

// ListDue returns what a pass has to do. It leaves names out on a server that runs none.
func ListDue(ctx context.Context, pg *pgxpool.Pool, c Checker) (due Due, err error) {
	defer func() { recordFailure(ctx, "pass", err) }()
	read := dbread.New(pg)
	if due.Endpoints, err = read.ListDueEndpoints(ctx, c.names != nil); err != nil {
		return Due{}, fmt.Errorf("list the endpoints to check: %w", err)
	}
	if c.names == nil {
		return due, nil
	}
	if due.Names, err = read.ListNamesToDrop(ctx); err != nil {
		return Due{}, fmt.Errorf("list the names to drop: %w", err)
	}
	return due, nil
}

// PassResult counts a pass's endpoints, its emails, and the names that Cloudflare deleted. Unsure endpoints failed in a way that
// may be pug's own fault, so nothing was noted about them and nobody was told.
type PassResult struct{ Due, Right, Wrong, Unsure, Emails, Dropped int }

// finding is what a check of an endpoint found, and what pug knew before.
type finding struct {
	outcome
	orgID, projectID string
	before           Endpoint
}

// Pass drops names, checks the endpoints, notes what it found, and queues an email for everybody who has yet to hear of it. When
// the fault may be pug's own, it notes no failure and queues nothing, and returns an error if any endpoint that worked fails. It
// returns ErrNamesWait if nothing but Cloudflare failed.
func (w *Watcher) Pass(ctx context.Context, due Due, now time.Time) (res PassResult, err error) {
	defer func() { recordFailure(ctx, "pass", err) }()
	res.Due = len(due.Endpoints)
	var errs []error
	res.Dropped, errs = w.dropNames(ctx, due.Names)
	answers, err := w.answersItself(ctx)
	if err != nil {
		return res, errors.Join(append(errs, err)...)
	}
	found, failed := w.checkAll(ctx, due.Endpoints)
	errs = append(errs, failed...)
	sure := map[bool]bool{} // by whether it is about names
	for _, names := range []bool{false, true} {
		if sure[names], err = w.sure(found, names, answers); err != nil {
			errs = append(errs, err)
		}
	}

	for _, f := range found {
		if f.problem.ours() { // for a few minutes that is as it should be, and nobody else hears of it when it lasts
			slog.WarnContext(ctx, "a name's record is right, and the name doesn't lead to pug yet", slog.String("endpoint_id", f.before.ID),
				slog.String("project_id", f.projectID), slog.String("problem", string(f.problem)))
		}
		sure := sure[f.before.isName()]
		switch {
		case f.problem == "":
			res.Right++
		case sure:
			res.Wrong++
		default:
			res.Unsure++
			continue
		}
		row, err := w.write.SetEndpointCheck(ctx, dbwrite.SetEndpointCheckParams{
			Problem: string(f.problem), FailsAnew: f.before.failsAnew(f.problem, now), Proxy: f.proxy, FoundTarget: f.foundTarget,
			ProjectID: f.projectID, ID: f.before.ID, CheckTime: postgres.NewTimestamptz(f.before.CheckTime),
		})
		if errors.Is(err, pgx.ErrNoRows) { // deleted, or called again since, whose answer is the newer
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("note the check of endpoint %s: %w", f.before.ID, err))
			continue
		}
		if !sure { // even good news waits for a pass that is
			continue
		}
		e := decode(dbread.Endpoint(row))
		if e.givenUp(now) {
			if err := w.write.MarkEdgeName(ctx, dbwrite.MarkEdgeNameParams{Name: e.Address, Target: e.Target}); err != nil {
				errs = append(errs, fmt.Errorf("give up the name of endpoint %s: %w", e.ID, err))
			}
		}
		emails, err := w.tell(ctx, f.projectID, e, now)
		res.Emails += emails
		if err != nil {
			errs = append(errs, fmt.Errorf("tell the people of endpoint %s: %w", e.ID, err))
		}
	}
	slog.InfoContext(ctx, "endpoints pass", slog.Int("due", res.Due), slog.Int("right", res.Right), slog.Int("wrong", res.Wrong),
		slog.Int("unsure", res.Unsure), slog.Int("emails", res.Emails), slog.Int("dropped", res.Dropped))
	err = errors.Join(errs...)
	if err != nil && !slices.ContainsFunc(errs, func(err error) bool { return !errors.Is(err, errCloudflare) }) {
		err = fmt.Errorf("%w: %w", ErrNamesWait, err)
	}
	return res, err
}

// dropNames has Cloudflare delete names, one after the other while there is time, and returns how many it did.
func (w *Watcher) dropNames(ctx context.Context, names []string) (dropped int, errs []error) {
	limited, cancel := context.WithTimeout(ctx, w.dropTime)
	defer cancel()
	for _, name := range names {
		did, err := w.checker.dropName(limited, w.pg, name)
		if ended(limited) != nil {
			break
		}
		if err != nil {
			errs = append(errs, err)
		}
		if did {
			dropped++
		}
	}
	return dropped, errs
}

// sure reports whether what is wrong with the proxies, or with the names, isn't pug's own fault. When it may be, it returns an
// error if any that worked fails.
func (w *Watcher) sure(found []finding, names, answers bool) (bool, error) {
	what := "proxies"
	if names {
		what = "names"
	}
	failing, worked := failingOrgs(found, names)
	switch {
	case failing >= oursFrom && 2*failing >= worked:
		return false, fmt.Errorf("%s of %d of the %d orgs where one worked fail at once. That looks like pug's own fault, so nobody is told", what, failing, worked)
	case failing > 0 && !answers:
		return false, fmt.Errorf("%s of %d orgs fail, but pug doesn't answer at %s either, so nobody is told", what, failing, w.ownURL)
	}
	return answers, nil
}

// failingOrgs counts the orgs where a proxy, or a name, worked until now, and those of them where one fails.
func failingOrgs(found []finding, names bool) (failing, worked int) {
	fails := map[string]bool{}
	for _, f := range found {
		if f.before.isName() == names && f.before.Problem == "" && !f.before.AnswerTime.IsZero() {
			fails[f.orgID] = fails[f.orgID] || f.problem != ""
		}
	}
	for _, yes := range fails {
		if yes {
			failing++
		}
	}
	return failing, len(fails)
}

// checkAll checks the endpoints, several at once, while there is time. It leaves out one that was checked a moment ago.
func (w *Watcher) checkAll(ctx context.Context, due []dbread.ListDueEndpointsRow) (found []finding, errs []error) {
	checks, cancel := context.WithTimeout(ctx, w.checkTime)
	defer cancel()
	var (
		mu    sync.Mutex
		all   sync.WaitGroup
		slots = make(chan struct{}, checksAtOnce)
	)
	for _, d := range due {
		slots <- struct{}{}
		if ended(checks) != nil {
			break
		}
		all.Go(func() {
			defer func() { <-slots }()
			f, err := w.checkOne(checks, d)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && f != nil:
				found = append(found, *f)
			case err != nil && ended(checks) == nil:
				errs = append(errs, err)
			}
		})
	}
	all.Wait()
	// The time for the checks may be over with some left, which is no failure. The pass's own time is.
	if err := ended(ctx); err != nil {
		errs = append(errs, fmt.Errorf("cut short: %w", err))
	}
	return found, errs
}

func (w *Watcher) checkOne(ctx context.Context, d dbread.ListDueEndpointsRow) (*finding, error) {
	row, err := w.write.StartEndpointCheck(ctx, dbwrite.StartEndpointCheckParams{ProjectID: d.ProjectID, ID: d.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("start the check of endpoint %s: %w", d.ID, err)
	}
	f := finding{orgID: d.OrgID, projectID: d.ProjectID, before: decode(dbread.Endpoint(row))}
	if f.outcome, err = w.checker.check(ctx, w.pg, f.before); err != nil {
		return nil, fmt.Errorf("check endpoint %s: %w", d.ID, err)
	}
	return &f, nil
}

// answersItself reports whether pug gives the right answer at its own address. If it doesn't, an endpoint only passes on what is
// wrong there, or this job reaches nobody. Without an address it takes what the calls find as it is.
func (w *Watcher) answersItself(ctx context.Context) (bool, error) {
	if w.ownURL == "" {
		return true, nil
	}
	out, err := w.checker.ask(ctx, w.checker.own, w.ownURL)
	switch {
	case err != nil:
		return false, fmt.Errorf("call pug's own address: %w", err)
	case out.problem == ProblemOtherPug:
		return false, fmt.Errorf("the server at %s has another PUG_JWT_SECRET_KEY than this job, to which each proxy would seem to lead to another pug", w.ownURL)
	case out.problem == "", out.problem == ProblemNoVisitor: // no proxy is in between to say who the visitor is
		return true, nil
	}
	slog.WarnContext(ctx, "pug doesn't give the right answer at its own address", slog.String("url", w.ownURL), slog.String("problem", string(out.problem)))
	return false, nil
}

// tell queues an email for everybody who has yet to hear of e. It notes what they hear before the first one, and that all of
// them did after the last. If it is cut short in between, the next pass queues the same emails again, with the same keys, or
// tells everybody what has become of the endpoint since.
func (w *Watcher) tell(ctx context.Context, projectID string, e Endpoint, now time.Time) (emails int, err error) {
	news := e.News(now)
	if news == "" {
		return 0, nil
	}
	people, err := w.read.ListEndpointRecipients(ctx, e.ID)
	if err != nil {
		return 0, fmt.Errorf("list them: %w", err)
	}
	told := dbwrite.SetEndpointToldParams{ID: e.ID, Told: toldWorks, Telling: true, StopToldTime: postgres.NewOptionalTimestamptz(e.StopToldTime)}
	if news == NewsStopped {
		told.Told, told.StopToldTime = toldStopped, postgres.NewTimestamptz(now)
	}
	if err := w.write.SetEndpointTold(ctx, told); err != nil {
		return 0, fmt.Errorf("note what they hear: %w", err)
	}
	for _, p := range people {
		wants := p.IsAdmin
		if news == NewsReady {
			wants = p.EnteredIt
		}
		if !wants || coreauth.IsDemoAccount(p.Email) {
			continue
		}
		if err := w.queue(ctx, newsEmail(projectID, e, news, p, now)); err != nil {
			return emails, fmt.Errorf("queue an email: %w", err)
		}
		emails++
	}
	told.Telling = false
	if err := w.write.SetEndpointTold(ctx, told); err != nil {
		return emails, fmt.Errorf("note that all of them did: %w", err)
	}
	slog.InfoContext(ctx, "people hear of an endpoint", slog.String("endpoint_id", e.ID), slog.String("project_id", projectID),
		slog.String("news", string(news)), slog.String("problem", string(e.Problem)), slog.Int("emails", emails))
	return emails, nil
}

var newsNames = map[News]emailworkerv1.EndpointNews{
	NewsReady:      emailworkerv1.EndpointNews_ENDPOINT_NEWS_READY,
	NewsStopped:    emailworkerv1.EndpointNews_ENDPOINT_NEWS_STOPPED,
	NewsWorksAgain: emailworkerv1.EndpointNews_ENDPOINT_NEWS_WORKS_AGAIN,
}

// newsEmail is the job of telling p. Its key stays the same however often one piece of news is queued.
func newsEmail(projectID string, e Endpoint, news News, p Recipient, now time.Time) *emailworkerv1.EmailJob {
	key, since := e.ID+"-"+string(news), time.Time{}
	payload := emailworkerv1.EndpointNewsPayload_builder{
		Email: proto.String(p.Email), ProjectId: proto.String(projectID), ProjectName: proto.String(p.ProjectName),
		TimeZone: proto.String(p.ReportingTimezone), Address: proto.String(e.Address), News: newsNames[news].Enum(), NewsTime: timestamppb.New(now),
	}
	if e.isName() {
		payload.Target = proto.String(e.Target)
	}
	switch news {
	case NewsReady:
		payload.HasEvents = proto.Bool(!e.EventTime.IsZero())
	case NewsStopped:
		payload.Problem = proto.String(string(e.Problem))
		if e.FoundTarget != "" {
			payload.FoundTarget = proto.String(e.FoundTarget)
		}
		since = e.ProblemTime
	case NewsWorksAgain:
		since = e.StopToldTime
	}
	if !since.IsZero() {
		key += "-" + strconv.FormatInt(since.Unix(), 10)
		payload.StopTime = timestamppb.New(since)
	}
	return emailworkerv1.EmailJob_builder{DispatchId: proto.String(key + "-" + p.CustomerID), EndpointNews: payload.Build()}.Build()
}
