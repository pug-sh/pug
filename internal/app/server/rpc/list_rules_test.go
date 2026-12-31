package rpc

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"buf.build/go/protovalidate"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	activityv1 "github.com/pug-sh/pug/internal/gen/proto/shared/activity/v1"
	shareddashboardsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/dashboards/v1"
	findingsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/findings/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
)

var listRuleDay = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func eventOn(kind string) *insightsv1.EventQuery {
	return insightsv1.EventQuery_builder{Event: commonv1.EventFilter_builder{Kind: proto.String(kind)}.Build()}.Build()
}

// trendsQuery returns a valid query of one event over a week by the day, with set
// applied to its spec.
func trendsQuery(set func(spec *insightsv1.InsightQuerySpec)) *insightsv1.QueryRequest {
	spec := insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events:      []*insightsv1.EventQuery{eventOn("a")},
	}.Build()
	set(spec)
	return insightsv1.QueryRequest_builder{
		Spec: spec,
		TimeRange: commonv1.TimeRange_builder{
			From: timestamppb.New(listRuleDay),
			To:   timestamppb.New(listRuleDay.AddDate(0, 0, 7)),
		}.Build(),
		Granularity: insightsv1.Granularity_GRANULARITY_DAY.Enum(),
	}.Build()
}

func breakdownsOf(props ...string) []*insightsv1.Breakdown {
	out := make([]*insightsv1.Breakdown, len(props))
	for i, p := range props {
		out[i] = insightsv1.Breakdown_builder{Property: proto.String(p)}.Build()
	}
	return out
}

// brokenRules lists err's violations as "path: rule", the path without list
// indexes, or just the rule for one on the validated message itself.
func brokenRules(err error) []string {
	vErr, ok := errors.AsType[*protovalidate.ValidationError](err)
	if !ok {
		if err != nil {
			return []string{err.Error()}
		}
		return nil
	}
	out := make([]string, len(vErr.Violations))
	for i, v := range vErr.Violations {
		out[i] = v.Proto.GetRuleId()
		if path := fieldPathString(v.Proto.GetField()); path != "" {
			out[i] = path + ": " + out[i]
		}
	}
	return out
}

// The rule that breakdown properties are unique is a message rule, so it runs
// before the list's max_items and sees a list of any length. It has to cost time
// in proportion to the list: comparing every pair of 100,000 breakdowns takes
// hours, and of 20,000 minutes.
func TestBreakdownsUniqueRuleIsLinear(t *testing.T) {
	// The validator compiles a message's rules on first use; do it off the clock.
	_ = protovalidate.Validate(trendsQuery(func(*insightsv1.InsightQuerySpec) {}))
	tests := []struct {
		name   string
		n      int
		opts   []protovalidate.ValidationOption
		within time.Duration
	}{
		{name: "first broken rule", n: 100_000, opts: []protovalidate.ValidationOption{protovalidate.WithFailFast()}, within: time.Second},
		{name: "every broken rule", n: 20_000, within: 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props := make([]string, tt.n)
			for i := range props {
				props[i] = fmt.Sprintf("p%d", i)
			}
			req := trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetBreakdowns(breakdownsOf(props...)) })
			done := make(chan error, 1)
			go func() { done <- protovalidate.Validate(req, tt.opts...) }()
			select {
			case err := <-done:
				if got, want := brokenRules(err), []string{"spec.breakdowns: repeated.max_items"}; !slices.Equal(got, want) {
					t.Fatalf("%d breakdowns broke %q, want %q", tt.n, got, want)
				}
			case <-time.After(tt.within):
				t.Fatalf("validating %d breakdowns took over %v", tt.n, tt.within)
			}
		})
	}
}

// Within the cap the rule still finds a repeated property, wherever it sits.
func TestBreakdownsMustBeUnique(t *testing.T) {
	const rule = "spec: insight_query_spec.unique_breakdown_properties"
	tests := []struct {
		name  string
		props []string
		want  []string
	}{
		{name: "five distinct", props: []string{"$country", "$browser", "$os", "$device_type", "$city"}},
		{name: "first and last repeat", props: []string{"$country", "$browser", "$os", "$device_type", "$country"}, want: []string{rule}},
		{name: "neighbours repeat", props: []string{"$browser", "$os", "$os"}, want: []string{rule}},
		{name: "two alone", props: []string{"$os", "$os"}, want: []string{rule}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := trendsQuery(func(s *insightsv1.InsightQuerySpec) { s.SetBreakdowns(breakdownsOf(tt.props...)) })
			if got := brokenRules(protovalidate.Validate(req)); !slices.Equal(got, tt.want) {
				t.Errorf("breakdowns %q broke %q, want %q", tt.props, got, tt.want)
			}
		})
	}
}

