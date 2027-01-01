package rpc

import (
	"slices"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// chartsInRequests is what becomes of the saved events in a chart's query, by the field that a request has the query in. A
// query with one runs only after the server has filled it in, so whoever adds such a field decides here.
var chartsInRequests = map[string]string{
	"shared.insights.v1.QueryRequest.spec":                "filled in",
	"shared.profiles.v1.ProfileListFunnelCondition.spec":  "filled in",
	"shared.profiles.v1.ProfileListPathCondition.spec":    "none in a user flow",
	"dashboard.annotations.v1.CreateRequest.chart_query":  "kept",
	"dashboard.annotations.v1.UpdateRequest.chart_query":  "kept",
	"dashboard.dashboards.v1.InsightTileContent.spec":     "kept",
	"shared.dashboards.v1.Tile.spec":                      "kept",
	"dashboard.annotations.v1.CompareRequest.chart_query": "refused",
	"shared.findings.v1.ExplainRequest.spec":              "refused",
}

// A saved event stands for its events in a chart alone. Whatever else takes an event would look for one called "@" and an
// id, find none, and say 0, so it refuses one.
func TestSavedEventsOnlyInCharts(t *testing.T) {
	var charts []string
	for _, service := range ServedServiceNames() {
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
		if err != nil {
			t.Fatal(err)
		}
		methods := d.(protoreflect.ServiceDescriptor).Methods()
		for i := range methods.Len() {
			request := methods.Get(i).Input()
			eachEventField(request, nil, func(path []protoreflect.FieldDescriptor) {
				var names []string
				for _, field := range path {
					names = append(names, string(field.Name()))
				}
				name := string(request.FullName()) + "." + strings.Join(names, ".")
				at := slices.IndexFunc(path, func(f protoreflect.FieldDescriptor) bool {
					return f.FullName() == "shared.insights.v1.InsightQuerySpec.events"
				})
				if at < 0 || path[len(path)-1].Name() != "event" {
					if rules := brokenBySavedEvent(t, request, path, 0); !slices.ContainsFunc(rules, isAboutSavedEvents) {
						t.Errorf("%s takes a saved event: it breaks only %v", name, rules)
					}
					return
				}
				chart := string(path[at-1].FullName())
				charts = append(charts, chart)
				for number := range insightsv1.InsightType_name {
					insight := insightsv1.InsightType(number)
					want := slices.Contains([]insightsv1.InsightType{
						insightsv1.InsightType_INSIGHT_TYPE_TRENDS, insightsv1.InsightType_INSIGHT_TYPE_SEGMENTATION, insightsv1.InsightType_INSIGHT_TYPE_FUNNEL,
						insightsv1.InsightType_INSIGHT_TYPE_WEEKDAY_HOUR,
					}, insight) && chartsInRequests[chart] != "refused"
					if rules := brokenBySavedEvent(t, request, path, insight); slices.ContainsFunc(rules, isAboutSavedEvents) == want {
						t.Errorf("%s with %s takes a saved event: %t, want %t (it breaks %v)", name, insight, !want, want, rules)
					}
				}
			})
		}
	}
	for _, chart := range charts {
		if chartsInRequests[chart] == "" {
			t.Errorf("%s has a chart's query: say what becomes of its saved events", chart)
		}
	}
	for chart := range chartsInRequests {
		if !slices.Contains(charts, chart) {
			t.Errorf("no request has a chart's query in %s", chart)
		}
	}
}

// eachEventField calls visit with the path to each field under message that holds events.
func eachEventField(message protoreflect.MessageDescriptor, path []protoreflect.FieldDescriptor, visit func(path []protoreflect.FieldDescriptor)) {
	fields := message.Fields()
	for i := range fields.Len() {
		field := fields.Get(i)
		if field.IsMap() || field.Message() == nil || slices.ContainsFunc(path, func(f protoreflect.FieldDescriptor) bool { return f.Message() == field.Message() }) {
			continue
		}
		to := append(slices.Clone(path), field)
		if field.Message().FullName() == "common.v1.EventFilter" {
			visit(to)
			continue
		}
		eachEventField(field.Message(), to, visit)
	}
}

// brokenBySavedEvent is the rules that a request breaks which has nothing but a saved event, at path. The chart's query it
// is in, if any, is of the type insight.
func brokenBySavedEvent(t *testing.T, request protoreflect.MessageDescriptor, path []protoreflect.FieldDescriptor, insight insightsv1.InsightType) []string {
	t.Helper()
	of, err := protoregistry.GlobalTypes.FindMessageByName(request.FullName())
	if err != nil {
		t.Fatal(err)
	}
	root := of.New()
	message := root
	for _, field := range path {
		if spec, ok := message.Interface().(*insightsv1.InsightQuerySpec); ok && insight != 0 {
			spec.SetInsightType(insight)
		}
		if field.IsList() {
			message = message.Mutable(field).List().AppendMutable().Message()
		} else {
			message = message.Mutable(field).Message()
		}
	}
	message.Interface().(*commonv1.EventFilter).SetKind("@d5l0a1b2c3d4e5f6g7h8")

	err = protovalidate.Validate(root.Interface())
	if err == nil {
		return nil
	}
	return brokenRules(err)
}

// isAboutSavedEvents reports whether a broken rule, as "path: rule", is one that refuses a saved event, or the server's own
// field for its events.
func isAboutSavedEvents(rule string) bool {
	return strings.Contains(rule, "saved_event") || strings.HasSuffix(rule, "one_of: repeated.max_items")
}

// What the kind of an event may be with a saved event in it.
func TestSavedEventKind(t *testing.T) {
	for kind, valid := range map[string]bool{
		"":                       true,
		"page_view":              true,
		"checkout.started-2":     true,
		"@d5l0a1b2c3d4e5f6g7h8":  true,
		"@":                      false,
		"@signup":                false,
		"@d5l0a1b2c3d4e5f6g7h":   false,
		"@d5l0a1b2c3d4e5f6g7h89": false,
		"@D5L0A1B2C3D4E5F6G7H8":  false,
		"@d5l0a1b2c3d4e5f6g7hz":  false,
		"a@d5l0a1b2c3d4e5f6g7h8": false,
		"@d5l0a1b2c3d4e5f6g7h8,": false,
	} {
		if err := protovalidate.Validate(commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()); (err == nil) != valid {
			t.Errorf("kind %q: %v, want valid %t", kind, err, valid)
		}
	}
}
