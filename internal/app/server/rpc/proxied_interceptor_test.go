package rpc

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/visitor"
)

// proxyNotebook keeps what the interceptor notes.
type proxyNotebook struct{ events, unlisted []string }

func (n *proxyNotebook) EventsCame(_ context.Context, project *dbread.Project, address, proxy string) {
	n.events = append(n.events, project.ID+" "+address+" "+proxy)
}

func (n *proxyNotebook) UnlistedCame(_ context.Context, projectID string) {
	n.unlisted = append(n.unlisted, projectID)
}

func accepted(n uint32) func() (connect.AnyResponse, error) {
	return func() (connect.AnyResponse, error) {
		return connect.NewResponse(eventsv1.BatchCreateResponse_builder{Accepted: proto.Uint32(n)}.Build()), nil
	}
}

// proxiedMeter reads the counter, which stays with the first provider there is, so a second run of the tests needs that one too.
var proxiedMeter = sync.OnceValue(func() *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	return reader
})

func TestProxiedInterceptor(t *testing.T) {
	reader := proxiedMeter()
	const visitorsHeader = "ip=203.0.113.7&country=DE&by=cloudflare/1&at=www.example.com/data"
	// What Cloudflare says of the proxy's own connection.
	proxys := http.Header{"User-Agent": {"Mozilla/5.0"}, "Cf-Connecting-Ip": {"2a06:98c0:3600::103"}, "Cf-Ipcountry": {"US"}, "X-Pug-Asn": {"16509"}}
	visitors := http.Header{"User-Agent": {"Mozilla/5.0"}, "Cf-Connecting-Ip": {"203.0.113.7"}, "Cf-Ipcountry": {"DE"}}
	with := func(auth AuthType, proxies ...string) *Principal {
		return &Principal{AuthType: auth, Project: &dbread.Project{ID: "p1", Proxies: proxies}}
	}
	entered := with(AuthTypePublicKey, "www.example.com/data")
	failed := errors.New("nats is down")
	identified := func() (connect.AnyResponse, error) {
		return connect.NewResponse(&sdkprofilesv1.IdentifyResponse{}), nil
	}
	fails := func() (connect.AnyResponse, error) { return nil, failed }

	for _, tc := range []struct {
		name      string
		principal *Principal
		header    string
		answer    func() (connect.AnyResponse, error)
		sees      http.Header
		events    []string
		unlisted  []string
		counted   string // result and proxy
	}{
		{"a project with a proxy", entered, visitorsHeader, accepted(1), visitors, []string{"p1 www.example.com/data cloudflare/1"}, nil, "counted cloudflare/1"},
		{"a proxy that says only the address", entered, "ip=203.0.113.7", accepted(1), http.Header{
			"User-Agent": {"Mozilla/5.0"}, "Cf-Connecting-Ip": {"203.0.113.7"},
		}, []string{"p1 www.example.com/data "}, nil, "counted none"},
		{"another kind of proxy", entered, "country=DE&ip=203.0.113.7&by=nginx/1", accepted(1), visitors, []string{"p1 www.example.com/data nginx/1"}, nil, "counted other"},
		{"a proxy at an address that isn't entered", entered, "country=DE&ip=203.0.113.7&at=shop.example.com/data", accepted(1), visitors, nil, nil, "counted none"},
		{"no event was accepted", entered, visitorsHeader, accepted(0), visitors, nil, nil, "counted cloudflare/1"},
		{"another call than events", entered, visitorsHeader, identified, visitors, nil, nil, "counted cloudflare/1"},
		{"a call that failed", entered, visitorsHeader, fails, visitors, nil, nil, "counted cloudflare/1"},

		{"a project without a proxy", with(AuthTypePublicKey), visitorsHeader, accepted(1), proxys, nil, []string{"p1"}, "no_entry cloudflare/1"},
		{"a project without a proxy, no event was accepted", with(AuthTypePublicKey), visitorsHeader, accepted(0), proxys, nil, nil, "no_entry cloudflare/1"},
		{"a project without a proxy, another call than events", with(AuthTypePublicKey), visitorsHeader, identified, proxys, nil, nil, "no_entry cloudflare/1"},
		{"a project without a proxy, a call that failed", with(AuthTypePublicKey), visitorsHeader, fails, proxys, nil, nil, "no_entry cloudflare/1"},
		{"a header without an address", entered, "country=DE", accepted(1), proxys, nil, nil, "bad_header none"},
		{"a private key", with(AuthTypePrivateKey, "www.example.com/data"), visitorsHeader, accepted(1), proxys, nil, nil, "private_key cloudflare/1"},
		{"somebody signed in", with(AuthTypeJWT, "www.example.com/data"), visitorsHeader, accepted(1), proxys, nil, nil, "private_key cloudflare/1"},
		{"nobody, as on a shared page", nil, visitorsHeader, accepted(1), proxys, nil, nil, "private_key cloudflare/1"},
		{"no header", entered, "", accepted(1), proxys, nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := connect.NewRequest(&eventsv1.BatchCreateRequest{})
			maps.Copy(req.Header(), proxys.Clone())
			if tc.header != "" {
				req.Header().Set(visitor.Header, tc.header)
			}
			ctx := t.Context()
			if tc.principal != nil {
				ctx = authn.SetInfo(ctx, tc.principal)
			}
			before := proxiedCounts(t, reader)
			var notes proxyNotebook
			var sees http.Header
			wantResp, wantErr := tc.answer()
			resp, err := ProxiedInterceptor(&notes)(func(_ context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				sees = req.Header().Clone()
				return wantResp, wantErr
			})(ctx, req)
			if resp != wantResp || !errors.Is(err, wantErr) {
				t.Errorf("answer = %v, %v; want the handler's own", resp, err)
			}
			if !reflect.DeepEqual(sees, tc.sees) {
				t.Errorf("the handler sees %v, want %v", sees, tc.sees)
			}
			if !slices.Equal(notes.events, tc.events) || !slices.Equal(notes.unlisted, tc.unlisted) {
				t.Errorf("noted %q and %q, want %q and %q", notes.events, notes.unlisted, tc.events, tc.unlisted)
			}
			want := maps.Clone(before)
			if tc.counted != "" {
				want[tc.counted]++
			}
			if got := proxiedCounts(t, reader); !maps.Equal(got, want) {
				t.Errorf("counted %v, want %v", got, want)
			}
		})
	}
}

func proxiedCounts(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "sdk.proxied_requests_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				result, _ := dp.Attributes.Value("result")
				proxy, _ := dp.Attributes.Value("proxy")
				got[result.AsString()+" "+proxy.AsString()] += dp.Value
			}
		}
	}
	return got
}
