package ideas

import (
	"cmp"
	"slices"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// same says whether two events are the same, whatever order their filters and the values of a list are in.
func same(a, b *commonv1.EventFilter) bool { return proto.Equal(inOrder(a), inOrder(b)) }

// sameOutcome is same for outcomes.
func sameOutcome(a, b *ideasv1.Outcome) bool {
	if a.HasSameDayEvent() && b.HasSameDayEvent() {
		return same(a.GetSameDayEvent().GetEvent(), b.GetSameDayEvent().GetEvent())
	}
	return a.WhichKind() == b.WhichKind()
}

// inOrder is the form that an event has in common with every other that says the same.
func inOrder(event *commonv1.EventFilter) *commonv1.EventFilter {
	var filters []*commonv1.PropertyFilter
	for _, f := range event.GetFilters() {
		f = proto.CloneOf(f)
		if op := f.GetOperator(); op == commonv1.FilterOperator_FILTER_OPERATOR_IN || op == commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN {
			// Those of a range stay: they are its start and its end.
			f.SetValues(slices.Compact(slices.Sorted(slices.Values(f.GetValues()))))
		}
		f.SetValue(f.GetValue()) // an empty one is as good as none
		f.ClearSource()          // the property's name says where to read it, as an idea has no filter by a profile
		filters = append(filters, f)
	}
	slices.SortFunc(filters, func(a, b *commonv1.PropertyFilter) int {
		return cmp.Or(cmp.Compare(a.GetProperty(), b.GetProperty()), cmp.Compare(a.GetOperator(), b.GetOperator()),
			cmp.Compare(a.GetValue(), b.GetValue()), slices.Compare(a.GetValues(), b.GetValues()))
	})
	filters = slices.CompactFunc(filters, func(a, b *commonv1.PropertyFilter) bool { return proto.Equal(a, b) })
	return commonv1.EventFilter_builder{Kind: proto.String(event.GetKind()), Filters: filters}.Build()
}
