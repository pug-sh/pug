// Package endpoint serves public.endpoint.v1, which says what of a call arrives here by way of the address that it was made
// at (docs/architecture/own-domain.md).
package endpoint

import (
	"context"
	"net"
	"net/netip"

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
		answer.VisitorPassedOn = proto.Bool(v.IP != connectionIP(req) && (s.allowPrivate || isPublic(v.IP)))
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

// connectionIP is the address that the call came from, as events without a proxy have it.
func connectionIP(req connect.AnyRequest) string {
	if ip := geo.ClientIP(req.Header()); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(req.Peer().Addr)
	if err != nil {
		return ""
	}
	ip, _ := geo.ParseClientIP(host)
	return ip
}

// isPublic reports whether ip can be a visitor's on the internet. A proxy behind a load balancer often sees only that one's
// private address.
func isPublic(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && addr.IsGlobalUnicast() && !addr.IsPrivate() && !sharedAddresses.Contains(addr)
}
