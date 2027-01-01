package endpoints

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/httpx"
	"github.com/pug-sh/pug/internal/visitor"
)

const (
	checkPath = "/public.endpoint.v1.EndpointService/Check"
	// checkTimeout is the longest that a proxy may take to answer.
	checkTimeout = 10 * time.Second
	// maxAnswerBytes is many times what a right answer has.
	maxAnswerBytes = 4 << 10
)

// Config is what the server and the job that checks endpoints have to agree on.
type Config struct {
	// For a self-hosted server whose customers' proxies are on an internal network.
	AllowPrivate bool `env:"PUG_PROXY_ALLOW_PRIVATE"`
	// For names on customers' own domains, which Cloudflare for SaaS answers in a zone of pug's. All three, or none.
	NamesDomain string `env:"PUG_NAMES_DOMAIN"`
	NamesZoneID string `env:"PUG_NAMES_CLOUDFLARE_ZONE_ID"`
	NamesToken  string `env:"PUG_NAMES_CLOUDFLARE_API_TOKEN"`
}

// Prover signs a challenge, so that pug knows its own answer from another pug's.
type Prover struct{ key []byte }

// NewProver makes the key from the server's secret, for this alone: whoever has signatures made with it, as anybody can,
// gets nothing else to pass.
func NewProver(secret []byte) (Prover, error) {
	key, err := hkdf.Key(sha256.New, secret, nil, "pug endpoint check", sha256.Size)
	if err != nil {
		return Prover{}, fmt.Errorf("derive the key of the endpoint check: %w", err)
	}
	return Prover{key: key}, nil
}

func (p Prover) Prove(challenge []byte) []byte {
	mac := hmac.New(sha256.New, p.key)
	mac.Write(challenge)
	return mac.Sum(nil)
}

// Checker calls proxies.
type Checker struct {
	prover Prover
	client *http.Client
	own    *http.Client // for pug's own address, which an operator chose
	names  *names       // nil on a server that runs none
}

// NewChecker returns a Checker that reaches private addresses only if cfg allows it: an address is whatever an admin of some
// project typed. It returns an error for settings that don't fit together.
func NewChecker(prover Prover, cfg Config) (Checker, error) {
	names, err := newNames(cfg)
	if err != nil {
		return Checker{}, err
	}
	client := httpx.NewGuardedClient(checkTimeout, cfg.AllowPrivate)
	// A site that sends the call elsewhere has no proxy at this address.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return Checker{prover: prover, client: client, own: httpx.NewClient(checkTimeout), names: names}, nil
}

// outcome is what a check found out about an endpoint.
type outcome struct {
	problem     Problem
	proxy       string // a proxy's kind and version, or ""
	setsCookie  bool   // whether the answer does
	foundTarget string // what a name's record held instead of its target, or ""
}

// call asks the proxy at address which pug it leads to. It returns an error only when the call itself couldn't be made or was
// given up, which says nothing about the proxy.
func (c Checker) call(ctx context.Context, address string) (outcome, error) {
	return c.ask(ctx, c.client, "https://"+address)
}

func (c Checker) ask(ctx context.Context, client *http.Client, url string) (outcome, error) {
	challenge := make([]byte, 32)
	_, _ = rand.Read(challenge) // it never fails
	body, err := proto.Marshal(endpointv1.CheckRequest_builder{Challenge: challenge}.Build())
	if err != nil {
		return outcome{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+checkPath, bytes.NewReader(body))
	if err != nil {
		return outcome{}, err
	}
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("User-Agent", httpx.UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return outcome{problem: ProblemUnreachable}, ctx.Err()
	}
	defer func() { _ = resp.Body.Close() }()
	if problem := judge(resp); problem != "" {
		return outcome{problem: problem}, nil
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return outcome{problem: ProblemUnreachable}, ctx.Err()
	}
	var answer endpointv1.CheckResponse
	if proto.Unmarshal(body, &answer) != nil || len(answer.GetProof()) == 0 {
		return outcome{problem: ProblemOtherAnswer}, nil
	}
	if !hmac.Equal(answer.GetProof(), c.prover.Prove(challenge)) {
		return outcome{problem: ProblemOtherPug}, nil
	}
	out := outcome{setsCookie: resp.Header.Get("Set-Cookie") != ""}
	if !answer.GetVisitorPassedOn() {
		out.problem = ProblemNoVisitor
	}
	if proxy := answer.GetProxy(); visitor.IsProxy(proxy) { // the proof doesn't cover it
		out.proxy = proxy
	}
	return out, nil
}

// judge says what is wrong with an answer before its body is read.
func judge(resp *http.Response) Problem {
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case resp.Header.Get("Cf-Mitigated") != "": // Cloudflare's bot protection, whatever the status
		return ProblemRefused
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusTooManyRequests:
		return ProblemRefused
	case resp.StatusCode >= 500: // the site is down, or its proxy can't reach pug
		return ProblemUnreachable
	case resp.StatusCode != http.StatusOK || kind != "application/proto":
		return ProblemOtherAnswer
	}
	return ""
}

