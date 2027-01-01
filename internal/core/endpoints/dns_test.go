package endpoints

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// nameServer is a DNS server on this machine. It knows records such as "data.example.com CNAME shops.example.net".
type nameServer struct {
	addr    string
	mu      sync.Mutex
	records []string
	refuses bool   // every question, as one does that isn't the domain's
	silent  string // it never answers a question about this name, nor about any if it is "*"
	first   func() // what it does before it answers
	asked   atomic.Int32
}

func (s *nameServer) start(t *testing.T) *nameServer {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	s.addr = conn.LocalAddr().String()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var m dnsmessage.Message
			if err := m.Unpack(buf[:n]); err != nil || len(m.Questions) != 1 {
				continue
			}
			s.asked.Add(1)
			name := strings.TrimSuffix(strings.ToLower(m.Questions[0].Name.String()), ".")
			if s.silent == "*" || s.silent == name {
				continue
			}
			s.answer(&m, name)
			if b, err := m.Pack(); err == nil {
				_, _ = conn.WriteTo(b, from)
			}
		}
	}()
	return s
}

// does has it do something before each answer.
func (s *nameServer) does(first func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.first = first
}

// has gives it other records.
func (s *nameServer) has(records ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = records
}

// answer turns a question into its answer. Like any name server, it says where a CNAME leads whatever it is asked for, and goes
// on from there as far as its own records go.
func (s *nameServer) answer(m *dnsmessage.Message, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first != nil {
		s.first()
	}
	question := m.Questions[0]
	m.Response, m.Authoritative, m.Additionals = true, true, nil
	if s.refuses {
		m.Authoritative, m.RCode = false, dnsmessage.RCodeRefused
		return
	}
	known := false
	for next := name; next != ""; {
		at := next
		next = ""
		for _, record := range s.records {
			owner, kind, value := cut(record)
			if !strings.EqualFold(owner, at) {
				continue
			}
			known = true
			header := dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(owner + "."), Class: dnsmessage.ClassINET, TTL: 60}
			var body dnsmessage.ResourceBody
			switch kind {
			case "CNAME":
				header.Type, body = dnsmessage.TypeCNAME, &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(value + ".")}
				if question.Type != dnsmessage.TypeCNAME && len(m.Answers) < 8 {
					next = value
				}
			case "A":
				header.Type, body = dnsmessage.TypeA, &dnsmessage.AResource{A: netip.MustParseAddr(value).As4()}
			case "AAAA":
				header.Type, body = dnsmessage.TypeAAAA, &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr(value).As16()}
			case "NS":
				header.Type, body = dnsmessage.TypeNS, &dnsmessage.NSResource{NS: dnsmessage.MustNewName(value + ".")}
			default:
				header.Type, body = dnsmessage.TypeTXT, &dnsmessage.TXTResource{TXT: []string{value}}
			}
			if header.Type == question.Type || kind == "CNAME" {
				m.Answers = append(m.Answers, dnsmessage.Resource{Header: header, Body: body})
			}
		}
	}
	if !known {
		m.RCode = dnsmessage.RCodeNameError
	}
}

func cut(record string) (owner, kind, value string) {
	owner, rest, _ := strings.Cut(record, " ")
	kind, value, _ = strings.Cut(rest, " ")
	return owner, kind, value
}

// lookAt returns records that find a name server by its name in servers, and take resolver for the server's own.
func lookAt(resolver *nameServer, servers map[string]*nameServer) records {
	return records{
		resolver: &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, resolver.addr)
		}},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			server, ok := servers[strings.TrimSuffix(address, ":53")]
			if !ok {
				return nil, fmt.Errorf("no name server at %s", address)
			}
			return new(net.Dialer).DialContext(ctx, network, server.addr)
		},
		time: 2 * time.Second, serverTime: 100 * time.Millisecond,
	}
}

const (
	theName   = "data.example.com"
	theTarget = "85jcqi7v37.names.example.net"
)

