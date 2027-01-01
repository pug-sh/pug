package rpc

import (
	"context"

	"connectrpc.com/connect"
)

// NamedInterceptor notes that events came by a name on the customer's own domain that pug runs. Nothing else about such a call
// differs: Cloudflare says who the visitor is, as it does at pug's own address.
func NamedInterceptor(notes endpointNotes) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			resp, err := next(ctx, req)
			if err != nil || !tookEvents(resp) {
				return resp, err
			}
			if principal, err := MustGetPrincipalWithProject(ctx); err == nil && principal.EndpointName != "" {
				notes.EventsCame(ctx, principal.Project, principal.EndpointName, "")
			}
			return resp, nil
		}
	}
}
