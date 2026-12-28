package seed

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	chseed "github.com/pug-sh/pug/internal/app/seed/clickhouse"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
)

// Kind is what a demo project holds.
type Kind int

const (
	Old      Kind = iota // what the generator before the script wrote
	Building             // the first part of the script's history. Visitors don't get it yet.
	Finished             // the script's whole history, and what came after
)

const (
	demoName     = "Pug & Pals"
	buildingName = demoName + " (being built)"
	besideName   = demoName + " (new)" // for a demo that is finished while another project has its name
)

// kindOf tells what p holds by its creation time, which only FinishDemo moves to the start of a cycle, and by its name until then.
func kindOf(p dbread.Project) Kind {
	switch {
	case chseed.IsCycleStart(p.CreateTime.Time):
		return Finished
	case p.DisplayName == buildingName:
		return Building
	default:
		return Old
	}
}

// pickDemo finds the demo among live, its org's projects from the oldest on: a finished one, else one that is being built, else an old
// one. With rebuild an old one doesn't count.
func pickDemo(live []dbread.Project, rebuild bool) (_ dbread.Project, _ Kind, found bool) {
	kinds := []Kind{Finished, Building, Old}
	if rebuild {
		kinds = kinds[:2]
	}
	for _, kind := range kinds {
		if i := slices.IndexFunc(live, func(p dbread.Project) bool { return kindOf(p) == kind }); i >= 0 {
			return live[i], kind, true
		}
	}
	return dbread.Project{}, Building, false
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
	if len(live) > 0 {
		slog.InfoContext(ctx, "the old demo stays as it is, without new traffic; delete it once the new one is finished and looks right",
			slog.String("project_id", live[0].ID), slog.String("command", "pug projects delete "+live[0].ID+" --actor <who>"))
	}
	return dbread.Project(p), nil
}

// FinishDemo makes a demo that is built the one that visitors get. It gives the project its name, and start, when the script's history
// began, as its creation time. The jobs that write notes look at nothing before that, so they find no half-built history.
func FinishDemo(ctx context.Context, pg *pgxpool.Pool, projectID string, start time.Time) error {
	tag, err := pg.Exec(ctx, `
		UPDATE projects p SET create_time = $2, display_name = CASE WHEN EXISTS (
			SELECT 1 FROM projects o WHERE o.org_id = p.org_id AND o.display_name = $3 AND o.deletion_time IS NULL
		) THEN $4 ELSE $3 END
		WHERE id = $1 AND deletion_time IS NULL`, projectID, start, demoName, besideName)
	if err != nil {
		return fmt.Errorf("finish the demo: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("finish the demo: there is no live project %s", projectID)
	}
	return nil
}
