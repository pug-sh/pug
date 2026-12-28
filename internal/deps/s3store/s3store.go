// Package s3store is session replay's file storage: an S3-compatible bucket (R2 on
// Pug Cloud; any S3-compatible store self-hosted) holding each session's recording,
// in one object per batch that saved some of it. It is optional: a server without
// its variables doesn't serve session replay.
package s3store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ErrNotFound is returned by Get for a key the bucket doesn't hold.
var ErrNotFound = errors.New("s3store: object not found")

// rootPrefix is where every recording object lives. ListDays reads the day folders
// directly under it.
const rootPrefix = "recordings/"

// deleteBatch is the most keys one DeleteObjects call takes.
const deleteBatch = 1000

// Config is read from the environment. Every field but Region and PathStyle must
// be set for storage to be on; none set means off.
type Config struct {
	Endpoint        string `env:"PUG_RECORDINGS_S3_ENDPOINT"`
	Region          string `env:"PUG_RECORDINGS_S3_REGION,default=auto"`
	Bucket          string `env:"PUG_RECORDINGS_S3_BUCKET"`
	AccessKeyID     string `env:"PUG_RECORDINGS_S3_ACCESS_KEY_ID"`
	SecretAccessKey string `env:"PUG_RECORDINGS_S3_SECRET_ACCESS_KEY"`
	PathStyle       bool   `env:"PUG_RECORDINGS_S3_PATH_STYLE,default=false"`
}

// Store reads and writes recording objects in one bucket.
type Store struct {
	client *s3.Client
	bucket string
}

// New returns a Store for cfg, or nil when none of its required variables is set.
// Some set and others not is a configuration error.
func New(ctx context.Context, cfg Config) (*Store, error) {
	required := map[string]string{
		"PUG_RECORDINGS_S3_ENDPOINT":          cfg.Endpoint,
		"PUG_RECORDINGS_S3_BUCKET":            cfg.Bucket,
		"PUG_RECORDINGS_S3_ACCESS_KEY_ID":     cfg.AccessKeyID,
		"PUG_RECORDINGS_S3_SECRET_ACCESS_KEY": cfg.SecretAccessKey,
	}
	var missing []string
	for name, value := range required {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == len(required) {
		return nil, nil
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("s3store: session replay storage is partly configured; also set %s", strings.Join(missing, ", "))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	client := s3.New(s3.Options{
		Region:       cfg.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: cfg.PathStyle,
		// S3-compatible stores differ in which checksums they accept; send and
		// check one only where an operation requires it.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &Store{client: client, bucket: cfg.Bucket}, nil
}

// Put writes body at key, replacing whatever is there.
func (s *Store) Put(ctx context.Context, key string, body io.ReadSeeker) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(key),
		Body:        body,
		ContentType: aws.String("application/gzip"),
	})
	if err != nil {
		return fmt.Errorf("s3store: put %s: %w", key, err)
	}
	return nil
}

// Get reads length bytes from offset of the object at key. A missing key is ErrNotFound.
func (s *Store) Get(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)),
	})
	if err != nil {
		if _, ok := errors.AsType[*types.NoSuchKey](err); ok {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("s3store: get %s: %w", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	data := make([]byte, length)
	if _, err := io.ReadFull(out.Body, data); err != nil {
		return nil, fmt.Errorf("s3store: read %s: %w", key, err)
	}
	return data, nil
}

// ListDays returns the days that have a folder under recordings/, oldest first, as
// UTC midnights. A folder whose name isn't a date is skipped.
func (s *Store) ListDays(ctx context.Context) ([]time.Time, error) {
	names, err := s.folders(ctx, rootPrefix)
	if err != nil {
		return nil, err
	}
	var days []time.Time
	for _, name := range names {
		if day, err := time.Parse(time.DateOnly, name); err == nil {
			days = append(days, day)
		}
	}
	slices.SortFunc(days, time.Time.Compare)
	return days, nil
}

// ListProjects returns the projects that have a folder under day's. A folder whose
// name isn't a project id is skipped.
func (s *Store) ListProjects(ctx context.Context, day time.Time) ([]string, error) {
	folder, err := DayPrefix(day)
	if err != nil {
		return nil, err
	}
	names, err := s.folders(ctx, folder.path)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(names, func(name string) bool { return !projectID.MatchString(name) }), nil
}

// folders returns the names of the folders directly under prefix, which ends in a slash.
func (s *Store) folders(ctx context.Context, prefix string) ([]string, error) {
	var names []string
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket:    aws.String(s.bucket),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("s3store: list the folders of %s: %w", prefix, err)
		}
		for _, p := range page.CommonPrefixes {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(aws.ToString(p.Prefix), prefix), "/"))
		}
	}
	return names, nil
}

// DeletePrefix deletes every object under p and returns how many it deleted. The
// zero Prefix is refused, so a bug can't empty the bucket.
func (s *Store) DeletePrefix(ctx context.Context, p Prefix) (int, error) {
	prefix := p.path
	if prefix == "" {
		return 0, errors.New("s3store: refusing to delete under the zero prefix")
	}
	deleted := 0
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket:  aws.String(s.bucket),
		Prefix:  aws.String(prefix),
		MaxKeys: aws.Int32(deleteBatch),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return deleted, fmt.Errorf("s3store: list %s: %w", prefix, err)
		}
		if len(page.Contents) == 0 {
			continue
		}
		ids := make([]types.ObjectIdentifier, 0, len(page.Contents))
		for _, obj := range page.Contents {
			ids = append(ids, types.ObjectIdentifier{Key: obj.Key})
		}
		out, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(s.bucket),
			Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return deleted, fmt.Errorf("s3store: delete under %s: %w", prefix, err)
		}
		if len(out.Errors) > 0 {
			first := out.Errors[0]
			return deleted + len(ids) - len(out.Errors), fmt.Errorf("s3store: delete under %s: %d objects failed, first %s: %s",
				prefix, len(out.Errors), aws.ToString(first.Key), aws.ToString(first.Message))
		}
		deleted += len(ids)
	}
	return deleted, nil
}
