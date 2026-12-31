package savedevents

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	commonerrorsv1 "github.com/pug-sh/pug/internal/gen/proto/common/errors/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// MissingError is a chart of a saved event that its project has deleted, or never had. Message says so to whoever asked.
type MissingError struct {
	Reason  commonerrorsv1.ErrorReason
	Message string
}

func (e *MissingError) Error() string { return e.Message }

// Fill is the function Fill with the project's saved events as they are now. It reads them only for a chart that has one.
func (s *Service) Fill(
	ctx context.Context, projectID string, chart *insightsv1.InsightQuerySpec,
) (filled *insightsv1.InsightQuerySpec, names map[string]string, err error) {
	ids := inChart(chart)
	if len(ids) == 0 {
		return chart, nil, nil
	}
	rows, err := s.read.SavedEventsByID(ctx, dbread.SavedEventsByIDParams{ProjectID: projectID, Ids: ids})
	if err != nil {
		err = fmt.Errorf("read a chart's saved events: %w", err)
		recordFailure(ctx, "read", err)
		return nil, nil, err
	}
	saved := make([]SavedEvent, len(rows))
	for i, row := range rows {
		if saved[i], err = decode(row); err != nil {
			recordFailure(ctx, "read", err)
			return nil, nil, err
		}
	}
	return Fill(chart, saved)
}

// Fill returns a copy of chart that holds the events which its saved events stand for, and what each of those is called, by
// its kind in the chart. The chart itself stays as it is: that is what tiles and links keep, so that they follow a change of
// the saved event. It returns a MissingError when saved lacks one, or has it as deleted.
func Fill(chart *insightsv1.InsightQuerySpec, saved []SavedEvent) (*insightsv1.InsightQuerySpec, map[string]string, error) {
	filled, names := proto.CloneOf(chart), map[string]string{}
	for _, event := range filled.GetEvents() {
		id, ok := savedID(event)
		if !ok {
			continue
		}
		i := slices.IndexFunc(saved, func(e SavedEvent) bool { return e.ID == id })
		switch {
		case i < 0:
			return nil, nil, &MissingError{
				Reason:  commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_NOT_FOUND,
				Message: fmt.Sprintf("This project has no saved event with the ID %s. Pick another event in its place.", id),
			}
		case !saved[i].DeleteTime.IsZero():
			return nil, nil, &MissingError{
				Reason:  commonerrorsv1.ErrorReason_ERROR_REASON_SAVED_EVENT_DELETED,
				Message: fmt.Sprintf(`The saved event "%s" was deleted. Pick another event in its place.`, saved[i].DisplayName),
			}
		}
		event.SetOneOf(saved[i].Events)
		names[event.GetEvent().GetKind()] = saved[i].DisplayName
	}
	return filled, names, nil
}

// inChart is the ids of a chart's saved events.
func inChart(chart *insightsv1.InsightQuerySpec) []string {
	var ids []string
	for _, event := range chart.GetEvents() {
		if id, ok := savedID(event); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// savedID is the id of the saved event that an event of a chart is, if it is one.
func savedID(event *insightsv1.EventQuery) (string, bool) {
	kind := event.GetEvent().GetKind()
	return strings.TrimPrefix(kind, "@"), chq.IsSavedEvent(kind)
}
