package ideas

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	ideasv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/ideas/v1"
)

// same says whether two events are the same, whatever order their filters and the values of a list are in.
func same(a, b *commonv1.EventFilter) bool { return slices.Equal(words(a), words(b)) }

// key is what an event or an outcome is known by once its words are gone: a hash of them. The project is in it, so that
// nobody sees from it whether two projects had one idea. A key is stored for good, and a library may change how it writes
// things down. So each word goes in as it is, after its length.
func key(projectID string, words []string) []byte {
	var data []byte
	for _, word := range slices.Concat([]string{projectID}, words) {
		data = fmt.Appendf(data, "%d:%s", len(word), word)
	}
	sum := sha256.Sum256(data)
	return sum[:]
}

// outcomeWords is words for outcomes.
func outcomeWords(outcome *ideasv1.Outcome) []string {
	out := []string{strconv.Itoa(int(outcome.WhichKind()))}
	if outcome.HasSameDayEvent() {
		out = append(out, words(outcome.GetSameDayEvent().GetEvent())...)
	}
	return out
}

// words is all that an event says, alike for any two that say the same. Keys are made of it, so what it returns for an
// event must never change.
func words(event *commonv1.EventFilter) []string {
	var filters [][]string
	for _, f := range event.GetFilters() {
		value, values := f.GetValue(), f.GetValues()
		if op := f.GetOperator(); op == commonv1.FilterOperator_FILTER_OPERATOR_IN || op == commonv1.FilterOperator_FILTER_OPERATOR_NOT_IN {
			// Those of a range stay: they are its start and its end.
			values = slices.Compact(slices.Sorted(slices.Values(values)))
		}
		if len(values) > 0 {
			value = "" // nothing reads it beside a list or a range
		}
		// The filter's source is left out. The property's name says where to read it, as an idea has no filter by a profile.
		filters = append(filters, append([]string{f.GetProperty(), strconv.Itoa(int(f.GetOperator())), value, strconv.Itoa(len(values))}, values...))
	}
	slices.SortFunc(filters, slices.Compare)
	filters = slices.CompactFunc(filters, slices.Equal)
	return append([]string{event.GetKind()}, slices.Concat(filters...)...)
}
