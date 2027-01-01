package rpc

import "connectrpc.com/connect"

// SDKInterceptors are for the SDKs' services, whose calls can reach pug in other ways than at its own address.
func SDKInterceptors(notes endpointNotes) []connect.Interceptor {
	return []connect.Interceptor{FallbackInterceptor(), ProxiedInterceptor(notes), NamedInterceptor(notes)}
}
