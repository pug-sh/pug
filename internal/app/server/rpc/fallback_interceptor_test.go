package rpc

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1/eventsv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

type takesEvents struct {
	eventsv1connect.UnimplementedEventsServiceHandler
}

func (takesEvents) BatchCreate(context.Context, *connect.Request[eventsv1.BatchCreateRequest]) (*connect.Response[eventsv1.BatchCreateResponse], error) {
	return connect.NewResponse(&eventsv1.BatchCreateResponse{}), nil
}

func TestFallbackInterceptor(t *testing.T) {
	reader := proxiedMeter()
	path, handler := eventsv1connect.NewEventsServiceHandler(takesEvents{}, connect.WithInterceptors(FallbackInterceptor()))
	mux := http.NewServeMux()
	mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(authn.SetInfo(r.Context(), &Principal{AuthType: AuthTypePublicKey, Project: &dbread.Project{ID: "p1"}})))
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name, query string
		counted     bool
	}{
		{"a call that the first address didn't answer", "?fallback=1", true},
		{"the same from a page that closes, with the key in the address", "?api_key=pub_1&fallback=1", true},
		{"a call to the first address", "", false},
		{"another value", "?fallback=0", false},
		{"another name", "?fallbacks=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := maps.Clone(fallbackCounts(t, reader))
			if tc.counted {
				want["p1"]++
			}
			resp, err := http.Post(server.URL+eventsv1connect.EventsServiceBatchCreateProcedure+tc.query, "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want the handler's own answer", resp.StatusCode)
			}
			if got := fallbackCounts(t, reader); !maps.Equal(got, want) {
				t.Errorf("counted %v, want %v", got, want)
			}
		})
	}
}

// fallbackCounts returns the counter by project.
func fallbackCounts(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "sdk.fallback_requests_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				project, _ := dp.Attributes.Value("project_id")
				got[project.AsString()] += dp.Value
			}
		}
	}
	return got
}
