package rpc

import (
	"context"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var fallbackRequestsCounter metric.Int64Counter

func init() {
	fallbackRequestsCounter, _ = otel.Meter("github.com/pug-sh/pug/internal/app/server/rpc").Int64Counter(
		"sdk.fallback_requests_total",
		metric.WithDescription("SDK calls that came to a second address because the customer's own didn't answer as pug (fallback=1 in the query, from browser SDK v0.1.17 on). They count like any other call. Many from one project say that its own address is blocked or down."),
	)
}

// FallbackInterceptor counts the calls that a browser SDK sent to its fallbackEndpoint. Their events arrive like all others,
// so nobody would notice otherwise that a customer's own address fails.
func FallbackInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Peer().Query.Get("fallback") == "1" {
				if principal, err := MustGetPrincipalWithProject(ctx); err == nil {
					fallbackRequestsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("project_id", principal.Project.ID)))
				}
			}
			return next(ctx, req)
		}
	}
}
