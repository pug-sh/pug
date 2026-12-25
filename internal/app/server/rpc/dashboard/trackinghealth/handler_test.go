package trackinghealth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coretrackinghealth "github.com/pug-sh/pug/internal/core/trackinghealth"
	chdb "github.com/pug-sh/pug/internal/deps/clickhouse"
	healthv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/trackinghealth/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// fakeClickHouse answers every read with no events, or with err, and keeps what
// each was asked with.
type fakeClickHouse struct {
	chdriver.Conn
	err  error
	args [][]any
}

func (f *fakeClickHouse) Query(_ context.Context, _ string, args ...any) (chdriver.Rows, error) {
	f.args = append(f.args, args)
	return noRows{}, f.err
}

func (f *fakeClickHouse) QueryRow(_ context.Context, _ string, args ...any) chdriver.Row {
	f.args = append(f.args, args)
	return row{err: f.err}
}

type noRows struct{ chdriver.Rows }

func (noRows) Next() bool   { return false }
func (noRows) Err() error   { return nil }
func (noRows) Close() error { return nil }

type row struct {
	chdriver.Row
	err error
}

func (r row) Scan(...any) error { return r.err }

func get(ctx context.Context, ch *fakeClickHouse) (*healthv1.GetTrackingHealthResponse, error) {
	server := NewServer(coretrackinghealth.NewService(&chdb.Conn{Conn: ch}, nil))
	resp, err := server.GetTrackingHealth(ctx, connect.NewRequest(&healthv1.GetTrackingHealthRequest{}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func TestGetTrackingHealthNeedsAProject(t *testing.T) {
	ch := &fakeClickHouse{}
	_, err := get(t.Context(), ch)
	if appErr, ok := errors.AsType[*apperr.Error](err); !ok || appErr.Code() != connect.CodeUnauthenticated {
		t.Errorf("err = %v, want Unauthenticated", err)
	}
	if len(ch.args) != 0 {
		t.Errorf("sent %d reads, want none", len(ch.args))
	}
}

func TestGetTrackingHealthChecksTheCallersProject(t *testing.T) {
	created := time.Date(2025, 6, 1, 9, 30, 0, 0, time.UTC)
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{
		ID:                "p_shop",
		CreateTime:        pgtype.Timestamptz{Time: created, Valid: true},
		ReportingTimezone: "Asia/Kolkata",
	}})
	ch := &fakeClickHouse{}
	before := time.Now()
	resp, err := get(ctx, ch)
	if err != nil {
		t.Fatalf("GetTrackingHealth: %v", err)
	}
	if end := resp.GetEndTime().AsTime(); end.Before(before.Truncate(time.Millisecond)) || end.After(time.Now()) {
		t.Errorf("window ends at %v, want now", end)
	}
	if len(resp.GetChecks()) != 5 {
		t.Fatalf("%d checks, want 5", len(resp.GetChecks()))
	}
	if got := resp.GetChecks()[3].GetBeforeProject().GetProjectCreateTime().AsTime(); !got.Equal(created) {
		t.Errorf("project create time = %v, want %v", got, created)
	}
	for i, args := range ch.args {
		if s := fmt.Sprint(args...); !strings.Contains(s, "p_shop") {
			t.Errorf("read %d = %v, want the caller's project", i, s)
		}
	}
	if s := fmt.Sprint(ch.args); !strings.Contains(s, "Asia/Kolkata") {
		t.Errorf("reads = %v, want days in the project's zone", s)
	}
}

func TestGetTrackingHealthHidesWhyItFailed(t *testing.T) {
	ctx := authn.SetInfo(t.Context(), &rpc.Principal{Project: &dbread.Project{ID: "p_shop"}})
	_, err := get(ctx, &fakeClickHouse{err: errors.New("dial tcp 10.1.2.3:9000: connection refused")})
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Errorf("err = %v, want Internal", err)
	}
	if err != nil && strings.Contains(err.Error(), "10.1.2.3") {
		t.Errorf("err = %v, want no word of the database", err)
	}
}
