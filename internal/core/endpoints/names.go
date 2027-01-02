package endpoints

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/xid"
	"golang.org/x/net/publicsuffix"

	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/domainname"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	// MaxNames is the most names that the projects of an org have together. One that two of them have counts once.
	MaxNames = 10
	// dropTimeout is how long somebody who deletes a name waits for Cloudflare at most.
	dropTimeout = 10 * time.Second
	// givenUpAfter is how long a name can fail, for whatever reason, before pug has Cloudflare delete it once its record is
	// wrong. If the customer's domain is at Cloudflare too, the name may lead here until then, wherever the record leads. Once
	// the record is right again, the next check sets the name up again.
	givenUpAfter = 30 * 24 * time.Hour
)

var (
	// ErrName is a name that pug can't run.
	ErrName = errors.New("not a name that can lead to pug")
	// ErrNameLimit is a create in an org that has MaxNames names.
	ErrNameLimit = errors.New("org has all the names it can have")
	// ErrNoNames is a create on a server that runs no names.
	ErrNoNames = errors.New("this server runs no names")
)

// names is what it takes to run names on customers' own domains.
type names struct {
	domain  string // what the targets of their records are below
	records records
	zone    *zone
}

// newNames returns nil for a server that runs none.
func newNames(cfg Config) (*names, error) {
	// Secrets mounted from files often end in a newline.
	raw, zoneID, token := strings.TrimSpace(cfg.NamesDomain), strings.TrimSpace(cfg.NamesZoneID), strings.TrimSpace(cfg.NamesToken)
	if raw == "" && zoneID == "" && token == "" {
		return nil, nil
	}
	for _, setting := range []struct{ name, value string }{
		{"PUG_NAMES_DOMAIN", raw}, {"PUG_NAMES_CLOUDFLARE_ZONE_ID", zoneID}, {"PUG_NAMES_CLOUDFLARE_API_TOKEN", token},
	} {
		if setting.value == "" {
			return nil, fmt.Errorf("%s isn't set. Names on customers' domains take all three PUG_NAMES_ settings, and a server that runs none has none of them", setting.name)
		}
	}
	domain, err := domainname.Normalize(raw)
	if err != nil {
		return nil, fmt.Errorf("PUG_NAMES_DOMAIN has to be a domain such as example.net: %w", err)
	}
	return &names{domain: domain, records: newRecords(), zone: newZone(zoneID, token)}, nil
}

// RunsNames reports whether this server runs names on customers' domains. Without its settings there are none to enter.
func (c Checker) RunsNames() bool { return c.names != nil }

// RunsNames reports whether the service's server runs names on customers' domains.
func (s *Service) RunsNames() bool { return s.checker.RunsNames() }

// OrgHasNames reports whether a live project of the org has a name. A server that runs none has none, whatever the table holds.
func (s *Service) OrgHasNames(ctx context.Context, orgID string) (_ bool, err error) {
	if !s.RunsNames() {
		return false, nil
	}
	defer func() { recordFailure(ctx, "names", err) }()
	has, err := s.read.OrgHasNames(ctx, orgID)
	if err != nil {
		return false, fmt.Errorf("look for names of org %s: %w", orgID, err)
	}
	return has, nil
}

// ParseName returns a name that somebody typed or pasted, as data.example.com. It returns ErrName for one that can't lead to
// pug, and for one at www., where a site is that would be gone. domain is pug's own, where the names lead.
func ParseName(raw, domain string) (string, error) {
	u, name, err := parseURL(raw)
	if err != nil || strings.Contains(u.Host, ":") || u.Path != "" && u.Path != "/" {
		return "", ErrName
	}
	// The ending has to be a real one. Inside a cluster the resolver also knows names such as db.svc.cluster.local, and pug
	// shows what it finds at a name.
	if suffix, icann := publicsuffix.PublicSuffix(name); !icann && !strings.Contains(suffix, ".") {
		return "", ErrName
	}
	// Only below a domain can a record lead to another name.
	if registered, err := publicsuffix.EffectiveTLDPlusOne(name); err != nil || registered == name {
		return "", ErrName
	}
	if strings.HasPrefix(name, "www.") || name == domain || strings.HasSuffix(name, "."+domain) {
		return "", ErrName
	}
	return name, nil
}

// nameTarget returns where the DNS record at name has to lead. It is another one for each org, so the record says whose the
// name is, and it always stays the same, since customers have it in their DNS.
func nameTarget(orgID, name, domain string) string {
	sum := sha256.Sum256([]byte("pug endpoint name\x00" + orgID + "\x00" + name))
	return strings.ToLower(base32.HexEncoding.EncodeToString(sum[:])[:10]) + "." + domain
}

