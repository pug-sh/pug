package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/pug-sh/pug/internal/core/endpoints"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/visitor"
)

var proxiedRequestsCounter metric.Int64Counter

func init() {
	proxiedRequestsCounter, _ = otel.Meter("github.com/pug-sh/pug/internal/app/server/rpc").Int64Counter(
		"sdk.proxied_requests_total",
		metric.WithDescription("SDK calls with the header of a proxy on the customer's own site (X-Pug-Visitor). result=counted: they count for the visitor it names. result=no_entry: the project has no proxy entered, so the header is ignored, and everybody who comes through the proxy gets its place and network. result=bad_header: over 1 KiB or without an address, and ignored too. result=private_key: not an SDK's public key, so nobody's visitor. proxy is its kind and version, other for one that isn't pug's, none when it doesn't say."),
	)
}

// pugsProxies are the kinds and versions that pug offers. Anybody can send another name, so the counter calls those other.
var pugsProxies = map[string]bool{"cloudflare/1": true, "cloudfront/1": true, "google-cloud/1": true}

// endpointNotes is told of events that come in through proxies or by names, as *endpoints.Service is.
type endpointNotes interface {
	EventsCame(ctx context.Context, project *dbread.Project, address, proxy string)
	UnlistedCame(ctx context.Context, projectID string)
}

// ProxiedInterceptor makes an SDK's call that came through a proxy on the customer's own site describe the visitor, whom
// the proxy names in a header, instead of the proxy. Anybody can send that header, so it counts only for a project that has
// a proxy entered, and only with its public key. That key opens the SDK's services alone, so whatever else goes by an
// address, as the attempts at a shared page's password do, keeps seeing the one that a request really comes from.
func ProxiedInterceptor(notes endpointNotes) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			v, badHeader := visitor.FromHeader(req.Header())
			if errors.Is(badHeader, visitor.ErrAbsent) {
				return next(ctx, req)
			}
			principal, err := MustGetPrincipalWithProject(ctx)
			if err != nil || principal.AuthType != AuthTypePublicKey {
				return ignoreVisitor(ctx, "private_key", v, next, req)
			}
			project := principal.Project
			if badHeader != nil {
				return ignoreVisitor(ctx, "bad_header", v, next, req)
			}
			if len(project.Proxies) == 0 {
				resp, err := ignoreVisitor(ctx, "no_entry", v, next, req)
				if err == nil && tookEvents(resp) {
					notes.UnlistedCame(ctx, project.ID)
				}
				return resp, err
			}

			countProxied(ctx, "counted", v)
			v.Describe(req.Header())
			resp, err := next(ctx, req)
			if err == nil && tookEvents(resp) {
				if address, ok := endpoints.Match(project.Proxies, v.At); ok {
					notes.EventsCame(ctx, project, address, v.Proxy)
				}
			}
			return resp, err
		}
	}
}

// tookEvents reports whether resp answers a call that brought events, and pug accepted at least one.
func tookEvents(resp connect.AnyResponse) bool {
	r, ok := resp.Any().(*eventsv1.BatchCreateResponse)
	return ok && r.GetAccepted() > 0
}

func ignoreVisitor(ctx context.Context, why string, v visitor.Visitor, next connect.UnaryFunc, req connect.AnyRequest) (connect.AnyResponse, error) {
	countProxied(ctx, why, v)
	req.Header().Del(visitor.Header)
	return next(ctx, req)
}

func countProxied(ctx context.Context, result string, v visitor.Visitor) {
	proxy := v.Proxy
	switch {
	case proxy == "":
		proxy = "none"
	case !pugsProxies[proxy]:
		proxy = "other"
	}
	proxiedRequestsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result), attribute.String("proxy", proxy)))
}
