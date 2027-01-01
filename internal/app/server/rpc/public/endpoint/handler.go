// Package endpoint serves public.endpoint.v1, which says what of a call arrives here by way of the address that it was made
// at (docs/architecture/own-domain.md).
package endpoint

import (
	"context"
	"net/http"
	"net/netip"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	endpointv1 "github.com/pug-sh/pug/internal/gen/proto/public/endpoint/v1"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/visitor"
)

// sharedAddresses are those that a provider gives to many customers at once (RFC 6598). netip calls them public.
var sharedAddresses = netip.MustParsePrefix("100.64.0.0/10")

type Server struct {
	prover       coreendpoints.Prover
	allowPrivate bool
}

// NewServer proves with prover that an answer is this pug's. With allowPrivate, a private address counts as a visitor's, as
// it is one for a pug that serves an internal network.
func NewServer(prover coreendpoints.Prover, allowPrivate bool) *Server {
	return &Server{prover: prover, allowPrivate: allowPrivate}
}

// Check tells the caller only what came with its own call.
func (s *Server) Check(_ context.Context, req *connect.Request[endpointv1.CheckRequest]) (*connect.Response[endpointv1.CheckResponse], error) {
	answer := endpointv1.CheckResponse_builder{VisitorPassedOn: proto.Bool(false)}
	if challenge := req.Msg.GetChallenge(); len(challenge) > 0 {
		answer.Proof = s.prover.Prove(challenge)
	}
	if v, err := visitor.FromHeader(req.Header()); err == nil {
		answer.VisitorPassedOn = proto.Bool(s.canVisit(v.IP) && !s.isOnTheWay(v.IP, req.Header()))
		if v.Proxy != "" {
			answer.Proxy = proto.String(v.Proxy)
		}
		if at, err := coreendpoints.ParseAddress(v.At); err == nil {
			answer.At = proto.String(at)
		}
	}
	resp := connect.NewResponse(answer.Build())
	resp.Header().Set("Cache-Control", "no-store")
	return resp, nil
}

// isOnTheWay reports whether X-Forwarded-For names another visitor before ip, which is then the address of a machine between
// the two: the proxy's own, or a CDN's in front of the site. No other header proves that, and neither does the connection. A
// proxy may pass on what the site's own Cloudflare said, and pug's own call comes from the proxy's address where both run on
// one machine.
func (s *Server) isOnTheWay(ip string, h http.Header) bool {
	visitorFirst := false
	for entry := range strings.SplitSeq(strings.Join(h.Values(geo.HeaderXForwardedFor), ","), ",") {
		other, ok := geo.ParseClientIP(entry)
		if ok && other == ip {
			return visitorFirst
		}
		visitorFirst = visitorFirst || ok && s.canVisit(other)
	}
	return false
}

// canVisit reports whether ip can be a visitor's. On the internet it has to be public: a proxy behind a load balancer often
// sees only that one's private address.
func (s *Server) canVisit(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && (s.allowPrivate || addr.IsGlobalUnicast() && !addr.IsPrivate() && !sharedAddresses.Contains(addr))
}
