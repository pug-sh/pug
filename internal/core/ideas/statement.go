package ideas

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// same says whether two events are the same, whatever order their filters and the values of a list are in.
func same(a, b *commonv1.EventFilter) bool { return proto.Equal(inOrder(a), inOrder(b)) }

// key is what an event or an outcome is known by once its words are gone: a hash of it, in the form that it has in common
// with every other that says the same. The project is in it, so that nobody sees from it whether two projects had one idea.
func key(projectID string, common proto.Message) ([]byte, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(common)
	if err != nil {
		return nil, fmt.Errorf("work out a key: %w", err)
	}
	sum := sha256.Sum256(append([]byte(projectID), data...))
	return sum[:], nil
}

// outcomeInOrder is inOrder for outcomes.
func outcomeInOrder(outcome *ideasv1.Outcome) *ideasv1.Outcome {
	if !outcome.HasSameDayEvent() {
		return outcome
	}
	event := inOrder(outcome.GetSameDayEvent().GetEvent())
	return ideasv1.Outcome_builder{SameDayEvent: ideasv1.SameDayEvent_builder{Event: event}.Build()}.Build()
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
		if len(f.GetValues()) > 0 {
			f.SetValue("") // nothing reads it beside a list or a range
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
