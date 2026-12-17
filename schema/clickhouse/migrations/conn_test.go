package migrations

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

// servers is a pool's dialer whose every connection reaches a server of its
// own, as a proxy in front of several servers can send each connection to a
// different one. Each server keeps the statements it ran.
type servers struct {
	mu    sync.Mutex
	conns []*server
}

func (s *servers) Connect(context.Context) (sqldriver.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &server{}
	s.conns = append(s.conns, c)
	return c, nil
}

func (s *servers) Driver() sqldriver.Driver { return s }

func (*servers) Open(string) (sqldriver.Conn, error) {
	return nil, errors.New("connect through the connector")
}

// server answers every query with one row holding a version, and takes every
// other statement.
type server struct {
	ran []string
}

func (c *server) QueryContext(_ context.Context, query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
	c.ran = append(c.ran, query)
	return &versionRow{}, nil
}

func (c *server) ExecContext(_ context.Context, query string, _ []sqldriver.NamedValue) (sqldriver.Result, error) {
	c.ran = append(c.ran, query)
	return sqldriver.RowsAffected(0), nil
}

func (*server) Prepare(string) (sqldriver.Stmt, error) {
	return nil, errors.New("statements run without Prepare")
}

func (*server) Begin() (sqldriver.Tx, error) {
	return nil, errors.New("no transactions")
}

func (*server) Close() error { return nil }

// versionRow is a result of one row, a version.
type versionRow struct {
	read bool
}

func (*versionRow) Columns() []string { return []string{"version()"} }

func (*versionRow) Close() error { return nil }

func (r *versionRow) Next(dest []sqldriver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	dest[0] = "26.8.1.1"
	return nil
}

// TestEventsMapBucketsAltersTheServerItChecked runs 023's up through a pool
// whose every connection reaches a different server. The version read and the
// ALTER reach the same one, so a check that passed on one server never lets
// the ALTER change another.
func TestEventsMapBucketsAltersTheServerItChecked(t *testing.T) {
	SetCheckVersionForTest(t, func(context.Context, string) error { return nil })
	s := &servers{}
	db := sql.OpenDB(s)
	t.Cleanup(func() { _ = db.Close() })
	// Keeping no idle connection, the pool dials again for each call that
	// doesn't hold one.
	db.SetMaxIdleConns(0)

	if err := upEventsMapBuckets(t.Context(), db); err != nil {
		t.Fatalf("up: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.conns) != 1 {
		t.Fatalf("up reached %d servers, want 1", len(s.conns))
	}
	ran := s.conns[0].ran
	if len(ran) != 2 || ran[0] != "SELECT version()" || !strings.HasPrefix(ran[1], "ALTER TABLE events MODIFY SETTING") {
		t.Fatalf("the server ran %q, want the version read, then the ALTER", ran)
	}
}