func TestLook(t *testing.T) {
	right := "data.example.com CNAME " + theTarget
	for _, tc := range []struct {
		name     string
		own      []string // what the name servers of example.com know
		resolver []string // what the server's own resolver says of anything else than who they are
		refuse   bool     // whether those of example.com refuse to answer
		silent   bool     // or never do
		problem  Problem
		found    string
	}{
		{name: "the right target", own: []string{right}},
		{name: "in capitals", own: []string{"Data.Example.com CNAME " + strings.ToUpper(theTarget)}},
		{name: "behind another name of the domain", own: []string{"data.example.com CNAME pug.example.com", "pug.example.com CNAME " + theTarget}},
		{name: "behind a name of another domain", own: []string{"data.example.com CNAME data.example.org"}, resolver: []string{"data.example.org CNAME " + theTarget}},
		{name: "no record", problem: ProblemNoRecord},
		{name: "no record, but a text", own: []string{"data.example.com TXT hello"}, problem: ProblemNoRecord},
		{name: "deleted a moment ago", resolver: []string{right}, problem: ProblemNoRecord},
		{name: "another target", own: []string{"data.example.com CNAME Shops.example.net"}, problem: ProblemOtherTarget, found: "shops.example.net"},
		{name: "another target, which leads on", own: []string{"data.example.com CNAME a.example.com", "a.example.com CNAME b.example.com"},
			problem: ProblemOtherTarget, found: "a.example.com"},
		{name: "in a circle", own: []string{"data.example.com CNAME a.example.com", "a.example.com CNAME data.example.com"},
			problem: ProblemOtherTarget, found: "a.example.com"},
		{name: "another org's target", own: []string{"data.example.com CNAME a7tn2em2ht.names.example.net"},
			problem: ProblemOtherTarget, found: "a7tn2em2ht.names.example.net"},
		{name: "a target below the right one", own: []string{"data.example.com CNAME x." + theTarget}, problem: ProblemOtherTarget, found: "x." + theTarget},
		{name: "an address", own: []string{"data.example.com A 203.0.113.7"}, problem: ProblemOtherTarget, found: "203.0.113.7"},
		{name: "an IPv6 address", own: []string{"data.example.com AAAA 2001:db8::7"}, problem: ProblemOtherTarget, found: "2001:db8::7"},
		{name: "only Cloudflare's addresses", own: []string{"data.example.com A 104.16.1.1", "data.example.com AAAA 2606:4700::6810:101"}, problem: ProblemProxied},
		{name: "one of Cloudflare's and another", own: []string{"data.example.com A 104.16.1.1", "data.example.com A 203.0.113.7"},
			problem: ProblemOtherTarget, found: "203.0.113.7"},
		// Many services run on Cloudflare, so its addresses at the end of another name say nothing.
		{name: "another target with Cloudflare's addresses", own: []string{"data.example.com CNAME shops.example.net"}, resolver: []string{"shops.example.net A 104.16.1.1"},
			problem: ProblemOtherTarget, found: "shops.example.net"},
		{name: "name servers that refuse", resolver: []string{right}, refuse: true},
		{name: "name servers that are down", resolver: []string{right}, silent: true},
		{name: "nobody says", refuse: true, problem: ProblemNoRecord},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := &nameServer{records: tc.own, refuses: tc.refuse}
			if tc.silent {
				own.silent = "*"
			}
			resolver := &nameServer{records: append([]string{"example.com NS ns1.example.net", "example.com NS ns2.example.net"}, tc.resolver...)}
			servers := map[string]*nameServer{"ns1.example.net": own.start(t), "ns2.example.net": own}
			problem, found, err := lookAt(resolver.start(t), servers).look(t.Context(), theName, theTarget)
			if problem != tc.problem || found != tc.found || err != nil {
				t.Errorf("look = %q, %q, %v; want %q, %q", problem, found, err, tc.problem, tc.found)
			}
		})
	}
}

