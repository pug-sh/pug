package insights

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// The names are asked for after the counting. Until then the last event of one can be gone.
func TestPathAnswer_NameIsGone(t *testing.T) {
	signedUp := commonv1.EventFilter_builder{Kind: proto.String("signed_up")}.Build()
	s := newPathScan(insightsv1.QueryRequest_builder{Spec: insightsv1.InsightQuerySpec_builder{
		UserFlow: insightsv1.UserFlowQuery_builder{After: signedUp}.Build(),
	}.Build()}.Build(), "acme", time.Now())

	const viewed, asked = firstName, firstName + 1
	picked, others, end := pathPicked.number(), pathOthers.number(), pathEnd.number()
	result := s.answer([]pathMove{
		{0, 0, 0, 6},
		{1, picked, viewed, 3}, {1, picked, asked, 2}, {1, picked, others, 1},
		{2, viewed, end, 3}, {2, asked, end, 2}, {2, others, end, 1},
	}, map[uint64]string{viewed: "viewed"})

	var got []string
	for _, node := range result.GetNodes() {
		got = append(got, fmt.Sprintf("%s (others: %t) %d", node.GetLabel(), node.GetIsOthers(), node.GetValue()))
	}
	for _, link := range result.GetLinks() {
		got = append(got, fmt.Sprint("link ", link.GetValue()))
	}
	want := []string{"signed_up (others: false) 6", "viewed (others: false) 3", "$others (others: true) 3", "link 3", "link 3"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// A chart asks for no numbers and draws what it gets, so they have to be what fits.
func TestPathAnswer_AsMuchAsAChartHasRoomFor(t *testing.T) {
	signedUp := commonv1.EventFilter_builder{Kind: proto.String("signed_up")}.Build()
	for name, tc := range map[string]struct {
		flow         insightsv1.UserFlowQuery_builder
		steps, names int32
	}{
		"from the start of a session": {insightsv1.UserFlowQuery_builder{}, 5, 20},
		"after an event":              {insightsv1.UserFlowQuery_builder{After: signedUp}, 4, 7},
		"before one":                  {insightsv1.UserFlowQuery_builder{Before: signedUp}, 4, 7},
		"with numbers of its own":     {insightsv1.UserFlowQuery_builder{After: signedUp, MaxHops: proto.Int32(10), MaxNodes: proto.Int32(50)}, 10, 50},
	} {
		if got := resolveUserFlowParams(tc.flow.Build()); got.maxHops != tc.steps || got.maxNodes != tc.names {
			t.Errorf("%s: %d steps of %d names, want %d of %d", name, got.maxHops, got.maxNodes, tc.steps, tc.names)
		}
	}
}

// With its default frame, ClickHouse keeps every name in memory until it has numbered the last one.
func TestPathMoves_RankingWindowFrame(t *testing.T) {
	signedUp := commonv1.EventFilter_builder{Kind: proto.String("signed_up")}.Build()
	q, err := newPathScan(insightsv1.QueryRequest_builder{Spec: insightsv1.InsightQuerySpec_builder{
		UserFlow: insightsv1.UserFlowQuery_builder{After: signedUp}.Build(),
	}.Build()}.Build(), "acme", time.Now()).moves()
	if err != nil {
		t.Fatal(err)
	}
	sql, _, err := q.Build()
	if err != nil {
		t.Fatal(err)
	}
	ranks, framed := strings.Count(sql, "dense_rank() OVER"), strings.Count(sql, " RANGE BETWEEN CURRENT ROW AND CURRENT ROW)")
	if ranks != 2 || framed != ranks {
		t.Errorf("%d of %d ranks free what they have numbered, want 2 of 2", framed, ranks)
	}
}