// checkName looks where the record of e's name leads, and calls pug through the name once that is its target. When nobody
// answers, it has Cloudflare set the name up, if it hasn't asked Cloudflare about it just before. It returns an error when it
// couldn't find out, which says nothing about the name. With errCloudflare there is an outcome all the same.
func (c Checker) checkName(ctx context.Context, pg *pgxpool.Pool, e Endpoint) (outcome, error) {
	write := dbwrite.New(pg)
	problem, found, err := c.names.records.look(ctx, e.Address, e.Target)
	if err != nil {
		return outcome{}, err
	}
	recordRight := problem == ""
	// Once the name works, Cloudflare's proxy may be on. Where the record leads pug can only know from before.
	if !recordRight && problem != ProblemProxied {
		return outcome{problem: problem, foundTarget: found}, nil
	}
	// Before Cloudflare hears of the name, so that pug never forgets to have it deleted.
	taken, err := write.TakeEdgeName(ctx, dbwrite.TakeEdgeNameParams{ID: e.ID, RecordRight: recordRight})
	if err != nil {
		return outcome{}, fmt.Errorf("take a name: %w", err)
	}
	if taken == 0 { // what still answers there may be gone in a moment
		if recordRight {
			problem = e.lastKnown(ProblemInternal)
		}
		return outcome{problem: problem}, nil
	}
	out, err := c.call(ctx, e.Address)
	if err != nil {
		return outcome{}, err
	}
	switch {
	case out.problem == "", out.problem == ProblemNoVisitor: // nobody has to pass the visitor on, since the calls come from Cloudflare
		problem = ""
	case recordRight:
		problem, err = c.setUpName(ctx, write, e, ProblemInternal, true)
	default: // the customer's own proxy may be at fault
		problem, err = c.setUpName(ctx, write, e, out.problem, false)
	}
	if err != nil {
		return outcome{problem: problem}, err
	}
	// The customer's own proxy may set a cookie, and so may Cloudflare's page for a name that it doesn't have yet.
	if out.setsCookie && recordRight && (problem == "" || problem == ProblemInternal) {
		recordFailure(ctx, "check", fmt.Errorf("an answer by the name of endpoint %s sets a cookie, and pug promises that none does", e.ID))
	}
	return outcome{problem: problem}, nil
}

// setUpName has Cloudflare set up e's name, which doesn't answer, unless pug asked Cloudflare about it just before. It returns
// what Cloudflare says is missing, or found if nothing is. With errCloudflare there is a problem all the same.
func (c Checker) setUpName(ctx context.Context, write *dbwrite.Queries, e Endpoint, found Problem, recordRight bool) (Problem, error) {
	started, err := write.StartEdgeNameSetup(ctx, e.Address)
	if err != nil {
		return "", fmt.Errorf("start to set up a name: %w", err)
	}
	if started == 0 {
		return e.lastKnown(found), nil
	}
	missing, err := c.names.zone.setUp(ctx, e.Address, recordRight)
	if err != nil {
		return e.lastKnown(found), fmt.Errorf("set up a name: %w", err)
	}
	if missing != "" {
		return missing, nil
	}
	return found, nil
}

// lastKnown returns what is wrong with a name that doesn't answer, as far as pug knows without asking Cloudflare: what that said
// was missing the last time, or else found.
func (e Endpoint) lastKnown(found Problem) Problem {
	switch {
	case e.Problem == ProblemCertificate, e.Problem == ProblemCAA, e.Problem == ProblemNameRefused:
		return e.Problem
	case found == ProblemInternal && (e.Problem == "" || e.Problem.inDNS()): // Cloudflare may not have the name yet
		return ProblemCertificate
	}
	return found
}

// dropName has Cloudflare delete a name that somebody deleted, or that pug gave up, and reports whether it did. It leaves one
// that a project needs, and one about which pug has only just asked Cloudflare. Until Cloudflare has deleted the name, pug
// remembers that it has to.
func (c Checker) dropName(ctx context.Context, pg *pgxpool.Pool, name string) (dropped bool, err error) {
	write := dbwrite.New(pg)
	started, err := write.StartEdgeNameDrop(ctx, dbwrite.StartEdgeNameDropParams{
		Name: name, GivenUpSince: postgres.NewTimestamptz(time.Now().Add(-givenUpAfter)),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err == nil {
		err = c.names.zone.remove(ctx, name)
	}
	if err == nil {
		err = write.DeleteEdgeName(ctx, dbwrite.DeleteEdgeNameParams{Name: name, NextAskTime: started})
	}
	if err != nil {
		return false, fmt.Errorf("drop a name: %w", err)
	}
	return true, nil
}

// CreateName enters a name on the customer's own domain, which waits for its DNS record from then on. It returns ErrNoNames on
// a server that runs none, ErrName for one that can't lead to pug, ErrTaken when the project has it, even if there is no room
// for another, and ErrNameLimit when there isn't. Nobody else's claim to a name is in the way: the record decides.
func (s *Service) CreateName(ctx context.Context, project *dbread.Project, customerID, name string) (_ Endpoint, err error) {
	defer func() { recordFailure(ctx, "create", err) }()
	if !s.RunsNames() {
		return Endpoint{}, ErrNoNames
	}
	if name, err = ParseName(name, s.checker.names.domain); err != nil {
		return Endpoint{}, err
	}
	var row dbwrite.Endpoint
	err = s.change(ctx, project.ID, func(read *dbread.Queries, write *dbwrite.Queries) error {
		if err := write.LockNames(ctx, project.ID); err != nil {
			return err
		}
		room, err := read.RoomForName(ctx, dbread.RoomForNameParams{Name: name, ProjectID: project.ID, OrgID: project.OrgID})
		if err != nil {
			return err
		}
		if room.Taken {
			return ErrTaken
		}
		if room.Entered >= MaxNames {
			return ErrNameLimit
		}
		row, err = write.CreateEndpoint(ctx, dbwrite.CreateEndpointParams{
			ID: xid.New().String(), ProjectID: project.ID, Kind: kindName, Address: name,
			Target: nameTarget(project.OrgID, name, s.checker.names.domain), CreatedBy: postgres.NewText(customerID),
		})
		return err
	})
	if err != nil {
		return Endpoint{}, fmt.Errorf("create name: %w", err)
	}
	return decode(dbread.Endpoint(row)), nil
}
