package lint_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/pug-sh/pug/internal/lint"
)

const moduleRoot = "../.."

const fixtureSlogxErr = `package fixtures

import (
	"context"
	"log/slog"
	sl "log/slog"

	"github.com/pug-sh/pug/internal/slogx"
)

func good(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "upsert failed", slogx.Error(err))
	slog.InfoContext(ctx, "ok", slog.String("error_code", "E42"))
}

func bad(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "upsert failed", slog.Any("error", err))
	slog.ErrorContext(ctx, "upsert failed", slog.Any("err", err))
	slog.ErrorContext(ctx, "upsert failed", slog.String("error", err.Error()))
}

func aliasedImport(ctx context.Context, err error) {
	sl.ErrorContext(ctx, "upsert failed", sl.Any("error", err))
}

func exempted(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "upsert failed", slog.Any("error", err)) // puglint:exempt
}
`

const fixtureSentinelErr = `package fixtures

import (
	"errors"
	"fmt"

	"connectrpc.com/connect"
	conn "connectrpc.com/connect"

	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
)

var ErrNotFound = errors.New("campaign row missing from postgres")

func bad() error {
	return connect.NewError(connect.CodeNotFound, ErrNotFound)
}

func badCrossPackage() error {
	return connect.NewError(connect.CodeNotFound, coreprofiles.ErrProfileNotFound)
}

func badAliasedImport() error {
	return conn.NewError(conn.CodeNotFound, ErrNotFound)
}

func good() error {
	return connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
}

func goodFormatted(id string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid campaign id %q", id))
}

func goodLocalErr(err error) error {
	return connect.NewError(connect.CodeInternal, err)
}

func badWrapped() error {
	return connect.NewError(connect.CodeInternal, fmt.Errorf("saving campaign: %w", ErrNotFound))
}

func exempted() error {
	return connect.NewError(connect.CodeNotFound, ErrNotFound) // puglint:exempt
}

func exemptedMultiline() error {
	return connect.NewError(
		connect.CodeNotFound,
		ErrNotFound) // puglint:exempt
}
`

const fixtureRecordErr = `package fixtures

import (
	"context"
	"log/slog"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

func paired(ctx context.Context, err error) {
	telemetry.RecordError(ctx, err)
	slog.ErrorContext(ctx, "query failed", slogx.Error(err))
}

func unpaired(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "query failed", slogx.Error(err))
}

func unpairedViaLogger(ctx context.Context, l *slog.Logger, err error) {
	l.ErrorContext(ctx, "query failed", slogx.Error(err))
}

func exempted(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "bad client input", slogx.Error(err)) // puglint:exempt
}

func warnIsNotAnError(ctx context.Context) {
	slog.WarnContext(ctx, "cache miss, falling back")
}

func exemptedMultiline(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "unhandled error",
		slog.String("procedure", "p"),
		slogx.Error(err)) // puglint:exempt
}

func recordedInOneBranchOnly(ctx context.Context, err, err2 error) {
	if err != nil {
		telemetry.RecordError(ctx, err)
		slog.ErrorContext(ctx, "first failed", slogx.Error(err))
	}
	if err2 != nil {
		slog.ErrorContext(ctx, "second failed", slogx.Error(err2))
	}
}

func recordedAboveTheBranch(ctx context.Context, err error) {
	telemetry.RecordError(ctx, err)
	if err != nil {
		slog.ErrorContext(ctx, "failed", slogx.Error(err))
	}
}

func stateChangeIsNotAnError(ctx context.Context, stream string) {
	slog.ErrorContext(ctx, "too many consecutive failures, restarting", slog.String("stream", stream))
}

func errorUnderAnotherKey(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "failed", slog.Any("cause", err))
}

func spreadArgsAreOpaque(ctx context.Context, args []any) {
	slog.ErrorContext(ctx, "rpc error", args...)
}

func init() {
	slog.ErrorContext(context.Background(), "counter registration failed", slogx.Error(context.Canceled))
}

type registry struct{}

func (registry) init(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "registry init failed", slogx.Error(err))
}
`

// Overlaid into a real entrypoint package: the same body flagged in fixtures
// above must go quiet in package main.
const fixtureRecordErrMain = `package main

import (
	"context"
	"log/slog"

	"github.com/pug-sh/pug/internal/slogx"
)

func lintFixtureFatal(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "fatal error", slogx.Error(err))
}
`

// The fixture is overlaid into the real rpc package, so it calls the real
// getPrincipalFromContext rather than a stub that could drift from it.
const fixturePrincipal = `package rpc

import "context"

func lintFixtureHandler(ctx context.Context) error {
	_, err := getPrincipalFromContext(ctx)
	return err
}

func lintFixtureExempt(ctx context.Context) error {
	_, err := getPrincipalFromContext(ctx) // puglint:exempt
	return err
}
`

