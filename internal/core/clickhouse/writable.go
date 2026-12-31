package clickhouse

import (
	"context"
	"errors"
	"log/slog"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/pug-sh/pug/internal/slogx"
)

const (
	codeReadonly        = 164
	codeTableIsReadOnly = 242
	codeNotEnoughSpace  = 243
	codeThrowIf         = 395
)

// writableQuery returns, for a code that says ClickHouse takes no writes, a query that fails for
// as long as it would refuse the next one. It must fail, not answer: the driver keeps a connection
// that got an answer, and with it the settings it was opened with.
func writableQuery(code int32) *Query {
	inDatabase := RawCond("database = currentDatabase()")
	switch code {
	case codeReadonly:
		return NewQuery().
			Select("throwIf(getSetting('readonly') != 0, 'the user may only read')").
			From("system.one")
	case codeTableIsReadOnly:
		return NewQuery().
			Select("throwIf(countIf(is_readonly) > 0, 'a table is read-only')").
			From("system.replicas").
			Where(inDatabase)
	case codeNotEnoughSpace:
		// A disk that only other policies use, such as one for backups, takes none of pug's rows.
		return NewQuery().
			With("used", NewQuery().
				Select("storage_policy").
				From("system.tables").
				Where(inDatabase)).
			With("policies", NewQuery().
				Select("max(unreserved_space) AS room").
				From("system.storage_policies ARRAY JOIN disks AS disk INNER JOIN system.disks ON system.disks.name = disk").
				Where(RawCond("policy_name IN (SELECT storage_policy FROM used)")).
				GroupBy("policy_name")).
			Select("throwIf(countIf(room < 134217728) > 0, 'under 128 MiB of disk left')").
			From("policies")
	}
	return nil
}

// CheckWritable returns an error while ClickHouse takes no writes, given what one failed with:
// it doesn't answer, its disk is full, or it is read-only.
func CheckWritable(ctx context.Context, conn driver.Conn, writeErr error) error {
	var q *Query
	if ex, ok := errors.AsType[*ch.Exception](writeErr); ok {
		q = writableQuery(ex.Code)
	}
	if q == nil {
		return conn.Ping(ctx)
	}
	query, args, err := q.Build()
	if err != nil {
		return err
	}
	var zero uint8
	err = conn.QueryRow(ctx, query, args...).Scan(&zero)
	if ex, ok := errors.AsType[*ch.Exception](err); ok && ex.Code != codeThrowIf && ex.Code != codeReadonly {
		// The user may not be allowed to ask. Waiting on that would never end.
		slog.WarnContext(ctx, "failed to ask whether ClickHouse takes writes again", slogx.Error(err))
		return nil
	}
	return err
}
