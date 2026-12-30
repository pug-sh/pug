package lint_test

import (
	"testing"

	"github.com/pug-sh/pug/internal/lint"
)

func TestPgTypeInArgumentContainers(t *testing.T) {
	const fixture = `package fixture
import (
	"context"
	"database/sql"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func bind(ctx context.Context, pool *pgxpool.Pool, batch *pgx.Batch, end *time.Time, rows pgx.Rows) {
	_, _ = pool.Exec(ctx, "update notes set end_time = $1", []any{end}...)
	_, _ = pool.Query(ctx, "select start_time from notes where end_time = @end", pgx.NamedArgs{"end": end})
	batch.Queue("update notes set end_time = @end", &pgx.StrictNamedArgs{"end": end})
	_ = rows.Scan([]any{&end}...)
	_ = rows.Scan(end) // Scans into a time.Time, not a nullable *time.Time.
	var nullable sql.NullTime
	scan := []any{&nullable}
	_ = rows.Scan(scan...)
	valid := pgtype.Timestamptz{}
	_, _ = pool.Exec(ctx, "update notes set end_time = @end", &pgx.NamedArgs{"end": valid})
	args := pgx.NamedArgs{"end": end}
	_ = pool.QueryRow(ctx, "select start_time from notes where end_time = @end", args)
	_, _ = pool.Exec(ctx, "update notes set end_time = $1",
		[]any{end}...) // puglint:exempt
	_, _ = pool.Exec(ctx, "select $1", &rewriter{}, valid)
	var queryArgs = []any{end}
	_ = pool.QueryRow(ctx, "select $1", queryArgs...)
	_, _ = pool.Exec(ctx, "select $1", &[]pgx.QueryExecMode{pgx.QueryExecModeExec}[0])
	_, _ = pool.Exec(statement(ctx))
	changed := []any{end}
	changed[0] = valid
	_, _ = pool.Exec(ctx, "select $1", changed...)
	_, _ = (*pgxpool.Pool).Exec(pool, ctx, "select @end", &pgx.NamedArgs{"end": valid})
	_, _ = pool.Exec(ctx, "select $1, $2", pgx.QueryResultFormats{1}, &rewriter{}) // Exec binds both.
	_, _ = pool.Exec(ctx, "select $1", []any{1: valid, 0: &rewriter{}}...)
	_, _ = pool.Exec(ctx, "select $1, $2", []any{1: &rewriter{}}...) // The nil before it is bound, so it is too.
	_ = rows.Scan([]any{1: &end}...)
	_, _ = pool.SendBatch(ctx, batch).Exec() // Takes nothing to check.
}

func statement(ctx context.Context) (context.Context, string, int) {
	return ctx, "select $1", 1
}

type rewriter struct{}

func (*rewriter) RewriteQuery(_ context.Context, _ *pgx.Conn, query string, args []any) (string, []any, error) {
	return query, args, nil
}
`
	const why = " crosses to or from Postgres; a value that can be null is a pgtype value"
	got := analyzeFixture(t, lint.PgType, "internal/lint/fixtures", fixture)
	assertDiagnostics(t, got, []string{
		"13: *time.Time" + why,
		"14: *time.Time" + why,
		"15: *time.Time" + why,
		"16: *time.Time" + why,
		"19: sql.NullTime" + why,
		"23: *time.Time" + why,
		"28: *time.Time" + why,
		"30: *pgx.QueryExecMode" + why,
		"36: *fixture.rewriter" + why,
		"38: *fixture.rewriter" + why,
		"39: *time.Time" + why,
	})
}

func TestPgTypeInStructCollectors(t *testing.T) {
	const fixture = `package fixture
import (
	"database/sql"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type embedded struct {
	End *time.Time
}

type row struct {
	embedded
	Count sql.NullInt64
	Ignored *string ` + "`db:\"-\"`" + `
	unexported *string
	Start pgtype.Timestamptz
}

func collect(rows pgx.Rows) {
	_, _ = pgx.CollectRows(rows, pgx.RowToStructByName[row])
	_, _ = pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[row])
	_, _ = pgx.CollectRows(rows, pgx.RowToAddrOfStructByNameLax[row])
}
`
	got := analyzeFixture(t, lint.PgType, "internal/lint/fixtures", fixture)
	assertDiagnostics(t, got, []string{
		"23: fixture.row.Count crosses to or from Postgres as sql.NullInt64; a value that can be null is a pgtype value",
		"23: fixture.row.End crosses to or from Postgres as *time.Time; a value that can be null is a pgtype value",
		"24: fixture.row.Count crosses to or from Postgres as sql.NullInt64; a value that can be null is a pgtype value",
		"24: fixture.row.End crosses to or from Postgres as *time.Time; a value that can be null is a pgtype value",
		"25: fixture.row.Count crosses to or from Postgres as sql.NullInt64; a value that can be null is a pgtype value",
		"25: fixture.row.End crosses to or from Postgres as *time.Time; a value that can be null is a pgtype value",
	})
}

func TestPgTypeInForEachRow(t *testing.T) {
	const fixture = `package fixture
import (
	"database/sql"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func each(rows pgx.Rows, use func() error) {
	var name string
	var start pgtype.Timestamptz
	var end *time.Time
	var count sql.NullInt64
	_, _ = pgx.ForEachRow(rows, []any{&name, &start, &end}, use)
	scans := []any{nil, &count}
	_, _ = pgx.ForEachRow(rows, scans, use)
	_, _ = pgx.ForEachRow(rows, []any{&end}, use) // puglint:exempt
	_, _ = pgx.ForEachRow(arguments(rows, use))
}

func arguments(rows pgx.Rows, use func() error) (pgx.Rows, []any, func() error) {
	return rows, nil, use
}
`
	const why = " crosses to or from Postgres; a value that can be null is a pgtype value"
	got := analyzeFixture(t, lint.PgType, "internal/lint/fixtures", fixture)
	assertDiagnostics(t, got, []string{
		"15: *time.Time" + why,
		"16: sql.NullInt64" + why,
	})
}