const fixtureChqTenant = `package fixtures

import (
	"fmt"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

func leaky() *chq.Query {
	return chq.NewQuery().Select("count()").From("events")
}

func scopedInline(projectID string) *chq.Query {
	return chq.NewQuery().From("events").Where(chq.Eq("project_id", projectID))
}

func scopedViaHelper(projectID string) *chq.Query {
	return chq.NewQuery().From("events").Where(baseConds(projectID)...)
}

func baseConds(projectID string) []chq.Condition {
	return []chq.Condition{chq.Eq("project_id", projectID)}
}

func cteAliasIsNotATable() *chq.Query {
	return chq.NewQuery().Select("x").From("per_user")
}

// Naming the column is not filtering on it.
func selectsButNeverFilters() *chq.Query {
	return chq.NewQuery().Select("project_id").From("events").GroupBy("project_id")
}

func joinFragment() string {
	return "events e LEFT ANY JOIN identity_union i ON i.distinct_id = e.distinct_id"
}

func computedFromIsNotAPass() *chq.Query {
	return chq.NewQuery().From(joinFragment())
}

func aliasQualified(projectID string) *chq.Query {
	return chq.NewQuery().From(joinFragment()).Where(chq.Eq("e.project_id", projectID))
}

func exempted() *chq.Query {
	return chq.NewQuery().From("events") // puglint:exempt
}

// One filtered query does not vouch for the unfiltered one beside it.
func siblingQueryIsNotVouchedFor(projectID string) (*chq.Query, *chq.Query) {
	scoped := chq.NewQuery().From("events").Where(chq.Eq("project_id", projectID))
	return scoped, chq.NewQuery().From("profiles")
}

// The tenant table is reached through the join, not the leading relation.
func joinedTenantTable() *chq.Query {
	return chq.NewQuery().From("per_user p JOIN events e ON e.user_key = p.user_key")
}

func scopedInALaterStatement(projectID string) *chq.Query {
	q := chq.NewQuery().From("events")
	q.Where(chq.Eq("project_id", projectID))
	return q
}

func metaExpr() string {
	return "SELECT 1 AS event_index"
}

// A fragment leading with a CTE this query mounts reads that CTE's rows.
func scopedThroughItsCTE(projectID string) *chq.Query {
	agg := chq.NewQuery().From("events").Where(chq.Eq("project_id", projectID))
	return chq.NewQuery().With("agg", agg).From(fmt.Sprintf("agg a CROSS JOIN (%s) AS s", metaExpr()))
}

// Mounting a scoped CTE says nothing about a fragment that reads a table.
func mountingAScopedCTEIsNotEnough(projectID string) *chq.Query {
	agg := chq.NewQuery().From("events").Where(chq.Eq("project_id", projectID))
	return chq.NewQuery().With("agg", agg).From(joinFragment())
}

// A CTE is read only through the query that mounts it, even from a slice.
func mountedOnAScopedQuery(projectID string) *chq.Query {
	names := make([]string, 1)
	subs := make([]*chq.Query, 1)
	names[0], subs[0] = "sub_0", chq.NewQuery().From(names[0])
	return chq.NewQuery().From("events").Where(chq.Eq("project_id", projectID)).With(names[0], subs[0])
}

// Mounting excuses a fragment that names the CTE, never a named table.
func mountingDoesNotExcuseALiteralTable(projectID string) *chq.Query {
	sub := chq.NewQuery().From("profiles")
	return chq.NewQuery().From("events").Where(chq.Eq("project_id", projectID)).With("sub", sub)
}
`

func TestChqTenant(t *testing.T) {
	got := analyzeFixture(t, lint.ChqTenant, "internal/lint/fixtures", fixtureChqTenant)
	want := []string{
		`10: leaky selects from tenant-scoped table "events" without a project_id filter`,
		`31: selectsButNeverFilters selects from tenant-scoped table "events" without a project_id filter`,
		"39: computedFromIsNotAPass selects from tenant-scoped table a computed FROM fragment without a project_id filter",
		`53: siblingQueryIsNotVouchedFor selects from tenant-scoped table "profiles" without a project_id filter`,
		`58: joinedTenantTable selects from tenant-scoped table "events" without a project_id filter`,
		"80: mountingAScopedCTEIsNotEnough selects from tenant-scoped table a computed FROM fragment without a project_id filter",
		`93: mountingDoesNotExcuseALiteralTable selects from tenant-scoped table "profiles" without a project_id filter`,
	}
	assertDiagnostics(t, got, want)
}

