package s3store_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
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

	for key, body := range map[string]string{
		"recordings/2026-12-01/p1/s1/1.gz": "abcdef",
		"recordings/2026-12-01/p1/s1/2.gz": "b",
		"recordings/2026-12-02/p1/s2/1.gz": "c",
	} {
		if err := s.Put(ctx, key, strings.NewReader(body)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	for _, tc := range []struct {
		offset, length int64
		want           string
	}{{0, 6, "abcdef"}, {0, 2, "ab"}, {2, 3, "cde"}, {5, 1, "f"}} {
		got, err := s.Get(ctx, "recordings/2026-12-01/p1/s1/1.gz", tc.offset, tc.length)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != tc.want {
			t.Fatalf("%d bytes from %d = %q, want %q", tc.length, tc.offset, got, tc.want)
		}
	}
	// A file shorter than its rows say is an error, not a chunk cut short.
	if got, err := s.Get(ctx, "recordings/2026-12-01/p1/s1/1.gz", 4, 3); err == nil {
		t.Fatalf("3 bytes from 4 of a 6-byte file = %q, want an error", got)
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

	_, err = s.Get(ctx, "recordings/2026-12-01/p1/s1/1.gz", 0, 1)
	if !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("error = %v, want %v", err, s3store.ErrNotFound)
	}
	_, err = s.Get(ctx, "recordings/2026-12-02/p1/s2/1.gz", 0, 1)
	// the other day is untouched
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestListProjects(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a container")
	}
	s := testutil.SetupS3(t).Store
	ctx := t.Context()
	for _, key := range []string{
		"recordings/2026-12-01/p1/s1/1.gz",
		"recordings/2026-12-01/p1/s2/1.gz",
		"recordings/2026-12-01/p10/s1/1.gz",
		"recordings/2026-12-01/not a project/1.gz",
		"recordings/2026-12-02/p2/s1/1.gz",
	} {
		if err := s.Put(ctx, key, strings.NewReader("a")); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}
	for d, want := range map[int][]string{1: {"p1", "p10"}, 2: {"p2"}, 3: nil} {
		got, err := s.ListProjects(ctx, time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC))
		if err != nil {
			t.Fatalf("day %d: %v", d, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("day %d: projects = %v, want %v", d, got, want)
		}
	}
	if got, err := s.ListProjects(ctx, time.Time{}); err == nil {
		t.Errorf("no day: projects = %v, want an error", got)
	}
}

// A bulk delete answers 200 and lists the keys it failed on. Taken for a success, a
// recording would outlive its erasure.
func TestDeletePrefixFailsOnAKeyThatStayed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := `<DeleteResult><Error><Key>b</Key><Code>InternalError</Code><Message>try again</Message></Error></DeleteResult>`
		if r.Method == http.MethodGet {
			answer = `<ListBucketResult><Contents><Key>a</Key></Contents><Contents><Key>b</Key></Contents></ListBucketResult>`
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	s, err := s3store.New(t.Context(), s3store.Config{
		Endpoint: srv.URL, Region: "auto", Bucket: "b", AccessKeyID: "k", SecretAccessKey: "s", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	day, err := s3store.DayPrefix(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n, err := s.DeletePrefix(t.Context(), day); n != 1 || err == nil || !strings.Contains(err.Error(), "try again") {
		t.Fatalf("DeletePrefix = %d, %v; want 1 deleted and the failed key's error", n, err)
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
