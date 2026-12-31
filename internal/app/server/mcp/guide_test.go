package mcp

import (
	"testing"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	insightsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/insights"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/guide"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1/sharedtrackinghealthv1connect"
)

// newInsightsServer serves the real insights over a database without events.
func newInsightsServer(t *testing.T) testDeps {
	t.Helper()
	executor := coreinsights.NewExecutor(insightstest.Empty{})
	return newTestServerServing(t, OAuth{},
		insightsrpc.NewServer(coreinsights.NewService(executor, insightstest.NoRedis()), executor, ""),
		findingsv1connect.UnimplementedFindingsServiceHandler{},
		sharedtrackinghealthv1connect.UnimplementedTrackingHealthServiceHandler{})
}

func TestE2E_GetInsightsGuide(t *testing.T) {
	session, ctx := connectMCP(t, newInsightsServer(t).server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	var answer struct{ Text string }
	callTool(ctx, t, session, "get_insights_guide", map[string]any{"insight_type": "INSIGHT_TYPE_FUNNEL"}, &answer)
	if want := guide.Text(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL); answer.Text == "" || answer.Text != want {
		t.Errorf("get_insights_guide answered %q, want the guide of funnels, %q", answer.Text, want)
	}
}