const fixtureChqBuilder = `package fixtures

import (
	"context"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
)

const declared = "SELECT count() FROM events WHERE project_id = ?"

const table = "events"

func inline(ctx context.Context, conn driver.Conn, projectID string) error {
	return conn.QueryRow(ctx, "SELECT count() FROM "+table+" WHERE project_id = ?", projectID).Err()
}

func concatenated(columns, where string) string {
	return "SELECT " + columns + " FROM events WHERE " + where
}

func formatted(from string) string {
	return fmt.Sprintf("SELECT count() FROM %s", from)
}

func lowercaseOverLines() string {
	return "\n\tselect distinct_id\n\tfrom events"
}

func commonTable() string {
	return "WITH seen AS (SELECT id FROM profiles) SELECT count() FROM seen"
}

func startsWithADeclaredOne() string {
	return declared + " AND bot = 0"
}

func inACallback(rows pgx.Rows) ([]string, error) {
	return pgx.CollectRows(rows, func(pgx.CollectableRow) (string, error) {
		return "SELECT count() FROM events", nil
	})
}

func built(projectID string) *chq.Query {
	return chq.NewQuery().Select("count()").From("events").
		Where(chq.Eq("project_id", projectID), chq.RawCond("distinct_id IN (SELECT id FROM seen)"))
}

func readsNoTable() string { return "SELECT currentDatabase()" }

func notASelect() string { return "INSERT INTO copied SELECT * FROM events" }

func prose() string { return "with the rows from the last run" }

func onPostgres(ctx context.Context, tx pgx.Tx, orgID string) (n int, err error) {
	return n, tx.QueryRow(ctx, "select count(*) from projects where org_id = $1", orgID).Scan(&n)
}

func exempted() string {
	return "SELECT count() FROM events" // puglint:exempt
}

func exemptedOnTheClosingLine(ctx context.Context, conn driver.Conn, projectID string) error {
	return conn.Exec(ctx, "SELECT count() FROM events WHERE project_id = ?",
		projectID) // puglint:exempt
}

func readsAQuotedFrom() string { return "SELECT 'from'" }

func afterALineComment() string { return "-- what's live\nSELECT count() FROM events" }

func afterABlockComment() string { return "/* row count */ SELECT count() FROM events" }

func dashesInAQuotedName() string { return "SELECT count() AS \"total--events\" FROM events" }

func dashesInABacktickedName() string { return "SELECT count() AS \x60total--events\x60 FROM events" }
`

func TestChqBuilder(t *testing.T) {
	const why = " writes a SELECT as a string; build a ClickHouse one with chq.NewQuery, and keep a Postgres one in schema/postgres/queries"
	got := analyzeFixture(t, lint.ChqBuilder, "internal/lint/fixtures", fixtureChqBuilder)
	want := []string{
		"13: declared" + why,
		"18: inline" + why,
		"22: concatenated" + why,
		"26: formatted" + why,
		"30: lowercaseOverLines" + why,
		"34: commonTable" + why,
		"38: startsWithADeclaredOne" + why,
		"43: inACallback" + why,
		"73: afterALineComment" + why,
		"75: afterABlockComment" + why,
		"77: dashesInAQuotedName" + why,
		"79: dashesInABacktickedName" + why,
	}
	assertDiagnostics(t, got, want)
}

func TestChqBuilderSkipsTheBuilderItself(t *testing.T) {
	assertDiagnostics(t, analyze(t, lint.ChqBuilder, nil, "github.com/pug-sh/pug/internal/core/clickhouse"), nil)
}

const fixtureRollupCount = `package fixtures

import (
	"fmt"

	chq "github.com/pug-sh/pug/internal/core/clickhouse"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

const net = "toInt64(cnt) + correction"

const declared = "toFloat64(sum(cnt))"

func inAQuery(q *chq.Query) *chq.Query { return q.Select("day", "sum(cnt) AS n") }

func theColumnAlone(q *chq.Query) *chq.Query { return q.Select("cnt") }

func theTablesColumns(q *chq.Query) *chq.Query { return q.Select(rollup30m.Columns) }

func formatted(cond string) string { return fmt.Sprintf("sumIf(cnt, %s)", cond) }

func concatenated(cond string) string { return "sumIf(cnt, " + cond + ")" }

func inACallsArgument(cond string) string { return "toFloat64(" + concatenated("cnt > 0") + ")" }

func theTablesColumnsCorrected(q *chq.Query) *chq.Query { return q.Select(rollup30m.Columns, "correction") }

func corrected() string { return "sum(" + net + ")" }

func correctedBesideACondition(cond string) string { return "sumIf(toInt64(cnt) + correction, " + cond + ")" }

func namesAResult(q *chq.Query) *chq.Query { return q.Select("count() AS cnt") }

func namesAResultElsewhere() string { return "cnt" }

func anotherColumn() string { return "sum(cnt_num)" }

func exempted() string { return "sum(cnt)" } // puglint:exempt

func besideACorrectedOne(q *chq.Query) *chq.Query { return q.Select("sum(cnt) AS n", "sum("+net+") AS corrected") }

func theColumnBesideACorrectedOne(q *chq.Query) *chq.Query { return q.Select("cnt", "sum("+net+") AS corrected") }

func besideTheCorrection(q *chq.Query) *chq.Query { return q.Select("sum(cnt) AS n", "correction") }
`