// noteID is a well-formed annotation id.
const noteID = "0123456789abcdefghij"

// eventQueries returns n event queries on kind "a", then the extra ones.
func eventQueries(n int, extra ...*insightsv1.EventQuery) []*insightsv1.EventQuery {
	out := make([]*insightsv1.EventQuery, 0, n+len(extra))
	for range n {
		out = append(out, eventOn("a"))
	}
	return append(out, extra...)
}

// eventFilters returns n event filters on kind "a", then the extra ones.
func eventFilters(n int, extra ...*commonv1.EventFilter) []*commonv1.EventFilter {
	out := make([]*commonv1.EventFilter, 0, n+len(extra))
	for range n {
		out = append(out, commonv1.EventFilter_builder{Kind: proto.String("a")}.Build())
	}
	return append(out, extra...)
}

func specOf(insightType insightsv1.InsightType, events []*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
	return insightsv1.InsightQuerySpec_builder{InsightType: insightType.Enum(), Events: events}.Build()
}

func userFlowOf(events []*insightsv1.EventQuery) *insightsv1.InsightQuerySpec {
	s := specOf(insightsv1.InsightType_INSIGHT_TYPE_USER_FLOW, events)
	s.SetUserFlow(&insightsv1.UserFlowQuery{})
	return s
}

// markdownTiles returns n new markdown tiles, then the extra ones.
func markdownTiles(n int, extra ...*shareddashboardsv1.Tile) []*shareddashboardsv1.Tile {
	out := make([]*shareddashboardsv1.Tile, 0, n+len(extra))
	for range n {
		out = append(out, shareddashboardsv1.Tile_builder{Markdown: proto.String("m")}.Build())
	}
	return append(out, extra...)
}

// tileIDs returns the ids t0 to t<n-1>, then the extra ones.
func tileIDs(n int, extra ...string) []string {
	out := make([]string, 0, n+len(extra))
	for i := range n {
		out = append(out, fmt.Sprintf("t%d", i))
	}
	return append(out, extra...)
}

// existingTiles returns tiles with the ids tileIDs returns.
func existingTiles(n int, extra ...string) []*shareddashboardsv1.Tile {
	ids := tileIDs(n, extra...)
	out := make([]*shareddashboardsv1.Tile, len(ids))
	for i, id := range ids {
		out[i] = shareddashboardsv1.Tile_builder{Id: proto.String(id)}.Build()
	}
	return out
}

// maskOf returns an update mask naming emoji n times, then the extra paths.
func maskOf(n int, extra ...string) *fieldmaskpb.FieldMask {
	paths := make([]string, 0, n+len(extra))
	for range n {
		paths = append(paths, "emoji")
	}
	return &fieldmaskpb.FieldMask{Paths: append(paths, extra...)}
}

func editDashboard(tiles []*shareddashboardsv1.Tile, remove []string) *shareddashboardsv1.UpsertRequest {
	return shareddashboardsv1.UpsertRequest_builder{
		Id: proto.String("d"), UpdateTime: timestamppb.New(listRuleDay), Tiles: tiles, Remove: remove,
	}.Build()
}

func editNote(set func(r *annotationsv1.UpdateRequest)) *annotationsv1.UpdateRequest {
	r := annotationsv1.UpdateRequest_builder{
		Id: proto.String(noteID), Text: proto.String("x"), StartTime: timestamppb.New(listRuleDay),
	}.Build()
	set(r)
	return r
}

