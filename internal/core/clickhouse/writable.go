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

// writableQueries has, for each code ClickHouse refuses a write with when it can take none, a
// query that fails for as long as it would refuse the next one. It must fail, not answer: the
// driver keeps a connection that got an answer, and with it the settings it was opened with.
var writableQueries = map[int32]string{
	codeReadonly: `SELECT throwIf(getSetting('readonly') != 0, 'the user may only read')`,
	codeTableIsReadOnly: `SELECT throwIf(countIf(is_readonly) > 0, 'a table is read-only')
		FROM system.replicas WHERE database = currentDatabase()`,
	// A disk that only other policies use, such as one for backups, takes none of pug's rows.
	codeNotEnoughSpace: `SELECT throwIf(countIf(room < 134217728) > 0, 'under 128 MiB of disk left')
		FROM (
			SELECT max(unreserved_space) AS room
			FROM system.storage_policies ARRAY JOIN disks AS disk
			INNER JOIN system.disks ON system.disks.name = disk
			WHERE policy_name IN (SELECT storage_policy FROM system.tables WHERE database = currentDatabase())
			GROUP BY policy_name
		)`,
}

// CheckWritable returns an error while ClickHouse takes no writes, given what one failed with:
// it doesn't answer, its disk is full, or it is read-only.
func CheckWritable(ctx context.Context, conn driver.Conn, writeErr error) error {
	var query string
	if ex, ok := errors.AsType[*ch.Exception](writeErr); ok {
		query = writableQueries[ex.Code]
	}
	if query == "" {
		return conn.Ping(ctx)
	}
	var zero uint8
	err := conn.QueryRow(ctx, query).Scan(&zero)
	if ex, ok := errors.AsType[*ch.Exception](err); ok && ex.Code != codeThrowIf && ex.Code != codeReadonly {
		// The user may not be allowed to ask. Waiting on that would never end.
		slog.WarnContext(ctx, "failed to ask whether ClickHouse takes writes again", slogx.Error(err))
		return nil
	}
	return err
}
