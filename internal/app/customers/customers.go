// Package customers is the operator CLI behind `pug customers`. It uses only Postgres.
package customers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sethvargo/go-envconfig"

	corecustomers "github.com/pug-sh/pug/internal/core/customers"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

type CLI struct {
	svc *corecustomers.Service
	pgW *pgxpool.Pool
}

// New builds its own pool: this binary runs one command and exits.
func New(ctx context.Context) (*CLI, error) {
	var cfg postgres.Config
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, fmt.Errorf("postgres config: %w", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres writer pool: %w", err)
	}
	return &CLI{svc: corecustomers.NewService(pgW), pgW: pgW}, nil
}

func (c *CLI) Close() { c.pgW.Close() }

// OptOut ends the events about an account's use of pug, and says how to erase those that were sent before.
func (c *CLI) OptOut(ctx context.Context, out io.Writer, email, actor string) error {
	// cobra's required check still lets --actor "" through.
	if strings.TrimSpace(actor) == "" {
		return errors.New("--actor must not be blank")
	}
	before, err := c.svc.OptOutOfAnalytics(ctx, email, actor)
	if err != nil {
		return err
	}
	did := "opted out. The server sends nothing more about their use of pug, nor does a dashboard that knows analytics_opted_out, once it is loaded again."
	if before.AnalyticsOptOutTime.Valid {
		did = fmt.Sprintf("opted out already, on %s (%s). Nothing changed.", since(before), before.AnalyticsOptOutActor.String)
	}
	_, err = fmt.Fprintf(out, `%s %s

What was sent before is still there. This erases it in the project that PUG_SELF_ANALYTICS_PROJECT_ID names:

curl -X POST "$PUG_API_BASE_URL%s" \
  -H 'Content-Type: application/json' -H 'x-api-key: <a private key of that project>' \
  -d '{"external_id": "%s"}'
`, before.Email, did, profilesv1connect.ProfilesServiceDeleteDataSubjectProcedure, before.ID)
	return err
}

// OptIn takes that back.
func (c *CLI) OptIn(ctx context.Context, out io.Writer, email string) error {
	before, err := c.svc.OptInToAnalytics(ctx, email)
	if err != nil {
		return err
	}
	did := "hadn't opted out. Nothing changed."
	if before.AnalyticsOptOutTime.Valid {
		did = fmt.Sprintf("is in again. What happened since %s is never sent.", since(before))
	}
	_, err = fmt.Fprintln(out, before.Email, did)
	return err
}

func since(c dbread.Customer) string {
	return c.AnalyticsOptOutTime.Time.UTC().Format("2006-01-02 15:04 UTC")
}
