package mcp

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	pogrpc "github.com/pug-sh/pug/internal/app/server/rpc"
	insightsrpc "github.com/pug-sh/pug/internal/app/server/rpc/shared/insights"
	"github.com/pug-sh/pug/internal/autoprop"
	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	"github.com/pug-sh/pug/internal/core/insights/guide"
	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1/findingsv1connect"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1/insightsv1mcp"
	"github.com/pug-sh/pug/internal/gen/proto/shared/trackinghealth/v1/sharedtrackinghealthv1connect"
	"github.com/pug-sh/pug/internal/wellknown"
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

func insightTypes() []insightsv1.InsightType {
	var types []insightsv1.InsightType
	values := insightsv1.InsightType(0).Descriptor().Values()
	for i := range values.Len() {
		if insight := insightsv1.InsightType(values.Get(i).Number()); insight != insightsv1.InsightType_INSIGHT_TYPE_UNSPECIFIED {
			types = append(types, insight)
		}
	}
	return types
}

func TestE2E_GetInsightsGuide(t *testing.T) {
	session, ctx := connectMCP(t, newInsightsServer(t).server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	var answer struct{ Text string }
	callTool(ctx, t, session, "get_insights_guide", map[string]any{"insight_type": "INSIGHT_TYPE_FUNNEL"}, &answer)
	if want := guide.Text(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL); answer.Text == "" || answer.Text != want {
		t.Errorf("get_insights_guide answered %q, want the guide of funnels, %q", answer.Text, want)
	}
}

// An assistant picks a type by its line, and only then reads the guide.
func TestQueryInsightsHasALineForEveryType(t *testing.T) {
	for _, insight := range insightTypes() {
		if !strings.Contains(insightsv1mcp.InsightsService_QueryTool.Description, "\n- "+insight.String()+": ") {
			t.Errorf("the comment of rpc Query has no line for %s: say there which question it answers", insight)
		}
	}
}

var guideExample = regexp.MustCompile("(?s)```json\n(.*?)```")

// The request in a guide goes through the tool as an assistant would send it.
func TestE2E_GuidesShowARequestThatWorks(t *testing.T) {
	session, ctx := connectMCP(t, newInsightsServer(t).server.URL+"/mcp", pogrpc.HeaderAPIKey, testPrivateKey)

	for _, insight := range insightTypes() {
		t.Run(insight.String(), func(t *testing.T) {
			examples := guideExample.FindAllStringSubmatch(guide.Text(insight), -1)
			if len(examples) == 0 {
				t.Fatal("the guide shows no request")
			}
			for _, example := range examples {
				var req insightsv1.QueryRequest
				if err := protojson.Unmarshal([]byte(example[1]), &req); err != nil {
					t.Fatalf("%v in %s", err, example[1])
				}
				if got := req.GetSpec().GetInsightType(); got != insight {
					t.Errorf("the request is for %s", got)
				}
				var args, answer map[string]any
				if err := json.Unmarshal([]byte(example[1]), &args); err != nil {
					t.Fatal(err)
				}
				callTool(ctx, t, session, "query_insights", args, &answer)
			}
		})
	}
}

// A guide puts what an assistant has to spell right in backticks: fields, enum values, tools, and
// pug's own events and properties. Names that aren't pug's, such as "signup", are in quotes.
func TestGuidesNameWhatExists(t *testing.T) {
	names := newGuideNames()
	other := regexp.MustCompile("(?s)```.*?```" + `|"[^"\n]*"`)
	name := regexp.MustCompile("`([^`]+)`" + `|\$\w+|\w+_\w+`)
	for _, insight := range insightTypes() {
		for _, m := range name.FindAllStringSubmatch(other.ReplaceAllString(guide.Text(insight), ""), -1) {
			if m[1] == "" {
				t.Errorf("the guide of %s has %s without backticks, or without quotes if it isn't pug's", insight, m[0])
			} else if !names.has(m[1]) {
				t.Errorf("the guide of %s names %s, which doesn't exist", insight, m[0])
			}
		}
	}
}

type guideNames struct {
	fields map[string][]protoreflect.FieldDescriptor // of what query_insights takes and answers
	others map[string]bool
}

func newGuideNames() guideNames {
	names := guideNames{map[string][]protoreflect.FieldDescriptor{}, map[string]bool{}}
	seen := map[protoreflect.FullName]bool{}
	names.add((&insightsv1.QueryRequest{}).ProtoReflect().Descriptor(), seen)
	names.add((&insightsv1.QueryResponse{}).ProtoReflect().Descriptor(), seen)
	for _, tool := range toolPolicy {
		if tool.exposed() {
			names.others[tool.curated] = true
		}
	}
	for _, property := range append(chq.PromotedStringAutoProperties(), autoprop.PropPassive) {
		names.others[property] = true
	}
	for kind, md := range wellknown.Events() {
		names.others[kind] = true
		for i := range md.Fields().Len() {
			names.others[md.Fields().Get(i).JSONName()] = true
		}
	}
	return names
}

func (n guideNames) add(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool) {
	if seen[md.FullName()] {
		return
	}
	seen[md.FullName()] = true
	for i := range md.Fields().Len() {
		field := md.Fields().Get(i)
		n.fields[string(field.Name())] = append(n.fields[string(field.Name())], field)
		if field.Message() != nil {
			n.add(field.Message(), seen)
		}
		if field.Enum() == nil {
			continue
		}
		values := field.Enum().Values()
		prefix := strings.TrimSuffix(string(values.Get(0).Name()), "UNSPECIFIED")
		for j := range values.Len() {
			value := string(values.Get(j).Name())
			n.others[value], n.others[strings.TrimPrefix(value, prefix)] = true, true
		}
	}
}

// has reports whether there is a name such as TOTAL or $country, or a field or a way to one, such
// as event.kind or values[n].
func (n guideNames) has(name string) bool {
	if n.others[name] {
		return true
	}
	way := strings.Split(regexp.MustCompile(`\[\w*\]`).ReplaceAllString(name, ""), ".")
	fields := n.fields[way[0]]
	for _, next := range way[1:] {
		var inside []protoreflect.FieldDescriptor
		for _, field := range fields {
			if field.Message() == nil {
				continue
			}
			if f := field.Message().Fields().ByName(protoreflect.Name(next)); f != nil {
				inside = append(inside, f)
			}
		}
		fields = inside
	}
	return len(fields) > 0
}
