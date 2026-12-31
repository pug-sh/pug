package insights

import (
	"encoding/base64"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// What a saved event stands for can be another by tomorrow, and can hold what a person typed. So a chart's answer and its
// link have the saved event, and none of its events.
func TestQuery_KeepsWhatASavedEventStandsFor(t *testing.T) {
	const signedUp, old = "d5l0a1b2c3d4e5f6g7h8", "d5l0a1b2c3d4e5f6g7h9"
	executor := coreinsights.NewExecutor(insightstest.Empty{})
	s := NewServer(coreinsights.NewService(executor, insightstest.NoRedis(), coreinsights.WithSavedEvents(insightstest.SavedEvents{
		{ID: signedUp, DisplayName: "Signed up", Events: []*commonv1.EventFilter{
			commonv1.EventFilter_builder{Kind: proto.String("secret_kind"), Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
				Property: proto.String("secret_property"), Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(), Value: proto.String("secret value"),
			}.Build()}}.Build(),
		}},
		{ID: old, DisplayName: "Old one", DeleteTime: time.Now()},
	})), executor, dashboardBaseURL)
	ask := func(insight insightsv1.InsightType, kind string) (*insightsv1.QueryResponse, error) {
		resp, err := s.Query(authn.SetInfo(t.Context(), &rpc.Principal{
			AuthType: rpc.AuthTypeMCPToken, Project: &dbread.Project{ID: "proj"},
		}), connect.NewRequest(lastDay(insight, kind)))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}

	for _, insight := range []insightsv1.InsightType{
		insightsv1.InsightType_INSIGHT_TYPE_TRENDS, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
	} {
		resp, err := ask(insight, "@"+signedUp)
		if err != nil {
			t.Errorf("%s: %v", insight, err)
			continue
		}
		if want := map[string]string{"@" + signedUp: "Signed up"}; !maps.Equal(resp.GetEventNames(), want) {
			t.Errorf("%s: event names = %v, want %v", insight, resp.GetEventNames(), want)
		}
		json, err := protojson.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		_, packed, linked := strings.Cut(resp.GetChartUrl(), "#q=")
		question, err := base64.RawURLEncoding.DecodeString(packed)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(json), "secret") || strings.Contains(string(question), "secret") {
			t.Errorf("%s: the answer says what the saved event stands for: %s, linked to %q", insight, json, question)
		}
		if want := insight != insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION; linked != want || want && !strings.Contains(string(question), "@"+signedUp) {
			t.Errorf("%s: linked to %q, want its own question: %t", insight, question, want)
		}
	}

	for kind, want := range map[string]struct {
		code    connect.Code
		reason  apperr.Reason
		message string
	}{
		"@" + old:               {connect.CodeFailedPrecondition, apperr.ReasonSavedEventDeleted, `The saved event "Old one" was deleted. Pick another event in its place.`},
		"@d5l0a1b2c3d4e5f6g7ha": {connect.CodeNotFound, apperr.ReasonSavedEventNotFound, "This project has no saved event with the ID d5l0a1b2c3d4e5f6g7ha. Pick another event in its place."},
	} {
		_, err := ask(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, kind)
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Code() != want.code || ae.Reason() != want.reason || ae.Message() != want.message {
			t.Errorf("a chart of %s = %v, want %v", kind, err, want)
		}
	}
}