func TestRollupCount(t *testing.T) {
	const why = " reads an event rollup's cnt without its correction; use rollupNet, rollupCount or rollupCountIf of internal/core/insights"
	got := analyzeFixture(t, lint.RollupCount, "internal/lint/fixtures", fixtureRollupCount)
	want := []string{
		"12: declared" + why,
		"14: inAQuery" + why,
		"16: theColumnAlone" + why,
		"18: theTablesColumns" + why,
		"20: formatted" + why,
		"22: concatenated" + why,
		"24: inACallsArgument" + why,
		"40: besideACorrectedOne" + why,
		"42: theColumnBesideACorrectedOne" + why,
		"44: besideTheCorrection" + why,
	}
	assertDiagnostics(t, got, want)
}

func TestRollupCountSkipsGeneratedQueries(t *testing.T) {
	const generated = "// Code generated by sqlc. DO NOT EDIT.\n// source: members.sql\n\npackage fixtures\n\n" +
		"const lastMember = `with members as (select count(*) as cnt from org_members) select cnt = 1 from members`\n"
	assertDiagnostics(t, analyzeFixture(t, lint.RollupCount, "internal/lint/fixtures", generated), nil)
}

func TestRollupCountSkipsWhatFillsIt(t *testing.T) {
	assertDiagnostics(t, analyze(t, lint.RollupCount, nil, "github.com/pug-sh/pug/internal/core/insights/rollup30m"), nil)
}

const fixturePgType = `package fixtures

import (
	"context"
	"database/sql"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func pointerArgument(ctx context.Context, pool *pgxpool.Pool, end *time.Time) error {
	_, err := pool.Exec(ctx, "update notes set end_time = $1", end)
	return err
}

func sqlNullArguments(ctx context.Context, tx pgx.Tx, text sql.NullString, visitors sql.Null[int64]) error {
	_, err := tx.Query(ctx, "update notes set text = $1, visitors = $2 returning id", text,
		visitors)
	return err
}

func queuedPointer(b *pgx.Batch, visitors *int64) {
	b.Queue("update notes set visitors = $1", visitors)
}

func pointerDestination(ctx context.Context, pool *pgxpool.Pool, text *string) (end *time.Time, err error) {
	return end, pool.QueryRow(ctx, "select end_time from notes where text = $1", text).Scan(&end)
}

func sqlNullDestination(rows pgx.Rows) error {
	var text sql.NullString
	return rows.Scan(&text)
}

func pointerRows(rows pgx.Rows) ([]*time.Time, error) {
	return pgx.CollectRows(rows, pgx.RowTo[*time.Time])
}

func good(ctx context.Context, pool *pgxpool.Pool, end pgtype.Timestamptz, id string) (start time.Time, err error) {
	var text pgtype.Text
	return start, pool.QueryRow(ctx, "update notes set end_time = $1 where id = $2 returning start_time, text", end, id).
		Scan(&start, &text)
}

func goodRows(rows pgx.Rows) ([]time.Time, error) {
	return pgx.CollectRows(rows, pgx.RowTo[time.Time])
}

func notPostgres(ctx context.Context, db *sql.DB) (at *time.Time, err error) {
	return at, db.QueryRowContext(ctx, "select now()").Scan(&at)
}

func exempted(ctx context.Context, pool *pgxpool.Pool, end *time.Time) error {
	_, err := pool.Exec(ctx, "update notes set end_time = $1", end) // puglint:exempt
	return err
}

func exemptedOnTheClosingLine(ctx context.Context, pool *pgxpool.Pool, end *time.Time, id string) error {
	_, err := pool.Exec(ctx, "update notes set end_time = $1 where id = $2", end,
		id) // puglint:exempt
	return err
}
`

const fixturePgTypeGenerated = `package dbwrite

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type LintFixtureKind string

type LintFixtureParams struct {
	Untyped  interface{}
	Untypeds []interface{}
	Pointer  *string
	Kind     *LintFixtureKind
	SQLNull  sql.NullString
	Null     pgtype.Text
	Text     string
	JSON     map[string]any
}

type LintFixtureResults struct {
	br pgx.BatchResults
}

func (q *Queries) LintFixture(ctx context.Context, name interface{}) (*int64, error) {
	return nil, nil
}

func (q *Queries) LintFixtureBatch(ctx context.Context, arg []LintFixtureParams) *LintFixtureResults {
	return nil
}
`

