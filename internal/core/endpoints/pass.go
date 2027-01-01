package endpoints

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	callsAtOnce = 16
	// callsLast is how long a pass goes on calling proxies. The next pass starts with those that are left.
	callsLast = 2 * time.Minute
	// When proxies of this many orgs, and of half of all where one worked, fail in one pass, the fault is pug's own. It counts
	// orgs, since one customer's site can take the proxies of several projects down with it.
	oursFrom = 3
)

// Queue hands an email to the worker that sends it.
type Queue func(ctx context.Context, job *emailworkerv1.EmailJob) error

// Watcher calls proxies without being asked, and tells their people what they have yet to hear.
type Watcher struct {
	read    *dbread.Queries
	write   *dbwrite.Queries
	checker Checker
	ownURL  string
	queue   Queue
	time    time.Duration // for the calls of one pass
}

// NewWatcher takes the address at which pug answers itself as ownURL, as https://api.example.com, or "" when nobody has set it.
func NewWatcher(pg *pgxpool.Pool, checker Checker, ownURL string, queue Queue) *Watcher {
	return &Watcher{read: dbread.New(pg), write: dbwrite.New(pg), checker: checker, ownURL: strings.TrimRight(ownURL, "/"), queue: queue, time: callsLast}
}

type (
	// Due is a proxy that is due for a call.
	Due = dbread.ListDueEndpointsRow
	// Recipient is somebody who may hear of a proxy.
	Recipient = dbread.ListEndpointRecipientsRow
)

// ListDue returns the proxies that a pass has to call, the longest waiting first.
func ListDue(ctx context.Context, pg *pgxpool.Pool) (_ []Due, err error) {
	defer func() { recordFailure(ctx, "pass", err) }()
	due, err := dbread.New(pg).ListDueEndpoints(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the endpoints to call: %w", err)
	}
	return due, nil
}

// PassResult counts a pass's proxies and its emails. Unsure ones failed in a way that may be pug's own fault, so nothing was
// noted about them and nobody was told.
type PassResult struct{ Due, Right, Wrong, Unsure, Emails int }

// finding is what a call to a proxy found, and what pug knew before.
type finding struct {
	orgID, projectID string
	before           Endpoint
	problem          Problem
	proxy            string
}

// Pass calls the proxies, notes what it found, and queues an email for everybody who has yet to hear of it. When the fault may
// be pug's own, it notes no failure and queues nothing, and returns an error if any proxy that worked fails.
func (w *Watcher) Pass(ctx context.Context, due []Due, now time.Time) (res PassResult, err error) {
	defer func() { recordFailure(ctx, "pass", err) }()
	res.Due = len(due)
	answers, err := w.answersItself(ctx)
	if err != nil {
		return res, err
	}
	found, errs := w.callAll(ctx, due)
	failing, worked := failingOrgs(found)
	ours := failing >= oursFrom && 2*failing >= worked
	switch {
	case ours:
		errs = append(errs, fmt.Errorf("proxies of %d of the %d orgs where one worked fail at once. That looks like pug's own fault, so nobody is told", failing, worked))
	case failing > 0 && !answers:
		errs = append(errs, fmt.Errorf("proxies of %d orgs fail, but pug doesn't answer at %s either, so nobody is told", failing, w.ownURL))
	}

	sure := answers && !ours
	for _, f := range found {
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
			Problem: string(f.problem), Proxy: f.proxy, ProjectID: f.projectID, ID: f.before.ID, CheckTime: postgres.NewTimestamptz(f.before.CheckTime),
		})
		if errors.Is(err, pgx.ErrNoRows) { // deleted, or called again since, whose answer is the newer
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("note the call of endpoint %s: %w", f.before.ID, err))
			continue
		}
		if !sure { // even good news waits for a pass that is
			continue
		}
		e := decode(dbread.Endpoint(row))
		emails, err := w.tell(ctx, f.projectID, e, now)
		res.Emails += emails
		if err != nil {
			errs = append(errs, fmt.Errorf("tell the people of endpoint %s: %w", e.ID, err))
		}
	}
	slog.InfoContext(ctx, "endpoints pass", slog.Int("due", res.Due), slog.Int("right", res.Right), slog.Int("wrong", res.Wrong),
		slog.Int("unsure", res.Unsure), slog.Int("emails", res.Emails))
	return res, errors.Join(errs...)
}

// failingOrgs counts the orgs where a proxy worked until now, and those of them where one fails.
func failingOrgs(found []finding) (failing, worked int) {
	fails := map[string]bool{}
	for _, f := range found {
		if f.before.Problem == "" && !f.before.AnswerTime.IsZero() {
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

// callAll calls the proxies, several at once, while there is time. It leaves out one that was called a moment ago.
func (w *Watcher) callAll(ctx context.Context, due []Due) (found []finding, errs []error) {
	calls, cancel := context.WithTimeout(ctx, w.time)
	defer cancel()
	var (
		mu    sync.Mutex
		all   sync.WaitGroup
		slots = make(chan struct{}, callsAtOnce)
	)
	for _, d := range due {
		slots <- struct{}{}
		if calls.Err() != nil {
			break
		}
		all.Go(func() {
			defer func() { <-slots }()
			f, err := w.callOne(calls, d)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && f != nil:
				found = append(found, *f)
			case err != nil && calls.Err() == nil:
				errs = append(errs, err)
			}
		})
	}
	all.Wait()
	// The time for the calls may be over with some left, which is no failure. The pass's own time is.
	if err := ctx.Err(); err != nil {
		errs = append(errs, fmt.Errorf("cut short: %w", err))
	}
	return found, errs
}

func (w *Watcher) callOne(ctx context.Context, d Due) (*finding, error) {
	row, err := w.write.StartEndpointCheck(ctx, dbwrite.StartEndpointCheckParams{ProjectID: d.ProjectID, ID: d.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("start the call of endpoint %s: %w", d.ID, err)
	}
	f := finding{orgID: d.OrgID, projectID: d.ProjectID, before: decode(dbread.Endpoint(row))}
	out, err := w.checker.call(ctx, row.Address)
	if err != nil {
		return nil, fmt.Errorf("call endpoint %s: %w", d.ID, err)
	}
	f.problem, f.proxy = out.problem, out.proxy
	return &f, nil
}

// answersItself reports whether pug gives the right answer at its own address. If it doesn't, a proxy only passes on what is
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
// tells everybody what has become of the proxy since.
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
	switch news {
	case NewsReady:
		payload.HasEvents = proto.Bool(!e.EventTime.IsZero())
	case NewsStopped:
		payload.Problem = proto.String(string(e.Problem))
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
