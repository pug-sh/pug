package endpoints

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/pug-sh/pug/internal/httpx"
)

const (
	// serversAsked is how many of a domain's name servers pug asks at most. Each of them has the same records.
	serversAsked = 3
	// maxHops is how many records pug follows from one to the next.
	maxHops = 5
)

// cloudflareRanges are the addresses that a name at Cloudflare shows while its proxy is on, from
// https://www.cloudflare.com/ips/ on 2027-01-01.
var cloudflareRanges = prefixes(
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18",
	"190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
)

func prefixes(all ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(all))
	for i, one := range all {
		out[i] = netip.MustParsePrefix(one)
	}
	return out
}

func notCloudflares(addr netip.Addr) bool {
	return !slices.ContainsFunc(cloudflareRanges, func(p netip.Prefix) bool { return p.Contains(addr.Unmap()) })
}

// records finds out where the DNS records of customers' names lead.
type records struct {
	resolver *net.Resolver // the server's own
	// dial connects to a domain's name server, which somebody else chose.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
	time time.Duration // for one look
	// serverTime is how long of it one name server has to answer.
	serverTime time.Duration
}

// newRecords gives a look less time than lies between two checks of an endpoint, so that nobody can have pug look for one
// name many times at once.
func newRecords() records {
	return records{resolver: net.DefaultResolver, dial: httpx.DialNameServer, time: 4 * time.Second, serverTime: time.Second}
}

// look says what is wrong with the DNS record at name, which has to lead to target, and what it holds instead. A record about
// which nobody says anything counts as none. It returns an error only when ctx is over, which says nothing about the record.
func (r records) look(ctx context.Context, name, target string) (problem Problem, found string, err error) {
	limited, cancel := context.WithTimeout(ctx, r.time)
	defer cancel()
	found, addrs := r.follow(limited, name)
	next := found
	for hop := 1; next != "" && next != target && hop < maxHops; hop++ {
		next, _ = r.follow(limited, next)
	}
	if next == target {
		return "", "", nil
	}
	if err := ended(ctx); err != nil {
		return "", "", err
	}
	other := slices.IndexFunc(addrs, notCloudflares)
	switch {
	case found != "":
		return ProblemOtherTarget, found, nil
	case len(addrs) == 0:
		return ProblemNoRecord, "", nil
	case other < 0:
		return ProblemProxied, "", nil
	}
	return ProblemOtherTarget, addrs[other].String(), nil
}

// ended returns why ctx is over, or nil while it isn't. A name server's connection has ctx's deadline as its own, and can end by
// it a moment before ctx.Err() says so.
func ended(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// follow returns where the CNAME record at name leads, or the addresses there if it has none. It asks the name servers of the
// domain before any other. Others keep what they once heard, also that there is no record, and people have pug look before they
// have added it.
func (r records) follow(ctx context.Context, name string) (target string, addrs []netip.Addr) {
	for _, server := range r.servers(ctx, name) {
		limited, cancel := context.WithTimeout(ctx, r.serverTime)
		target, addrs, err := ask(limited, r.only(server), name)
		cancel()
		if err == nil {
			return target, addrs
		}
	}
	target, addrs, _ = ask(ctx, r.resolver, name)
	return target, addrs
}

// servers returns the name servers that know name. They aren't looked for at name itself, where the question would follow its
// record to somebody else's.
func (r records) servers(ctx context.Context, name string) []string {
	domain, err := publicsuffix.EffectiveTLDPlusOne(name)
	if err != nil {
		return nil
	}
	for name != domain {
		_, name, _ = strings.Cut(name, ".")
		found, _ := r.resolver.LookupNS(ctx, name+".")
		if len(found) == 0 {
			continue
		}
		servers := make([]string, min(len(found), serversAsked))
		for i := range servers {
			servers[i] = strings.TrimSuffix(found[i].Host, ".")
		}
		return servers
	}
	return nil
}

// only is a resolver that asks one name server.
func (r records) only(server string) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return r.dial(ctx, network, net.JoinHostPort(server, "53"))
	}}
}

// ask returns an error when resolver can't say. That there is nothing at name is an answer.
func ask(ctx context.Context, resolver *net.Resolver, name string) (target string, addrs []netip.Addr, err error) {
	// It returns the first CNAME on the way and not where they end, and name itself if there is none.
	target, err = resolver.LookupCNAME(ctx, name+".")
	if err == nil {
		if target = strings.ToLower(strings.TrimSuffix(target, ".")); target != name {
			return target, nil, nil
		}
		addrs, err = resolver.LookupNetIP(ctx, "ip", name+".")
	}
	if failure, ok := errors.AsType[*net.DNSError](err); ok && failure.IsNotFound {
		err = nil
	}
	return "", addrs, err
}
