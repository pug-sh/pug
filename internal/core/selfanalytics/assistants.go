package selfanalytics

import (
	"context"

	commoneventsv1 "github.com/pug-sh/pug/internal/gen/proto/common/events/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// assistants reports each AI assistant that somebody connected over MCP, and again when it is disconnected.
func (s *Service) assistants(ctx context.Context) error {
	return eachReport(ctx, s, "assistants", func(afterID string) ([]dbread.ListUnreportedMCPGrantsRow, error) {
		return s.reads.ListUnreportedMCPGrants(ctx, dbread.ListUnreportedMCPGrantsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(g dbread.ListUnreportedMCPGrantsRow) string { return g.ID }, func(g dbread.ListUnreportedMCPGrantsRow) []report {
		person := subject{customerID: g.CustomerID}
		reports := []report{{about: person, key: g.ID, at: g.CodeUsedAt.Time, event: commoneventsv1.IntegrationConnectedProperties_builder{
			IntegrationId: &g.ID, IntegrationType: new("mcp"),
		}.Build()}}
		if g.RevokeTime.Valid {
			reports = append(reports, report{about: person, key: g.ID, at: g.RevokeTime.Time, event: commoneventsv1.IntegrationDisconnectedProperties_builder{
				IntegrationId: &g.ID, IntegrationType: new("mcp"),
			}.Build()})
		}
		return reports
	})
}
