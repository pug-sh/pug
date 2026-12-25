package testutil

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/rs/xid"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/pug-sh/pug/internal/deps/s3store"
)

// testS3Image pins the S3-compatible server standing in for session replay's
// file storage (R2 in production). It is versitygw, an Apache-2.0 S3 gateway over
// a plain directory: MinIO's community images are no longer published on Docker
// Hub or Quay.
const testS3Image = "versity/versitygw@sha256:6c597c8e9f7aa4ea25ebc1c414349949d1b385a08eac84705e1ec2a876bb8158" // v1.12.0

const (
	testS3AccessKey = "pugtest"
	testS3SecretKey = "pugtestsecret"
	testS3Region    = "us-east-1"
)

// TestS3 is one test's private bucket. Config holds exactly what the server reads
// from its PUG_RECORDINGS_S3_* variables for that bucket.
type TestS3 struct {
	Store  *s3store.Store
	Config s3store.Config
}

// Env returns Config keyed by the environment variable names the server reads, so
// a test can start a stack with session replay storage configured.
func (s *TestS3) Env() map[string]string {
	return map[string]string{
		"PUG_RECORDINGS_S3_ENDPOINT":          s.Config.Endpoint,
		"PUG_RECORDINGS_S3_REGION":            s.Config.Region,
		"PUG_RECORDINGS_S3_BUCKET":            s.Config.Bucket,
		"PUG_RECORDINGS_S3_ACCESS_KEY_ID":     s.Config.AccessKeyID,
		"PUG_RECORDINGS_S3_SECRET_ACCESS_KEY": s.Config.SecretAccessKey,
		"PUG_RECORDINGS_S3_PATH_STYLE":        strconv.FormatBool(s.Config.PathStyle),
	}
}

// PutRecording stores a file of a session that started at at, and returns its key.
func (s *TestS3) PutRecording(t *testing.T, projectID, sessionID string, at time.Time) string {
	t.Helper()
	folder, err := s3store.SessionPrefix(at, projectID, sessionID)
	if err != nil {
		t.Fatalf("testutil: name a session's folder: %v", err)
	}
	key := folder.String() + xid.New().String() + ".gz"
	if err := s.Store.Put(t.Context(), key, strings.NewReader("chunk")); err != nil {
		t.Fatalf("testutil: put %s: %v", key, err)
	}
	return key
}

// Has says whether the bucket holds key.
func (s *TestS3) Has(t *testing.T, key string) bool {
	t.Helper()
	_, err := s.Store.Get(t.Context(), key, 0, 1)
	if err != nil && !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("testutil: get %s: %v", key, err)
	}
	return err == nil
}

// sharedS3 is the single container backing every test in the package.
type sharedS3 struct {
	endpoint string
}

var s3Container = &lazyContainer[sharedS3]{kind: "s3", start: startS3}

// SetupS3 starts (or reuses) the package's S3-compatible container and returns a
// store onto a fresh bucket private to this test. Buckets are left in place: the
// container is reaped with the package's others.
func SetupS3(t *testing.T) *TestS3 {
	t.Helper()
	ctx := t.Context()

	cfg := s3store.Config{
		Endpoint:        s3Container.get(t).endpoint,
		Region:          testS3Region,
		Bucket:          "test-" + xid.New().String(),
		AccessKeyID:     testS3AccessKey,
		SecretAccessKey: testS3SecretKey,
		PathStyle:       true,
	}

	admin := s3.New(s3.Options{
		Region:       cfg.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: true,
	})
	if _, err := admin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		t.Fatalf("testutil: create bucket %s: %v", cfg.Bucket, err)
	}

	store, err := s3store.New(ctx, cfg)
	if err != nil {
		t.Fatalf("testutil: s3 store: %v", err)
	}
	return &TestS3{Store: store, Config: cfg}
}

func startS3() (_ *sharedS3, err error) {
	// Background, not the triggering test's t.Context: this container is shared by
	// the whole package and outlives whichever test started it.
	ctx := context.Background()

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		Image:        testS3Image,
		ExposedPorts: []string{"7070/tcp"},
		Env: map[string]string{
			"ROOT_ACCESS_KEY": testS3AccessKey,
			"ROOT_SECRET_KEY": testS3SecretKey,
		},
		// The gateway stores objects as files under /tmp, which needs no volume.
		Cmd:        []string{"--port", ":7070", "posix", "/tmp"},
		WaitingFor: wait.ForListeningPort("7070/tcp"),
		Started:    true,
	})
	// A start that times out hands back the created container too, so every failure
	// path below terminates it. TerminateContainer tolerates a nil container.
	defer func() {
		if err != nil {
			err = errors.Join(err, testcontainers.TerminateContainer(ctr))
		}
	}()
	if err != nil {
		return nil, fmt.Errorf("start container: %w", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		return nil, fmt.Errorf("container host: %w", err)
	}
	port, err := ctr.MappedPort(ctx, "7070")
	if err != nil {
		return nil, fmt.Errorf("container port: %w", err)
	}

	teardowns.add(func() error {
		if err := release(ctr); err != nil {
			return fmt.Errorf("terminate s3 container: %w", err)
		}
		return nil
	})

	return &sharedS3{endpoint: fmt.Sprintf("http://%s:%s", host, port.Port())}, nil
}
