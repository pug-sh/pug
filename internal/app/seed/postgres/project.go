package seed

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

const (
	demoName     = "Pug & Pals"
	buildingName = demoName + " (being built)"
	besideName   = demoName + " (new)" // for a demo that is finished while another project has the first name
)

// pickDemo finds the demo among live, its org's projects from the oldest on: a finished one, which FinishDemo has given the start of a
// cycle as its creation time, else the one that is being built, which only has its name to go by. Any other project counts as none, also
// a demo from before the script.
func pickDemo(live []dbread.Project) (_ dbread.Project, finished, found bool) {
	if i := slices.IndexFunc(live, func(p dbread.Project) bool { return chseed.IsCycleStart(p.CreateTime.Time) }); i >= 0 {
		return live[i], true, true
	}
	if i := slices.IndexFunc(live, func(p dbread.Project) bool { return p.DisplayName == buildingName }); i >= 0 {
		return live[i], false, true
	}
	return dbread.Project{}, false, false
}

// createDemoProject gives the demo's org a project to build the demo in, beside the ones it has.
func (s *Seeder) createDemoProject(ctx context.Context, orgID string, live []dbread.Project) (dbread.Project, error) {
	tx, err := s.deps.pg.Begin(ctx)
	if err != nil {
		return dbread.Project{}, fmt.Errorf("begin the demo's project: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	p, err := projects.CreateProjectInTx(ctx, dbwrite.New(tx), orgID, buildingName, "")
	if err != nil {
		return dbread.Project{}, fmt.Errorf("create a project in org %s: %w", orgID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return dbread.Project{}, fmt.Errorf("commit the demo's project: %w", err)
	}
	slog.InfoContext(ctx, "created a project to build the demo in", slog.String("org_id", orgID), slog.String("project_id", p.ID))
	for _, other := range live {
		slog.InfoContext(ctx, "the demo's org has another project, which stays as it is; if it is the demo of an earlier version, it gets no "+
			"new traffic, so delete it once the new one is finished and looks right",
			slog.String("project_id", other.ID), slog.String("name", other.DisplayName),
			slog.String("command", "pug projects delete "+other.ID+" --actor <who>"))
	}
	return dbread.Project(p), nil
}

// FinishDemo makes a demo that is built the one that visitors get. It gives the project a name that no other one of its org has, and
// start, when the script's history began, as its creation time. The jobs that write notes look at nothing before that, so they find no
// half-built history.
func FinishDemo(ctx context.Context, db dbwrite.DBTX, projectID string, start time.Time) error {
	names := []string{demoName, besideName, fmt.Sprintf("%s (%s)", demoName, projectID)}
	tag, err := db.Exec(ctx, `
		UPDATE projects p SET create_time = $2, display_name = (
			SELECT n.name FROM unnest($3::text[]) WITH ORDINALITY AS n (name, place)
			WHERE NOT EXISTS (SELECT 1 FROM projects o WHERE o.org_id = p.org_id AND o.display_name = n.name AND o.deletion_time IS NULL)
			ORDER BY n.place LIMIT 1
		)
		WHERE id = $1 AND deletion_time IS NULL`, projectID, start, names)
	if err != nil {
		return fmt.Errorf("finish the demo: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("finish the demo: there is no live project %s", projectID)
	}
	return nil
}
