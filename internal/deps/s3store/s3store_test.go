package s3store_test

import (
	"context"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"
	"github.com/stretchr/testify/require"

	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestSetupS3GivesFreshBucketAndServerEnv(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	a, b := testutil.SetupS3(t), testutil.SetupS3(t)
	require.NotEqual(t, a.Config.Bucket, b.Config.Bucket)

	env := a.Env()
	require.Equal(t, a.Config.Bucket, env["PUG_RECORDINGS_S3_BUCKET"])
	require.Equal(t, "true", env["PUG_RECORDINGS_S3_PATH_STYLE"])
	for k, v := range env {
		t.Setenv(k, v)
	}
	var cfg s3store.Config
	require.NoError(t, envconfig.Process(context.Background(), &cfg))
	require.Equal(t, a.Config, cfg) // the server would read exactly this
}

func TestStoreRoundTripListAndDeletePrefix(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	s := testutil.SetupS3(t).Store
	ctx := context.Background()

	require.NoError(t, s.Put(ctx, "recordings/2026-12-01/p1/s1/t1/0.gz", []byte("a")))
	require.NoError(t, s.Put(ctx, "recordings/2026-12-01/p1/s1/t1/1.gz", []byte("b")))
	require.NoError(t, s.Put(ctx, "recordings/2026-12-02/p1/s2/t1/0.gz", []byte("c")))

	got, err := s.Get(ctx, "recordings/2026-12-01/p1/s1/t1/0.gz")
	require.NoError(t, err)
	require.Equal(t, []byte("a"), got)

	days, err := s.ListDays(ctx)
	require.NoError(t, err)
	require.Equal(t, []time.Time{
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	}, days)

	n, err := s.DeletePrefix(ctx, "recordings/2026-12-01/")
	require.NoError(t, err)
	require.Equal(t, 2, n)

	_, err = s.Get(ctx, "recordings/2026-12-01/p1/s1/t1/0.gz")
	require.ErrorIs(t, err, s3store.ErrNotFound)
	_, err = s.Get(ctx, "recordings/2026-12-02/p1/s2/t1/0.gz")
	require.NoError(t, err) // the other day is untouched
}

func TestNewRefusesPartialConfig(t *testing.T) {
	_, err := s3store.New(context.Background(), s3store.Config{Endpoint: "http://localhost:1"})
	require.Error(t, err)

	s, err := s3store.New(context.Background(), s3store.Config{})
	require.NoError(t, err)
	require.Nil(t, s)
}