// check finds out how e is doing. It returns an error when it couldn't, which says nothing about e. With errCloudflare there is
// an outcome all the same. names has to be set for a name.
func (c Checker) check(ctx context.Context, pg *pgxpool.Pool, e Endpoint) (outcome, error) {
	if e.isName() {
		return c.checkName(ctx, pg, e)
	}
	return c.call(ctx, e.Address)
}

// Check calls an endpoint now, and returns how it is doing since. Within a few seconds of the last call it returns only what
// that one found, so that nobody can make pug call a site many times. Whoever entered the endpoint needs no email once
// customerID, who asked, is that person and sees that it works. It returns ErrNotFound when the project has no such endpoint.
func (s *Service) Check(ctx context.Context, projectID, customerID, id string) (_ Endpoint, err error) {
	defer func() { recordFailure(ctx, "check", err) }()
	e, err := s.check(ctx, projectID, id)
	if err != nil || !e.works(time.Now()) {
		return e, err
	}
	seen, err := s.write.SetEndpointSeen(ctx, dbwrite.SetEndpointSeenParams{ID: id, CustomerID: customerID})
	if err != nil {
		return Endpoint{}, fmt.Errorf("note who saw endpoint %s: %w", id, err)
	}
	if seen > 0 {
		e.Told, e.Telling = toldWorks, false
	}
	return e, nil
}

func (s *Service) check(ctx context.Context, projectID, id string) (Endpoint, error) {
	due, err := s.write.StartEndpointCheck(ctx, dbwrite.StartEndpointCheckParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.get(ctx, projectID, id)
	}
	if err != nil {
		return Endpoint{}, fmt.Errorf("start the check of endpoint %s: %w", id, err)
	}
	e := decode(dbread.Endpoint(due))
	if e.isName() && !s.RunsNames() {
		return e, nil
	}
	out, err := s.checker.check(ctx, s.pg, e)
	if errors.Is(err, errCloudflare) { // nobody else can do anything about that
		recordFailure(ctx, "check", err)
		err = nil
	}
	if err != nil {
		return Endpoint{}, fmt.Errorf("check endpoint %s: %w", id, err)
	}
	row, err := s.write.SetEndpointCheck(ctx, dbwrite.SetEndpointCheckParams{
		Problem: string(out.problem), FailsAnew: e.failsAnew(out.problem, time.Now()), Proxy: out.proxy, FoundTarget: out.foundTarget,
		ProjectID: projectID, ID: id, CheckTime: due.CheckTime,
	})
	if errors.Is(err, pgx.ErrNoRows) { // another check has begun since, or the endpoint is gone
		return s.get(ctx, projectID, id)
	}
	if err != nil {
		return Endpoint{}, fmt.Errorf("note the check of endpoint %s: %w", id, err)
	}
	return decode(dbread.Endpoint(row)), nil
}

// get returns an endpoint as pug last found it, or ErrNotFound.
func (s *Service) get(ctx context.Context, projectID, id string) (Endpoint, error) {
	row, err := s.read.GetEndpoint(ctx, dbread.GetEndpointParams{ProjectID: projectID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return Endpoint{}, ErrNotFound
	}
	if err != nil {
		return Endpoint{}, fmt.Errorf("read endpoint %s: %w", id, err)
	}
	return decode(row), nil
}
