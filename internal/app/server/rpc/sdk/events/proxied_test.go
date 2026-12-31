package events

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/autoprop"
	"github.com/pug-sh/pug/internal/cookieless"
	eventsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/useragent"
	"github.com/pug-sh/pug/internal/visitor"
)

// byAddress gives everybody at one address with one browser the same identity, as the real resolver does.
type byAddress struct{ stubResolver }

func (byAddress) DistinctID(_ context.Context, _ cookieless.Day, projectID, ip, ua string) (string, error) {
	return "cl_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(projectID+"|"+ip+"|"+ua)).String(), nil
}

type noNotes struct{}

func (noNotes) EventsCame(context.Context, *dbread.Project, string, string) {}
func (noNotes) UnlistedCame(context.Context, string)                        {}

// throughAProxy sends a page view of somebody without cookies through a proxy in one of Amazon's data centres, and returns
// what is stored of it.
func throughAProxy(t *testing.T, project *dbread.Project, visitorsHeader string) map[string]string {
	t.Helper()
	uaParser, err := useragent.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	js := &stubJetStream{}
	s := NewServer(js, geo.CloudflareProvider{}, uaParser, &byAddress{stubResolver{dayOK: true, sid: uuid.NewString()}}, nil)
	req := connect.NewRequest(eventsv1.BatchCreateRequest_builder{Events: []*eventsv1.Event{eventsv1.Event_builder{
		EventId: proto.String(uuid.NewString()), Kind: proto.String("page_view"), OccurTime: timestamppb.New(time.Now()), Cookieless: proto.Bool(true),
		AutoProperties: propMap(map[string]string{autoprop.PropPlatform: "web", "$url": "https://www.example.com/"}),
	}.Build()}}.Build())
	maps.Copy(req.Header(), http.Header{
		"User-Agent": {chromeWindowsUA}, "Cf-Connecting-Ip": {"192.0.2.10"}, "Cf-Ipcountry": {"US"}, "Cf-Ipcity": {"Ashburn"}, "Cf-Region": {"Virginia"},
		"X-Pug-Asn": {"16509"}, "Cf-Bot-Score": {"1"}, "Cf-Verified-Bot": {"false"}, "X-Pug-Visitor": {visitorsHeader},
	})
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{AuthType: rpc.AuthTypePublicKey, Project: project})
	_, err = rpc.ProxiedInterceptor(noNotes{})(func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		return s.BatchCreate(ctx, req.(*connect.Request[eventsv1.BatchCreateRequest]))
	})(ctx, req)
	if err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	if bytes.Contains(js.data, []byte("203.0.113")) || bytes.Contains(js.data, []byte("192.0.2.10")) {
		t.Error("an address is stored")
	}
	event := published(t, js)[0]
	got := map[string]string{"visitor": event.GetDistinctId()}
	for _, prop := range []string{
		geo.PropCountry, geo.PropCity, geo.PropRegion, autoprop.PropBot, autoprop.PropBotScore, autoprop.PropVerifiedBot, useragent.PropBrowser,
	} {
		if v, ok := event.GetAutoProperties()[prop]; ok {
			got[prop] = propString(v)
		}
	}
	return got
}

func TestTwoVisitorsThroughOneProxy(t *testing.T) {
	const berlin, lyon = "ip=203.0.113.7&country=DE&city=Berlin&asn=3320", "ip=203.0.113.8&country=FR&city=Lyon&asn=3215"
	entered := &dbread.Project{ID: "shop", Proxies: []string{"www.example.com/data"}}
	first, second := throughAProxy(t, entered, berlin), throughAProxy(t, entered, lyon)
	if first["visitor"] == second["visitor"] || first["visitor"] != throughAProxy(t, entered, berlin)["visitor"] {
		t.Errorf("visitors %s and %s, want two, each the same every time", first["visitor"], second["visitor"])
	}
	for _, tc := range []struct {
		got  map[string]string
		want map[string]string
	}{
		{first, map[string]string{geo.PropCountry: "DE", geo.PropCity: "Berlin", useragent.PropBrowser: "Google Chrome"}},
		{second, map[string]string{geo.PropCountry: "FR", geo.PropCity: "Lyon", useragent.PropBrowser: "Google Chrome"}},
	} {
		delete(tc.got, "visitor")
		if !maps.Equal(tc.got, tc.want) {
			t.Errorf("stored %v, want %v", tc.got, tc.want)
		}
	}

	// Without an entry they are one visitor, where the proxy is, and a bot.
	without := &dbread.Project{ID: "shop"}
	first, second = throughAProxy(t, without, berlin), throughAProxy(t, without, lyon)
	if !maps.Equal(first, second) || first[geo.PropCity] != "Ashburn" || first[autoprop.PropBot] != "true" {
		t.Errorf("without a proxy entered: %v and %v, want both from the proxy", first, second)
	}
}

// The visitor's address goes nowhere: neither into a log line nor, as throughAProxy checks, into what is stored.
func TestAProxysVisitorIsNotLogged(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })
	for _, project := range []*dbread.Project{{ID: "shop"}, {ID: "shop", Proxies: []string{"www.example.com/data"}}} {
		for _, header := range []string{
			"ip=203.0.113.7&country=DE&asn=3320", "ip=203.0.113.7&asn=no", "ip=203.0.113.7.8", "ip=203.0.113.7&later=" + strings.Repeat("x", 1024), "ip=203.0.113.7%zz",
		} {
			throughAProxy(t, project, header)
		}
	}
	if strings.Contains(logs.String(), "203.0.113") || strings.Contains(logs.String(), visitor.Header) {
		t.Errorf("the visitor's address is in the log:\n%s", logs.String())
	}
}