// A part of a domain can have name servers of its own, and only these know the names in it.
func TestLookAsksTheNearestNameServers(t *testing.T) {
	const name = "data.shop.example.com"
	domain := (&nameServer{records: []string{name + " CNAME wrong.example.net"}}).start(t)
	shop := (&nameServer{records: []string{name + " CNAME " + theTarget}}).start(t)
	resolver := (&nameServer{records: []string{"example.com NS ns.example.net", "shop.example.com NS ns.shop.example.com"}}).start(t)
	servers := map[string]*nameServer{"ns.example.net": domain, "ns.shop.example.com": shop}
	if problem, found, err := lookAt(resolver, servers).look(t.Context(), name, theTarget); problem != "" || found != "" || err != nil {
		t.Errorf("look = %q, %q, %v; want the right target", problem, found, err)
	}
	if n := domain.asked.Load(); n != 0 {
		t.Errorf("the domain's own name server was asked %d times", n)
	}
	// Without name servers of its own, the part is the domain's.
	resolver.has("example.com NS ns.example.net")
	if problem, found, err := lookAt(resolver, servers).look(t.Context(), name, theTarget); problem != ProblemOtherTarget || found != "wrong.example.net" || err != nil {
		t.Errorf("look = %q, %q, %v; want what the domain's name server says", problem, found, err)
	}
}

// Records can lead in a circle, or on and on. Each step costs pug a few questions.
func TestLookTakesFewSteps(t *testing.T) {
	own := (&nameServer{records: []string{"data.example.com CNAME a.example.com", "a.example.com CNAME data.example.com"}}).start(t)
	resolver := (&nameServer{records: []string{"example.com NS ns1.example.net"}}).start(t)
	if problem, _, err := lookAt(resolver, map[string]*nameServer{"ns1.example.net": own}).look(t.Context(), theName, theTarget); problem != ProblemOtherTarget || err != nil {
		t.Errorf("look = %q, %v; want another target", problem, err)
	}
	// Go's resolver asks for both kinds of addresses and for the CNAME, each at once.
	if n := own.asked.Load(); n > 3*maxHops {
		t.Errorf("the name server was asked %d times, want %d at most", n, 3*maxHops)
	}
}

// late is a context that doesn't notice when its time is over. Every context takes a moment for that, and a connection, which has
// the same deadline, can be sooner.
type late struct {
	context.Context
	deadline time.Time
}

func (l late) Deadline() (time.Time, bool) { return l.deadline, true }

// The servers of a domain are somebody else's, and may take their time on purpose.
func TestLookGivesUp(t *testing.T) {
	own := (&nameServer{silent: "*"}).start(t)
	resolver := (&nameServer{records: []string{"example.com NS ns1.example.net"}, silent: theName}).start(t)
	r := lookAt(resolver, map[string]*nameServer{"ns1.example.net": own})
	r.time = 300 * time.Millisecond
	began := time.Now()
	if problem, found, err := r.look(t.Context(), theName, theTarget); problem != ProblemNoRecord || found != "" || err != nil {
		t.Errorf("look = %q, %q, %v; want no record", problem, found, err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("it took %s, want 300ms", took)
	}
	// Whoever asked is gone, or has no more time. Neither says anything about the record.
	gone, leave := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, leave)
	if problem, _, err := r.look(gone, theName, theTarget); problem != "" || !errors.Is(err, context.Canceled) {
		t.Errorf("nobody waits any more: %q, %v; want the context's error", problem, err)
	}
	hurried := late{t.Context(), time.Now().Add(50 * time.Millisecond)}
	if problem, _, err := r.look(hurried, theName, theTarget); problem != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the time is over: %q, %v; want the context's error", problem, err)
	}

	// Two checks of an endpoint are at least 5 seconds apart, so a look is over before the next one begins.
	if r := newRecords(); r.time != 4*time.Second || r.serverTime != time.Second {
		t.Errorf("a look takes up to %s, and %s for each name server; want 4s and 1s", r.time, r.serverTime)
	}
}