func TestPgType(t *testing.T) {
	const why = " crosses to or from Postgres; a value that can be null is a pgtype value"
	got := analyzeFixture(t, lint.PgType, "internal/lint/fixtures", fixturePgType)
	want := []string{
		"14: *time.Time" + why,
		"19: sql.NullString" + why,
		"20: sql.Null[int64]" + why,
		"25: *int64" + why,
		"29: *string" + why,
		"29: *time.Time" + why,
		"34: sql.NullString" + why,
		"38: *time.Time" + why,
	}
	assertDiagnostics(t, got, want)
}

func TestPgTypeInGeneratedCode(t *testing.T) {
	const (
		untyped  = " is untyped because sqlc can't tell its type; cast it in the query, as in nullif(@name::text, '')"
		nullable = "; have sqlc generate a pgtype value for a column that can be null"
	)
	got := analyzeFixture(t, lint.PgType, "internal/gen/repo/dbwrite", fixturePgTypeGenerated)
	want := []string{
		"14: LintFixtureParams.Untyped" + untyped,
		"15: LintFixtureParams.Untypeds" + untyped,
		"16: LintFixtureParams.Pointer is *string" + nullable,
		"17: LintFixtureParams.Kind is *dbwrite.LintFixtureKind" + nullable,
		"18: LintFixtureParams.SQLNull is sql.NullString" + nullable,
		"28: LintFixture's name" + untyped,
		"28: LintFixture's result is *int64" + nullable,
	}
	assertDiagnostics(t, got, want)
}

func TestSlogxErr(t *testing.T) {
	got := analyzeFixture(t, lint.SlogxErr, "internal/lint/fixtures", fixtureSlogxErr)
	want := []string{
		`17: use slogx.Error(err) instead of slog.Any("error", ...)`,
		`18: use slogx.Error(err) instead of slog.Any("err", ...)`,
		`19: use slogx.Error(err) instead of slog.String("error", ...)`,
		`23: use slogx.Error(err) instead of slog.Any("error", ...)`,
	}
	assertDiagnostics(t, got, want)
}

// slogx.Error is the one legitimate slog.Any("error", ...) call site.
func TestSlogxErrSkipsSlogxItself(t *testing.T) {
	got := analyze(t, lint.SlogxErr, nil, "github.com/pug-sh/pug/internal/slogx")
	assertDiagnostics(t, got, nil)
}

func TestSentinelErr(t *testing.T) {
	got := analyzeFixture(t, lint.SentinelErr, "internal/lint/fixtures", fixtureSentinelErr)
	want := []string{
		"16: sentinel ErrNotFound reaches connect.NewError; pass errors.New with an explicit client-facing message",
		"20: sentinel ErrProfileNotFound reaches connect.NewError; pass errors.New with an explicit client-facing message",
		"24: sentinel ErrNotFound reaches connect.NewError; pass errors.New with an explicit client-facing message",
		"40: sentinel ErrNotFound reaches connect.NewError; pass errors.New with an explicit client-facing message",
	}
	assertDiagnostics(t, got, want)
}

func TestPrincipal(t *testing.T) {
	got := analyzeFixture(t, lint.Principal, "internal/app/server/rpc", fixturePrincipal)
	want := []string{
		"6: lintFixtureHandler calls getPrincipalFromContext directly; use MustGetPrincipalWithCustomer or MustGetPrincipalWithProject",
	}
	assertDiagnostics(t, got, want)
}

func TestRecordErr(t *testing.T) {
	got := analyzeFixture(t, lint.RecordErr, "internal/lint/fixtures", fixtureRecordErr)
	want := []string{
		"17: unpaired logs an error without telemetry.RecordError; record it here or mark the line puglint:exempt",
		"21: unpairedViaLogger logs an error without telemetry.RecordError; record it here or mark the line puglint:exempt",
		// The sibling branch's RecordError does not cover this path; the one
		// above recordedAboveTheBranch's if does cover its log.
		"44: recordedInOneBranchOnly logs an error without telemetry.RecordError; record it here or mark the line puglint:exempt",
		// stateChangeIsNotAnError above these two carries nothing to record; an
		// error under any key, or hidden in a spread, still has to be recorded.
		"60: errorUnderAnotherKey logs an error without telemetry.RecordError; record it here or mark the line puglint:exempt",
		"64: spreadArgsAreOpaque logs an error without telemetry.RecordError; record it here or mark the line puglint:exempt",
		// The package init above is skipped; a method that happens to be named
		// init is not.
		"74: init logs an error without telemetry.RecordError; record it here or mark the line puglint:exempt",
	}
	assertDiagnostics(t, got, want)
}

