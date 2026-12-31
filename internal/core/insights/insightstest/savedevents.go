package insightstest

import (
	"context"

	"github.com/pug-sh/pug/internal/core/savedevents"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// SavedEvents is what every project has saved, for insights.WithSavedEvents.
type SavedEvents []savedevents.SavedEvent

func (s SavedEvents) Fill(
	_ context.Context, _ string, chart *insightsv1.InsightQuerySpec,
) (*insightsv1.InsightQuerySpec, map[string]string, error) {
	return savedevents.Fill(chart, s)
}
