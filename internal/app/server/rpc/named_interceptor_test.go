package rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1/eventsv1connect"
	sdkprofilesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/visitor"
)

func TestNamedInterceptor(t *testing.T) {
	named := &Principal{AuthType: AuthTypePublicKey, Project: &dbread.Project{ID: "p1"}, EndpointName: "data.example.com"}
	for _, tc := range []struct {
		name      string
		principal *Principal
		answer    func() (connect.AnyResponse, error)
		events    []string
	}{
		{"events by a name", named, accepted(1), []string{"p1 data.example.com "}},
		{"no event was accepted", named, accepted(0), nil},
		{"another call than events", named, func() (connect.AnyResponse, error) {
			return connect.NewResponse(&sdkprofilesv1.IdentifyResponse{}), nil
		}, nil},
		{"a call that failed", named, func() (connect.AnyResponse, error) { return nil, errors.New("nats is down") }, nil},
		{"events at pug's own address", &Principal{AuthType: AuthTypePublicKey, Project: &dbread.Project{ID: "p1"}}, accepted(1), nil},
		{"nobody, as on a shared page", nil, accepted(1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.principal != nil {
				ctx = authn.SetInfo(ctx, tc.principal)
			}
			var notes proxyNotebook
			wantResp, wantErr := tc.answer()
			resp, err := NamedInterceptor(&notes)(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
				return wantResp, wantErr
			})(ctx, connect.NewRequest(&eventsv1.BatchCreateRequest{}))
			if resp != wantResp || !errors.Is(err, wantErr) {
				t.Errorf("answer = %v, %v; want the handler's own", resp, err)
			}
			if !slices.Equal(notes.events, tc.events) || len(notes.unlisted) != 0 {
				t.Errorf("noted %q and %q, want %q", notes.events, notes.unlisted, tc.events)
			}
		})
	}
}

type acceptsAnEvent struct{ takesEvents }

func (acceptsAnEvent) BatchCreate(context.Context, *connect.Request[eventsv1.BatchCreateRequest]) (*connect.Response[eventsv1.BatchCreateResponse], error) {
	return connect.NewResponse(eventsv1.BatchCreateResponse_builder{Accepted: proto.Uint32(1)}.Build()), nil
}

// The server gives its SDK services exactly this list, and nothing else would show that one of them is missing there.
func TestSDKInterceptors(t *testing.T) {
	reader := proxiedMeter()
	principal := &Principal{
		AuthType: AuthTypePublicKey, EndpointName: "data.example.com",
		Project: &dbread.Project{ID: "p2", Proxies: []string{"www.example.com/data"}},
	}
	var notes proxyNotebook
	_, handler := eventsv1connect.NewEventsServiceHandler(acceptsAnEvent{}, connect.WithInterceptors(SDKInterceptors(&notes)...))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(authn.SetInfo(r.Context(), principal)))
	}))
	t.Cleanup(server.Close)
	fallbacks := fallbackCounts(t, reader)["p2"]

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+eventsv1connect.EventsServiceBatchCreateProcedure+"?fallback=1", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(visitor.Header, "ip=203.0.113.7&by=cloudflare/1&at=www.example.com/data")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	slices.Sort(notes.events)
	if want := []string{"p2 data.example.com ", "p2 www.example.com/data cloudflare/1"}; !slices.Equal(notes.events, want) {
		t.Errorf("noted %q, want %q", notes.events, want)
	}
	if got := fallbackCounts(t, reader)["p2"] - fallbacks; got != 1 {
		t.Errorf("counted %d fallbacks, want 1", got)
	}
}