func TestRecordErrSkipsEntrypoints(t *testing.T) {
	got := analyzeFixture(t, lint.RecordErr, "cmd/pug", fixtureRecordErrMain)
	assertDiagnostics(t, got, nil)
}

const fixtureExhaustiveIgnore = `package fixtures

import (
	"fmt"
	"log"
	"os"
)

type Kind int

const (
	KindA Kind = iota
	KindB
	KindC
)

func rejectsWithError(k Kind) (string, error) {
	//exhaustive:ignore the default rejects every other member
	switch k {
	case KindA:
		return "a", nil
	default:
		return "", fmt.Errorf("unsupported kind: %v", k)
	}
}

func rejectsWithFalse(k Kind) bool {
	//exhaustive:ignore not eligible falls back to the slow path
	switch k {
	case KindA, KindB:
	default:
		return false
	}
	return true
}

func dispatchesFromDefault(k Kind) Kind {
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	default:
		return KindC
	}
}

func emptyDefault(k Kind) Kind {
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	default:
	}
	return KindC
}

func noDefault(k Kind) Kind {
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	}
	return KindC
}

func dangling(k Kind) Kind {
	//exhaustive:ignore
	if k == KindA {
		return KindB
	}
	return KindC
}

func panics(k Kind) Kind {
	//exhaustive:ignore the default cannot fall through
	switch k {
	case KindA:
		return KindA
	default:
		panic("unhandled kind")
	}
}

func rejectsWithNamedZero(k Kind) (Kind, error) {
	//exhaustive:ignore KindA is the zero member, so this is a rejection
	switch k {
	case KindA:
		return KindB, nil
	default:
		return KindA, fmt.Errorf("unsupported kind: %v", k)
	}
}

func rejectsWithFloatZero(k Kind) float64 {
	//exhaustive:ignore
	switch k {
	case KindA:
		return 1.5
	default:
		return 0.0
	}
}

func dispatchesAboveRejection(k Kind) (Kind, error) {
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA, nil
	default:
		if k == KindB {
			return KindC, nil
		}
		return KindA, fmt.Errorf("unsupported kind: %v", k)
	}
}

func bareReturn(k Kind, out *Kind) {
	//exhaustive:ignore
	switch k {
	case KindA:
		*out = KindA
		return
	default:
		*out = KindC
		return
	}
}

func neitherReturnsNorPanics(k Kind) Kind {
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	default:
		_ = k
	}
	return KindC
}

func fallsThroughPastRejection(k Kind) (Kind, error) {
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA, nil
	default:
		if k == KindB {
			return KindA, fmt.Errorf("unsupported kind: %v", k)
		}
		_ = k
	}
	return KindC, nil
}

type fakeExit struct{}

func (fakeExit) Exit(int) {}

type fakeLog struct{}

func (fakeLog) Fatalf(string, ...any) {}

func shadowedPanic(k Kind) Kind {
	panic := func(string) {}
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	default:
		panic("unhandled kind")
	}
	return KindC
}

func shadowedExit(k Kind) Kind {
	var os fakeExit
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	default:
		os.Exit(1)
	}
	return KindC
}

func shadowedFatal(k Kind) Kind {
	var log fakeLog
	//exhaustive:ignore
	switch k {
	case KindA:
		return KindA
	default:
		log.Fatalf("unhandled kind: %v", k)
	}
	return KindC
}

func exits(k Kind) Kind {
	//exhaustive:ignore the default cannot fall through
	switch k {
	case KindA:
		return KindA
	default:
		os.Exit(1)
	}
	return KindC
}

func fatals(k Kind) Kind {
	//exhaustive:ignore the default cannot fall through
	switch k {
	case KindA:
		return KindA
	default:
		log.Fatalf("unhandled kind: %v", k)
	}
	return KindC
}
`

func TestExhaustiveIgnore(t *testing.T) {
	got := analyzeFixture(t, lint.ExhaustiveIgnore, "internal/lint/fixtures", fixtureExhaustiveIgnore)
	want := []string{
		"105: //exhaustive:ignore on a switch that returns from its default without rejecting; name every member instead",
		"118: //exhaustive:ignore on a switch that returns from its default without rejecting; name every member instead",
		"130: //exhaustive:ignore on a switch that has a default that can fall through; name every member instead",
		"141: //exhaustive:ignore on a switch that has a default that can fall through; name every member instead",
		"164: //exhaustive:ignore on a switch that has a default that can fall through; name every member instead",
		"176: //exhaustive:ignore on a switch that has a default that can fall through; name every member instead",
		"188: //exhaustive:ignore on a switch that has a default that can fall through; name every member instead",
		"38: //exhaustive:ignore on a switch that returns from its default without rejecting; name every member instead",
		"48: //exhaustive:ignore on a switch that has an empty default; name every member instead",
		"58: //exhaustive:ignore on a switch that has no default; name every member instead",
		"67: //exhaustive:ignore is not attached to a switch; delete it",
	}
	assertDiagnostics(t, got, want)
}

