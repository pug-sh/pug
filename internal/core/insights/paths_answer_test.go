package insights

import (
	"fmt"
	"slices"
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
