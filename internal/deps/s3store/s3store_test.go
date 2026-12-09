package s3store_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestSetupS3GivesFreshBucketAndServerEnv(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	a, b := testutil.SetupS3(t), testutil.SetupS3(t)
	if got, unwanted := b.Config.Bucket, a.Config.Bucket; reflect.DeepEqual(got, unwanted) {
		t.Fatalf("got %v, want anything else", got)
	}

	env := a.Env()
	if got, want := env["PUG_RECORDINGS_S3_BUCKET"], a.Config.Bucket; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got, want := env["PUG_RECORDINGS_S3_PATH_STYLE"], "true"; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	var cfg s3store.Config
	if err := envconfig.Process(context.Background(), &cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// the server would read exactly this
	if got, want := cfg, a.Config; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestStoreRoundTripListAndDeletePrefix(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	s := testutil.SetupS3(t).Store
	ctx := context.Background()

	if err := s.Put(ctx, "recordings/2026-12-01/p1/s1/t1/0.gz", []byte("a")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := s.Put(ctx, "recordings/2026-12-01/p1/s1/t1/1.gz", []byte("b")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := s.Put(ctx, "recordings/2026-12-02/p1/s2/t1/0.gz", []byte("c")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := s.Get(ctx, "recordings/2026-12-01/p1/s1/t1/0.gz")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := got, []byte("a"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	days, err := s.ListDays(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := days, []time.Time{
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	dec1, err := s3store.DayPrefix(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	n, err := s.DeletePrefix(ctx, dec1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := n, 2; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	_, err = s.Get(ctx, "recordings/2026-12-01/p1/s1/t1/0.gz")
	if !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("error = %v, want %v", err, s3store.ErrNotFound)
	}
	_, err = s.Get(ctx, "recordings/2026-12-02/p1/s2/t1/0.gz")
	// the other day is untouched
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewRefusesPartialConfig(t *testing.T) {
	_, err := s3store.New(context.Background(), s3store.Config{Endpoint: "http://localhost:1"})
	if err == nil {
		t.Fatalf("expected an error, got nil")
	}

	s, err := s3store.New(context.Background(), s3store.Config{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s != nil {
		t.Fatalf("store = %v, want nil", s)
	}
}