const fixturePanicCtx = `package fixtures

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"connectrpc.com/connect"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

func detached(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			ctx := context.WithoutCancel(ctx)
			slog.ErrorContext(ctx, "panic", slog.Any("panic", r))
			telemetry.RecordError(ctx, fmt.Errorf("panic: %v", r))
		}
	}()
}

func detachedInline(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			telemetry.RecordError(context.WithoutCancel(ctx), fmt.Errorf("panic: %v", r))
		}
	}()
}

func attached(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "panic", slog.Any("panic", r))
			telemetry.RecordError(ctx, fmt.Errorf("panic: %v", r))
		}
	}()
}

func warnIsNotDowngraded(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			slog.WarnContext(ctx, "recovered", slog.Any("panic", r))
		}
	}()
}

// Only the function that recovers is held to it.
func callerOfARecover(ctx context.Context, err error) {
	defer func() { _ = recover() }()
	telemetry.RecordError(ctx, err)
	slog.ErrorContext(ctx, "failed", slogx.Error(err))
}

func recoverPanic(ctx context.Context) {
	if r := recover(); r != nil {
		telemetry.RecordError(ctx, fmt.Errorf("panic: %v", r))
	}
}

func hook(ctx context.Context, _ connect.Spec, _ http.Header, p any) error {
	err := fmt.Errorf("panic: %v", p)
	telemetry.RecordError(ctx, err)
	return err
}

func hookDetachedTooLate(ctx context.Context, _ connect.Spec, _ http.Header, p any) error {
	err := fmt.Errorf("panic: %v", p)
	slog.ErrorContext(ctx, "panic", slogx.Error(err))
	ctx = context.WithoutCancel(ctx)
	telemetry.RecordError(ctx, err)
	return err
}

func options() []connect.HandlerOption {
	return []connect.HandlerOption{
		connect.WithRecover(hook),
		connect.WithRecover(hookDetachedTooLate),
		connect.WithRecover(func(ctx context.Context, _ connect.Spec, _ http.Header, p any) error {
			err := fmt.Errorf("panic: %v", p)
			telemetry.RecordError(ctx, err)
			return err
		}),
	}
}

func exempted(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			telemetry.RecordError(ctx, fmt.Errorf("panic: %v", r)) // puglint:exempt
		}
	}()
}
`

func TestPanicCtx(t *testing.T) {
	got := analyzeFixture(t, lint.PanicCtx, "internal/lint/fixtures", fixturePanicCtx)
	want := []string{
		"36: attached reports a panic under a context that can be canceled; detach it with context.WithoutCancel",
		"37: attached reports a panic under a context that can be canceled; detach it with context.WithoutCancel",
		"59: recoverPanic reports a panic under a context that can be canceled; detach it with context.WithoutCancel",
		// connect.WithRecover's hooks handle a panic without calling recover, and a
		// detach covers only what follows it.
		"65: hook reports a panic under a context that can be canceled; detach it with context.WithoutCancel",
		"71: hookDetachedTooLate reports a panic under a context that can be canceled; detach it with context.WithoutCancel",
		"83: options reports a panic under a context that can be canceled; detach it with context.WithoutCancel",
	}
	assertDiagnostics(t, got, want)
}

const fixtureGroupCtx = `package fixtures

import (
	"context"
	"log/slog"

	"golang.org/x/sync/errgroup"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

func work(context.Context) error { return nil }

func logsUnderTheParent(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return work(gctx) })
	if err := g.Wait(); err != nil {
		telemetry.RecordError(ctx, err)
		slog.ErrorContext(ctx, "group failed", slogx.Error(err))
		return err
	}
	return work(ctx)
}

func logsUnderTheGroup(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return work(gctx) })
	if err := g.Wait(); err != nil {
		telemetry.RecordError(gctx, err)
		slog.ErrorContext(gctx, "group failed", slogx.Error(err))
		return err
	}
	return work(gctx)
}

// Shadowing the parent is the common spelling, so ctx after Wait is the group's.
func shadowsTheParent(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return work(ctx) })
	_ = g.Wait()
	return work(ctx)
}

func returnsWait(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return work(ctx) })
	return g.Wait()
}

// Another group's Wait does not cancel this group's context.
func waitsOnAnotherGroup(ctx context.Context) error {
	first, firstCtx := errgroup.WithContext(ctx)
	second, secondCtx := errgroup.WithContext(ctx)
	second.Go(func() error { return work(secondCtx) })
	_ = second.Wait()
	first.Go(func() error { return work(firstCtx) })
	return first.Wait()
}

func exempted(ctx context.Context) error {
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return work(gctx) })
	_ = g.Wait()
	return work(gctx) // puglint:exempt
}
`

