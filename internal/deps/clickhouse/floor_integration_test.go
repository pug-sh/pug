package clickhouse_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	chdep "github.com/pug-sh/pug/internal/deps/clickhouse"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// TestIntegrationConnectionRefusesBelowTheFloor runs the refusal every process
// meets when it opens ClickHouse, against the test server, with its release
// line's floor raised above it: the connection fails, naming the server's
// version and the floor.
func TestIntegrationConnectionRefusesBelowTheFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ch := testutil.SetupClickHouse(t)
	ctx := context.Background()
	var version string
	if err := ch.Conn.QueryRow(ctx, "SELECT version()").Scan(&version); err != nil {
		t.Fatalf("read the version: %v", err)
	}
	fields := strings.SplitN(version, ".", 3)
	if len(fields) < 3 {
		t.Fatalf("version %q has fewer than three fields", version)
	}
	major, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatalf("version %q: %v", version, err)
	}
	minor, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("version %q: %v", version, err)
	}
	chdep.SetFloorForTest(t, [2]int{major, minor}, [4]int{major, minor, 999, 0})
	floor := fmt.Sprintf("%d.%d.999.0", major, minor)

	for name, open := range map[string]func(context.Context, *chdep.Config) (*chdep.Conn, error){
		"NewReaderPool": chdep.NewReaderPool,
		"NewWriterPool": chdep.NewWriterPool,
	} {
		conn, err := open(ctx, &chdep.Config{URL: ch.URL})
		if err == nil {
			_ = conn.Close()
			t.Errorf("%s on %s with the floor at %s succeeded, want a refusal", name, version, floor)
			continue
		}
		for _, want := range []string{version, floor} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s failed with %q, which does not name %s", name, err, want)
			}
		}
	}
}
