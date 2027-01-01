// Package endpoints keeps where a project's events come in besides pug's own address: proxies on the customer's own site, and
// names on their domain that pug runs (docs/architecture/own-domain.md).
package endpoints

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// MaxPerProject is the most proxies a project has. Its cached row holds all of their addresses.
const MaxPerProject = 20

const (
	kindProxy = "proxy"
	kindName  = "name"
	// unlistedKey holds a project that has no proxy and still gets events through one, for a day after the last.
	unlistedKey = "endpoints:unlisted:"
	unlistedTTL = 24 * time.Hour
	// eventTimeout is the longest that an SDK's call waits for its event to be noted.
	eventTimeout = 2 * time.Second
)

var (
	// ErrAddress is an address that no proxy can have.
	ErrAddress  = errors.New("not the address of a proxy")
	ErrNotFound = errors.New("endpoint not found")
	// ErrLimit is a create in a project that has MaxPerProject proxies.
	ErrLimit = errors.New("project has all the endpoints it can have")
	// ErrTaken is a create of an address that the project has.
	ErrTaken = errors.New("project has an endpoint at this address")
)

// Endpoint is a proxy on a customer's own site, or a name on their domain. A time is zero until there is one.
type Endpoint struct {
	ID, Address string
	// Target is where a name's DNS record has to lead, and "" for a proxy. FoundTarget is what it held instead, as last seen.
	Target, FoundTarget string
	Proxy               string  // a proxy's kind and version as last seen, as cloudflare/1, or ""
	Problem             Problem // what the last call found
	ProblemTime         time.Time
	// ProblemCount is how many calls in a row failed since ProblemTime.
	ProblemCount                      int
	AnswerTime, CheckTime, CreateTime time.Time // AnswerTime is that of the last right answer
	EventTime                         time.Time // to the minute
	// Told is what people last heard about it, and StopToldTime when they last heard that it had stopped. While Telling, some
	// of them may not have heard it yet.
	Told         string
	Telling      bool
	StopToldTime time.Time
}

// isName reports whether it is a name, and not a proxy.
func (e Endpoint) isName() bool { return e.Target != "" }

// projects drops a project's cached rows, as *projects.Service does.
type projects interface {
	Refresh(ctx context.Context, projectID string)
}

// Service keeps the endpoints of projects.
type Service struct {
	pg       *pgxpool.Pool
	read     *dbread.Queries
	write    *dbwrite.Queries
	redis    *redis.Client
	projects projects
	checker  Checker
	noted    throttle
}

// NewService reads from the primary too, so an endpoint lists as soon as it is there.
func NewService(pg *pgxpool.Pool, rdb *redis.Client, projects projects, checker Checker) *Service {
	return &Service{pg: pg, read: dbread.New(pg), write: dbwrite.New(pg), redis: rdb, projects: projects, checker: checker}
}

// List returns the project's endpoints by address, and whether events reach a project without a proxy through one.
func (s *Service) List(ctx context.Context, projectID string) (_ []Endpoint, unlisted bool, err error) {
	defer func() { recordFailure(ctx, "list", err) }()
	rows, err := s.read.ListEndpoints(ctx, projectID)
	if err != nil {
		return nil, false, fmt.Errorf("list the endpoints of project %s: %w", projectID, err)
	}
	list, hasProxy := make([]Endpoint, len(rows)), false
	for i, row := range rows {
		list[i] = decode(row)
		hasProxy = hasProxy || row.Kind == kindProxy
	}
	if hasProxy {
		return list, false, nil
	}
	n, err := s.redis.Exists(ctx, unlistedKey+projectID).Result()
	if err != nil {
		return nil, false, fmt.Errorf("look for events through an unlisted proxy: %w", err)
	}
	return list, n > 0, nil
}

// Create enters the proxy at address, and from then on pug believes what a proxy says about the project's visitors. It
// returns ErrAddress for an address that no proxy can have, ErrTaken when the project has it, even if there is no room for
// another, and ErrLimit when there isn't.
func (s *Service) Create(ctx context.Context, projectID, customerID, address string) (_ Endpoint, err error) {
	defer func() { recordFailure(ctx, "create", err) }()
	if address, err = ParseAddress(address); err != nil {
		return Endpoint{}, err
	}
	var row dbwrite.Endpoint
	err = s.change(ctx, projectID, func(read *dbread.Queries, write *dbwrite.Queries) error {
		room, err := read.RoomForEndpoint(ctx, dbread.RoomForEndpointParams{Address: address, ProjectID: projectID, Kind: kindProxy})
		if err != nil {
			return err
		}
		if room.Taken {
			return ErrTaken
		}
		if room.Entered >= MaxPerProject {
			return ErrLimit
		}
		row, err = write.CreateEndpoint(ctx, dbwrite.CreateEndpointParams{
			ID: xid.New().String(), ProjectID: projectID, Kind: kindProxy, Address: address, CreatedBy: postgres.NewText(customerID),
		})
		return err
	})
	if err != nil {
		return Endpoint{}, fmt.Errorf("create endpoint: %w", err)
	}
	return decode(dbread.Endpoint(row)), nil
}