func TestGroupCtx(t *testing.T) {
	got := analyzeFixture(t, lint.GroupCtx, "internal/lint/fixtures", fixtureGroupCtx)
	want := []string{
		"30: gctx is canceled once g.Wait returns; use the parent context",
		"31: gctx is canceled once g.Wait returns; use the parent context",
		"34: gctx is canceled once g.Wait returns; use the parent context",
		"42: ctx is canceled once g.Wait returns; use the parent context",
	}
	assertDiagnostics(t, got, want)
}

// Driven by lint.Analyzers() rather than a hand-written list, so an analyzer
// added to the registry is enforced without touching this test.
func TestAnalyzersAcrossRepo(t *testing.T) {
	found := analyzeAll(t, lint.Analyzers(), nil, "./...")
	for _, a := range lint.Analyzers() {
		t.Run(a.Name, func(t *testing.T) {
			if v := found[a.Name]; len(v) > 0 {
				t.Errorf("%d violation(s):\n%s", len(v), strings.Join(v, "\n"))
			}
		})
	}
}

func analyzeFixture(t *testing.T, a *analysis.Analyzer, dir, src string) []string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join(moduleRoot, dir, "zz_lint_fixture.go"))
	if err != nil {
		t.Fatal(err)
	}
	pattern := "github.com/pug-sh/pug/" + dir
	all := analyze(t, a, map[string][]byte{abs: []byte(src)}, pattern)
	var out []string
	for _, d := range all {
		if after, ok := strings.CutPrefix(d, filepath.ToSlash(filepath.Join(dir, "zz_lint_fixture.go"))+":"); ok {
			out = append(out, after)
		}
	}
	return out
}

func analyze(t *testing.T, a *analysis.Analyzer, overlay map[string][]byte, patterns ...string) []string {
	t.Helper()
	return analyzeAll(t, []*analysis.Analyzer{a}, overlay, patterns...)[a.Name]
}

// analyzeAll loads the package set once and runs every analyzer over it; a
// second packages.Load of ./... costs more than all the analyzers together.
func analyzeAll(t *testing.T, analyzers []*analysis.Analyzer, overlay map[string][]byte, patterns ...string) map[string][]string {
	t.Helper()
	cfg := &packages.Config{
		Dir:     moduleRoot,
		Overlay: overlay,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo |
			packages.NeedImports | packages.NeedDeps,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		t.Fatalf("load %v: %v", patterns, err)
	}
	out := make(map[string][]string, len(analyzers))
	visited := 0
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if !strings.HasPrefix(pkg.PkgPath, "github.com/pug-sh/pug/") {
			return
		}
		// A package that fails to load is analyzed as if it were clean, which
		// for a zero-baseline analyzer is indistinguishable from a pass.
		for _, e := range pkg.Errors {
			t.Fatalf("package %s failed to load, so the analyzers did not see it: %v", pkg.PkgPath, e)
		}
		if len(pkg.Syntax) == 0 {
			return
		}
		visited++
		for _, a := range analyzers {
			pass := &analysis.Pass{
				Analyzer:  a,
				Fset:      pkg.Fset,
				Files:     pkg.Syntax,
				Pkg:       pkg.Types,
				TypesInfo: pkg.TypesInfo,
				ResultOf:  map[*analysis.Analyzer]any{},
				Report: func(d analysis.Diagnostic) {
					pos := pkg.Fset.Position(d.Pos)
					out[a.Name] = append(out[a.Name], fmt.Sprintf("%s:%d: %s", repoPath(pos.Filename), pos.Line, d.Message))
				},
			}
			if _, err := a.Run(pass); err != nil {
				t.Fatalf("%s on %s: %v", a.Name, pkg.PkgPath, err)
			}
		}
	})
	for name := range out {
		slices.Sort(out[name])
	}
	if slices.Contains(patterns, "./...") && visited < minPugPackages {
		t.Fatalf("only %d pug packages analyzed (expected at least %d); the analyzers went quiet, they did not pass",
			visited, minPugPackages)
	}
	return out
}

// minPugPackages is a floor, not a count: it only has to be high enough that a
// package set that failed to load cannot masquerade as a clean tree.
const minPugPackages = 100

func repoPath(filename string) string {
	root, err := filepath.Abs(moduleRoot)
	if err != nil {
		return filename
	}
	rel, err := filepath.Rel(root, filename)
	if err != nil {
		return filename
	}
	return filepath.ToSlash(rel)
}

func assertDiagnostics(t *testing.T, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	t.Errorf("diagnostics mismatch\n got: %s\nwant: %s",
		strings.Join(got, "\n      "), strings.Join(want, "\n      "))
}