// Message rules, and a field's own cel rules, run before the field's max_items, so
// a rule that walks a list sees a list of any length. Each starts with the list's
// size guard: it passes a list over the cap, which the cap or a later rule then
// refuses, and refusing 100,000 items costs what refusing one over the cap does.
func TestListRulesSkipListsOverTheirCap(t *testing.T) {
	tests := []struct {
		name    string
		limit   int
		refused string // the first rule broken
		build   func(n int) proto.Message
	}{
		{name: "trends events, none hidden", limit: 50, refused: "events: repeated.max_items", build: func(n int) proto.Message {
			return specOf(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, eventQueries(n))
		}},
		{name: "trends events with a usual range", limit: 50, refused: "events: repeated.max_items", build: func(n int) proto.Message {
			s := specOf(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, eventQueries(n))
			s.SetIncludeUsualRange(true)
			return s
		}},
		{name: "user flow events, none summed", limit: 50, refused: "insight_query_spec.user_flow_no_events", build: func(n int) proto.Message {
			return userFlowOf(eventQueries(n))
		}},
		{name: "breakdowns", limit: 5, refused: "breakdowns: repeated.max_items", build: func(n int) proto.Message {
			s := specOf(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, eventQueries(1))
			props := make([]string, n)
			for i := range props {
				props[i] = fmt.Sprintf("p%d", i)
			}
			s.SetBreakdowns(breakdownsOf(props...))
			return s
		}},
		{name: "breakdowns of a funnel whose part is asked for", limit: 5, refused: "funnel_condition.spec.breakdowns: repeated.max_items", build: func(n int) proto.Message {
			s := specOf(insightsv1.InsightType_INSIGHT_TYPE_FUNNEL, eventQueries(2))
			props := make([]string, n)
			for i := range props {
				props[i] = fmt.Sprintf("p%d", i)
			}
			s.SetBreakdowns(breakdownsOf(props...))
			return profilesv1.ListRequest_builder{FunnelCondition: profilesv1.ProfileListFunnelCondition_builder{
				Spec: s,
				TimeRange: commonv1.TimeRange_builder{
					From: timestamppb.New(listRuleDay), To: timestamppb.New(listRuleDay.Add(time.Hour)),
				}.Build(),
				Breakdown: map[string]string{"p0": "a"},
			}.Build()}.Build()
		}},
		{name: "activity feed events", limit: 50, refused: "events: repeated.max_items", build: func(n int) proto.Message {
			return activityv1.GetActivityFeedRequest_builder{DistinctId: proto.String("u"), Events: eventFilters(n)}.Build()
		}},
		{name: "event explorer events", limit: 50, refused: "events: repeated.max_items", build: func(n int) proto.Message {
			return activityv1.GetEventExplorerRequest_builder{Events: eventFilters(n)}.Build()
		}},
		{name: "new dashboard tiles", limit: 100, refused: "tiles: repeated.max_items", build: func(n int) proto.Message {
			return shareddashboardsv1.UpsertRequest_builder{DisplayName: proto.String("d"), Tiles: markdownTiles(n)}.Build()
		}},
		{name: "edited dashboard tiles", limit: 100, refused: "tiles: repeated.max_items", build: func(n int) proto.Message {
			return editDashboard(existingTiles(n), nil)
		}},
		{name: "removed dashboard tiles", limit: 100, refused: "remove: repeated.max_items", build: func(n int) proto.Message {
			return editDashboard(nil, tileIDs(n))
		}},
		{name: "note update mask, text unset", limit: 20, refused: "update_mask: update_mask_paths_max", build: func(n int) proto.Message {
			return editNote(func(r *annotationsv1.UpdateRequest) { r.ClearText(); r.SetUpdateMask(maskOf(n)) })
		}},
		{name: "note update mask, start unset", limit: 20, refused: "update_mask: update_mask_paths_max", build: func(n int) proto.Message {
			return editNote(func(r *annotationsv1.UpdateRequest) { r.ClearStartTime(); r.SetUpdateMask(maskOf(n)) })
		}},
		{name: "note update mask, a range", limit: 20, refused: "update_mask: update_mask_paths_max", build: func(n int) proto.Message {
			return editNote(func(r *annotationsv1.UpdateRequest) {
				r.SetEndTime(timestamppb.New(listRuleDay.Add(time.Hour)))
				r.SetUpdateMask(maskOf(n))
			})
		}},
		{name: "note update mask, ongoing with an end", limit: 20, refused: "update_mask: update_mask_paths_max", build: func(n int) proto.Message {
			return editNote(func(r *annotationsv1.UpdateRequest) {
				r.SetEndTime(timestamppb.New(listRuleDay.Add(time.Hour)))
				r.SetOngoing(true)
				r.SetUpdateMask(maskOf(n))
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validate := func(m proto.Message) error { return protovalidate.Validate(m, protovalidate.WithFailFast()) }
			over, far := tt.build(tt.limit+1), tt.build(100_000)
			for _, m := range []proto.Message{over, far} {
				if got := brokenRules(validate(m)); !slices.Equal(got, []string{tt.refused}) {
					t.Fatalf("a list over its cap of %d broke %q, want %q", tt.limit, got, tt.refused)
				}
			}
			base := testing.AllocsPerRun(3, func() { _ = validate(over) })
			long := testing.AllocsPerRun(3, func() { _ = validate(far) })
			if long > base+1000 {
				t.Errorf("refusing 100,000 items took %.0f allocations and %d items %.0f: a rule walks the list before its cap",
					long, tt.limit+1, base)
			}
		})
	}
}

// The size guard that lets a rule pass a list over its cap must not pass one at
// the cap: there the rule still finds the one item that breaks it.
func TestListRulesApplyAtTheCap(t *testing.T) {
	sum := insightsv1.EventQuery_builder{
		Event:               commonv1.EventFilter_builder{Kind: proto.String("a")}.Build(),
		Aggregation:         insightsv1.AggregationType_AGGREGATION_TYPE_SUM.Enum(),
		AggregationProperty: proto.String("p"),
	}.Build()
	hidden := insightsv1.EventQuery_builder{
		Event:  commonv1.EventFilter_builder{Kind: proto.String("a")}.Build(),
		Hidden: proto.Bool(true),
	}.Build()
	tests := []struct {
		name string
		msg  proto.Message
		rule string
	}{
		{
			name: "a hidden event with no formula",
			msg:  specOf(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, eventQueries(49, hidden)),
			rule: "insight_query_spec.hidden_needs_formula",
		},
		{
			name: "a sum outside trends",
			msg:  userFlowOf(eventQueries(49, sum)),
			rule: "insight_query_spec.numeric_agg_only_trends_segmentation",
		},
		{
			name: "a sum to explain",
			msg: findingsv1.ExplainRequest_builder{
				Spec: specOf(insightsv1.InsightType_INSIGHT_TYPE_TRENDS, eventQueries(49, sum)),
				TimeRange: commonv1.TimeRange_builder{
					From: timestamppb.New(listRuleDay), To: timestamppb.New(listRuleDay.Add(time.Hour)),
				}.Build(),
				Granularity: insightsv1.Granularity_GRANULARITY_HOUR.Enum(),
			}.Build(),
			rule: "explain_request.counts_only",
		},
		{
			name: "an empty activity feed event",
			msg: activityv1.GetActivityFeedRequest_builder{
				DistinctId: proto.String("u"), Events: eventFilters(49, &commonv1.EventFilter{}),
			}.Build(),
			rule: "activity_feed.events_non_empty_in_multi",
		},
		{
			name: "an empty event explorer event",
			msg:  activityv1.GetEventExplorerRequest_builder{Events: eventFilters(49, &commonv1.EventFilter{})}.Build(),
			rule: "event_explorer.events_non_empty_in_multi",
		},
		{
			name: "a tile with an id on a new dashboard",
			msg: shareddashboardsv1.UpsertRequest_builder{
				DisplayName: proto.String("d"),
				Tiles:       markdownTiles(99, shareddashboardsv1.Tile_builder{Id: proto.String("t"), Markdown: proto.String("m")}.Build()),
			}.Build(),
			rule: "upsert_request.create_is_new",
		},
		{
			name: "a new tile with no content",
			msg:  editDashboard(append(existingTiles(99), &shareddashboardsv1.Tile{}), nil),
			rule: "upsert_request.new_tile_content",
		},
		{
			name: "a tile id twice",
			msg:  editDashboard(existingTiles(99, "t0"), nil),
			rule: "upsert_request.tile_ids_unique",
		},
		{
			name: "a removed id twice",
			msg:  editDashboard(nil, tileIDs(99, "t0")),
			rule: "upsert_request.tile_ids_unique",
		},
		{
			name: "a note's text named and unset",
			msg:  editNote(func(r *annotationsv1.UpdateRequest) { r.ClearText(); r.SetUpdateMask(maskOf(19, "text")) }),
			rule: "text_required",
		},
		{
			name: "a note's start named and unset",
			msg:  editNote(func(r *annotationsv1.UpdateRequest) { r.ClearStartTime(); r.SetUpdateMask(maskOf(19, "start_time")) }),
			rule: "start_time_required",
		},
		{
			name: "a note's range under a minute",
			msg: editNote(func(r *annotationsv1.UpdateRequest) {
				r.SetEndTime(timestamppb.New(listRuleDay.Add(30 * time.Second)))
				r.SetUpdateMask(maskOf(18, "start_time", "end_time"))
			}),
			rule: "range_length",
		},
		{
			name: "an ongoing note with an end",
			msg: editNote(func(r *annotationsv1.UpdateRequest) {
				r.SetEndTime(timestamppb.New(listRuleDay.Add(time.Hour)))
				r.SetOngoing(true)
				r.SetUpdateMask(maskOf(18, "ongoing", "end_time"))
			}),
			rule: "ongoing_without_end",
		},
		{
			name: "an unknown update mask path",
			msg:  editNote(func(r *annotationsv1.UpdateRequest) { r.SetUpdateMask(maskOf(19, "color")) }),
			rule: "update_mask: update_mask_paths",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := brokenRules(protovalidate.Validate(tt.msg)); !slices.Contains(got, tt.rule) {
				t.Fatalf("broke %q, want %s among them", got, tt.rule)
			}
		})
	}
}

// A rule that walks a list starts with the list's size guard,
// "this.<list>.size() > <max_items> || ...": message rules and a field's own cel
// rules run before the field's max_items. A path that reaches a list and goes on to
// anything but size() or an index walks it. Maps have no cap and are left out. The
// authz registry links every served service, so every request message is checked.
func TestListRulesStartWithASizeGuard(t *testing.T) {
	thisWord := regexp.MustCompile(`\bthis\b`)
	ref := regexp.MustCompile(`\bthis((?:\.[a-z_][a-z0-9_]*)+)(\[)?`)
	guard := regexp.MustCompile(`^this((?:\.[a-z_][a-z0-9_]*)+)\.size\(\) > (\d+) \|\| `)
	var visit func(protoreflect.MessageDescriptors)
	visit = func(mds protoreflect.MessageDescriptors) {
		for i := range mds.Len() {
			md := mds.Get(i)
			visit(md.Messages())
			var exprs []string
			for _, r := range proto.GetExtension(md.Options(), validate.E_Message).(*validate.MessageRules).GetCel() {
				exprs = append(exprs, r.GetExpression())
			}
			for j := range md.Fields().Len() {
				f := md.Fields().Get(j)
				for _, r := range proto.GetExtension(f.Options(), validate.E_Field).(*validate.FieldRules).GetCel() {
					// In a field's rule, this is the field's value.
					exprs = append(exprs, thisWord.ReplaceAllString(r.GetExpression(), "this."+string(f.Name())))
				}
			}
			for _, expr := range exprs {
				norm := strings.Join(strings.Fields(strings.ReplaceAll(expr, "||", " || ")), " ")
				guarded := map[string]string{}
				for rest := norm; ; {
					m := guard.FindStringSubmatch(rest)
					if m == nil {
						break
					}
					guarded[m[1]], rest = m[2], rest[len(m[0]):]
				}
				reported := map[string]bool{}
				for _, m := range ref.FindAllStringSubmatch(norm, -1) {
					list, maxItems, walks := walkedList(md, m[1], m[2] == "[")
					n, ok := guarded[list]
					if !walks || reported[list] || (ok && (maxItems == 0 || n == strconv.Itoa(maxItems))) {
						continue
					}
					reported[list] = true
					want := "<cap>"
					if maxItems > 0 {
						want = strconv.Itoa(maxItems)
					}
					t.Errorf("%s: %q walks this%s; start it with this%s.size() > %s ||", md.FullName(), norm, list, list, want)
				}
			}
		}
	}
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		visit(fd.Messages())
		return true
	})
}

// walkedList follows path, such as ".spec.events.all", from md to the first list
// on it. It returns that list's path and max_items, and whether path walks it.
func walkedList(md protoreflect.MessageDescriptor, path string, indexed bool) (list string, maxItems int, walks bool) {
	names := strings.Split(path[1:], ".")
	for i, name := range names {
		if md == nil {
			return "", 0, false
		}
		f := md.Fields().ByName(protoreflect.Name(name))
		if f == nil || f.IsMap() {
			return "", 0, false
		}
		if f.IsList() {
			rest := names[i+1:]
			rules, _ := proto.GetExtension(f.Options(), validate.E_Field).(*validate.FieldRules)
			walks = (len(rest) == 0 && !indexed) || (len(rest) > 0 && rest[0] != "size")
			return "." + strings.Join(names[:i+1], "."), int(rules.GetRepeated().GetMaxItems()), walks
		}
		md = f.Message()
	}
	return "", 0, false
}
