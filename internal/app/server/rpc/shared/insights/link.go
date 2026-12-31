package insights

import (
	"context"
	"encoding/base64"
	"hash/fnv"
	"log/slog"
	"net/url"

	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/slogx"
)

// chartURL is where the dashboard draws the chart that req asks for, or "" when there is no link to give.
//
// The question stands behind the #, which no browser sends to a server, since a filter can name a person. An
// assistant copies the link letter by letter, so the question is in the short binary form, and a checksum shows
// a wrong letter. The checksum comes first: the question ends with its granularity, so no link ends in _, which
// many apps leave out of a link in a text. The page there works out Insights' own address for the question, and
// opens only the very chart asked for.
func (s *server) chartURL(ctx context.Context, principal *rpc.Principal, req *insightsv1.QueryRequest) string {
	// The dashboard is what asks with a person's sign-in.
	if s.baseURL == "" || principal.AuthType == rpc.AuthTypeJWT || !drawn(req.GetSpec().GetInsightType()) {
		return ""
	}
	// Insights can't draw these yet.
	if flow := req.GetSpec().GetUserFlow(); flow.HasAfter() || flow.HasBefore() {
		return ""
	}
	question, err := proto.MarshalOptions{Deterministic: true}.Marshal(insightsv1.QueryRequest_builder{
		Spec:        req.GetSpec(),
		TimeRange:   req.GetTimeRange(),
		Granularity: req.GetGranularity().Enum(),
	}.Build())
	if err != nil {
		slog.ErrorContext(ctx, "failed to link an insight to its chart", slogx.Error(err),
			slog.String("project_id", principal.Project.ID))
		telemetry.RecordError(ctx, err)
		return ""
	}
	sum := fnv.New32a()
	_, _ = sum.Write(question)
	packed := append(sum.Sum(nil), question...)
	return s.baseURL + "/p/" + url.PathEscape(principal.Project.ID) + "/insights/open#q=" + base64.RawURLEncoding.EncodeToString(packed)
}

// drawn reports whether Insights draws this type of insight. A new type gets its link once the dashboard can
// open one, with a case in testdata/link-cases.json, which the dashboard's tests read too.
func drawn(insight insightsv1.InsightType) bool {
	switch insight {
	case insightsv1.InsightType_INSIGHT_TYPE_TRENDS,
		insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
		insightsv1.InsightType_INSIGHT_TYPE_RETENTION,
		insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW,
		insightsv1.InsightType_INSIGHT_TYPE_TOP_K,
		insightsv1.InsightType_INSIGHT_TYPE_MAP,
		insightsv1.InsightType_INSIGHT_TYPE_HOW_OFTEN,
		insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR:
		return true
	case insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION,
		insightsv1.InsightType_INSIGHT_TYPE_SESSION_STATS,
		insightsv1.InsightType_INSIGHT_TYPE_USUAL_RANGE,
		insightsv1.InsightType_INSIGHT_TYPE_NEW_AND_LOST:
	}
	return false
}
