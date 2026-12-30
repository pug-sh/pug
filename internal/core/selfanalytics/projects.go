package selfanalytics

import (
	"context"

	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// newProjects reports each project that somebody made, beside the one that an organization starts with.
func (s *Service) newProjects(ctx context.Context) error {
	return eachReport(ctx, s, "new projects", func(afterID string) ([]dbread.ListUnreportedNewProjectsRow, error) {
		return s.reads.ListUnreportedNewProjects(ctx, dbread.ListUnreportedNewProjectsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(p dbread.ListUnreportedNewProjectsRow) string { return p.ID }, func(p dbread.ListUnreportedNewProjectsRow) []report {
		return []report{{about: subject{orgID: p.OrgID}, kind: "project_created", key: p.ID, at: p.CreateTime.Time, extra: projectProps(p.ID, p.OrgID)}}
	})
}

// quietProjects reports each time that a project's visitors stayed away, by pug's note about it.
func (s *Service) quietProjects(ctx context.Context) error {
	return eachReport(ctx, s, "traffic gaps", func(afterID string) ([]dbread.ListUnreportedTrafficGapsRow, error) {
		return s.reads.ListUnreportedTrafficGaps(ctx, dbread.ListUnreportedTrafficGapsParams{ProjectID: s.projectID, AfterID: afterID, PageSize: pageSize})
	}, func(g dbread.ListUnreportedTrafficGapsRow) string { return g.ID }, func(g dbread.ListUnreportedTrafficGapsRow) []report {
		return []report{{about: subject{orgID: g.OrgID}, kind: "project_went_quiet", key: g.ID, at: g.StartTime.Time, extra: projectProps(g.ProjectID, g.OrgID)}}
	})
}