// Delete removes a proxy or a name. Without another proxy, pug stops believing what a proxy says at once. A name stops working
// too, unless another project of the org has it. It returns ErrNotFound when the project has no such endpoint.
func (s *Service) Delete(ctx context.Context, projectID, id string) (err error) {
	defer func() { recordFailure(ctx, "delete", err) }()
	var deleted dbwrite.Endpoint
	err = s.change(ctx, projectID, func(_ *dbread.Queries, write *dbwrite.Queries) (err error) {
		deleted, err = write.DeleteEndpoint(ctx, dbwrite.DeleteEndpointParams{ProjectID: projectID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || deleted.Kind != kindName {
			return err
		}
		return write.MarkEdgeName(ctx, dbwrite.MarkEdgeNameParams{Name: deleted.Address, Target: deleted.Target})
	})
	if err != nil {
		return fmt.Errorf("delete endpoint: %w", err)
	}
	if deleted.Kind != kindName || !s.RunsNames() {
		return nil
	}
	// The name is gone from the project already, whether or not anybody waits for the answer. What fails here the job does.
	limited, cancel := context.WithTimeout(context.WithoutCancel(ctx), dropTimeout)
	defer cancel()
	if _, err := s.checker.dropName(limited, s.pg, deleted.Address); err != nil {
		recordFailure(ctx, "drop", err)
	}
	return nil
}

// change runs do in a transaction that also brings the project's row up to date, one at a time for each project.
func (s *Service) change(ctx context.Context, projectID string, do func(*dbread.Queries, *dbwrite.Queries) error) error {
	// Even after a failed commit, which may still have landed.
	defer s.projects.Refresh(ctx, projectID)
	return pgx.BeginFunc(ctx, s.pg, func(tx pgx.Tx) error {
		write := s.write.WithTx(tx)
		if err := write.LockProjectForEndpoints(ctx, projectID); err != nil {
			return err
		}
		if err := do(s.read.WithTx(tx), write); err != nil {
			return err
		}
		return write.SetProjectEndpoints(ctx, projectID)
	})
}

// EventsCame notes that an event came through the project's proxy at address just now, or by its name that address is. The
// event is in whatever becomes of this, so a failure is only logged.
func (s *Service) EventsCame(ctx context.Context, project *dbread.Project, address, proxy string) {
	// Every change of the list is one of the project too, so what was deleted and entered again doesn't wait.
	if !s.noted.due(project.ID+" "+address, project.UpdateTime.Time, time.Now()) {
		return
	}
	// The SDK may be gone already: a page that closes doesn't wait for the answer.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventTimeout)
	defer cancel()
	err := s.write.SetEndpointEvent(ctx, dbwrite.SetEndpointEventParams{Proxy: proxy, ProjectID: project.ID, Address: address})
	if err != nil {
		recordFailure(ctx, "event", fmt.Errorf("note an event through an endpoint of project %s: %w", project.ID, err))
	}
}

// UnlistedCame notes that an event came through a proxy to a project that has none. It logs a failure, as EventsCame does.
func (s *Service) UnlistedCame(ctx context.Context, projectID string) {
	if !s.noted.due(projectID, time.Time{}, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventTimeout)
	defer cancel()
	if err := s.redis.Set(ctx, unlistedKey+projectID, 1, unlistedTTL).Err(); err != nil {
		recordFailure(ctx, "event", fmt.Errorf("note an unlisted proxy of project %s: %w", projectID, err))
	}
}

// throttle lets one of a kind through each minute, so that a busy site doesn't cost a write for each call. Its keys are
// projects and addresses that somebody entered, so nobody outside can make it grow.
type throttle struct {
	mu   sync.Mutex
	last map[string]mark
}

// mark is when one was let through, and the version of what it was about.
type mark struct{ at, version time.Time }

func (t *throttle) due(key string, version, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.last[key]; ok && last.version.Equal(version) && now.Sub(last.at) < time.Minute {
		return false
	}
	if t.last == nil {
		t.last = map[string]mark{}
	}
	t.last[key] = mark{now, version}
	return true
}

func decode(row dbread.Endpoint) Endpoint {
	return Endpoint{
		ID: row.ID, Address: row.Address, Target: row.Target, FoundTarget: row.FoundTarget, Proxy: row.Proxy,
		Problem: Problem(row.Problem), ProblemTime: row.ProblemTime.Time, ProblemCount: int(row.ProblemCount),
		AnswerTime: row.AnswerTime.Time, CheckTime: row.CheckTime.Time, CreateTime: row.CreateTime.Time, EventTime: row.EventTime.Time,
		Told: row.Told, Telling: row.Telling, StopToldTime: row.StopToldTime.Time,
	}
}

// answers are the errors that only tell the caller something.
var answers = []error{ErrAddress, ErrNotFound, ErrLimit, ErrTaken, ErrName, ErrNameLimit, ErrNoNames}

// recordFailure logs and records an error that a method returns, but not one that only answers the caller.
func recordFailure(ctx context.Context, op string, err error) {
	if err == nil || slices.ContainsFunc(answers, func(answer error) bool { return errors.Is(err, answer) }) {
		return
	}
	slog.ErrorContext(ctx, "endpoint "+op+" failed", slogx.Error(err))
	telemetry.RecordError(ctx, err)
}
