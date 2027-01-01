// Package sdkfiles serves the browser SDK's files on the API's own address, so that a proxy on a customer's site finds there
// all that the SDK needs (docs/architecture/own-domain.md). The files themselves are the CDN's.
package sdkfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// maxFiles is about 5 MB of memory.
	maxFiles     = 32
	maxFileBytes = 1 << 20
	// maxFetches is the most at once, since anybody can ask for versions that don't exist.
	maxFetches = 4
)

// filePath is a file of one version. main.js is the SDK under a name that no block list has.
var filePath = regexp.MustCompile(`^/(v[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4})/(main\.js|pug\.min\.js|pug-replay\.min\.js)$`)

var (
	errMissing = errors.New("the CDN has no such file")
	errBusy    = errors.New("too many files are being fetched")
)

type file struct {
	body []byte
	etag string
	used uint64 // when it was last asked for, by Files.turn
}

// Files are the CDN's files, each fetched when it is first asked for. A version's files never change.
type Files struct {
	cdn      string // https, without a slash at the end
	client   *http.Client
	fetching singleflight.Group
	fetches  chan struct{}

	mu    sync.Mutex
	files map[string]*file // by the CDN's path
	turn  uint64
}

func New(cdn string, client *http.Client) *Files {
	secure := *client
	secure.CheckRedirect = stayOnHTTPS
	return &Files{cdn: cdn, client: &secure, fetches: make(chan struct{}, maxFetches), files: map[string]*file{}}
}

// stayOnHTTPS refuses a redirect to plain http, where anybody on the way could change the script that customers' sites run.
func stayOnHTTPS(to *http.Request, before []*http.Request) error {
	switch {
	case to.URL.Scheme != "https":
		return errors.New("the CDN redirects away from https")
	case len(before) >= 10: // as net/http has it without a rule of ours
		return errors.New("the CDN redirects in circles")
	}
	return nil
}

// Wrap answers for the files, and leaves every other request to next.
func (f *Files) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := filePath.FindStringSubmatch(r.URL.Path)
		if m == nil || r.Method != http.MethodGet && r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		version, name := m[1], m[2]
		if name == "main.js" {
			name = "pug.min.js"
		}
		found, err := f.get(r.Context(), "/"+version+"/"+name)
		if err != nil {
			refuse(w, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/javascript; charset=utf-8")
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
		// A script tag with a checksum (integrity) runs only if every site may read the file.
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("ETag", found.etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(found.body))
	})
}

func refuse(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case errors.Is(err, errMissing):
		http.Error(w, "no such file", http.StatusNotFound)
	case errors.Is(err, errBusy):
		w.Header().Set("Retry-After", "1")
		http.Error(w, "try again in a second", http.StatusServiceUnavailable)
	default:
		http.Error(w, "the file can't be fetched right now", http.StatusBadGateway)
	}
}

func (f *Files) get(ctx context.Context, path string) (*file, error) {
	// It goes on when whoever asked first is gone, since others may wait for it.
	ctx = context.WithoutCancel(ctx)
	found, err, _ := f.fetching.Do(path, func() (any, error) {
		if found := f.known(path); found != nil {
			return found, nil
		}
		select {
		case f.fetches <- struct{}{}:
			defer func() { <-f.fetches }()
		default:
			return nil, errBusy
		}
		body, err := f.fetch(ctx, path)
		if err != nil {
			if !errors.Is(err, errMissing) {
				slog.ErrorContext(ctx, "fetch a file of the SDK failed", slog.String("path", path), slogx.Error(err))
				telemetry.RecordError(ctx, err)
			}
			return nil, err
		}
		return f.keep(path, body), nil
	})
	if err != nil {
		return nil, err
	}
	return found.(*file), nil
}

func (f *Files) fetch(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.cdn+path, nil) //nolint:gosec // The operator names the CDN, and filePath lets through a version and three names.
	if err != nil {
		return nil, err
	}
	resp, err := f.client.Do(req) //nolint:gosec // As above.
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, errMissing
	default:
		return nil, fmt.Errorf("the CDN answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the CDN's answer: %w", err)
	}
	if len(body) > maxFileBytes {
		return nil, fmt.Errorf("the CDN's file is over %d bytes", maxFileBytes)
	}
	return body, nil
}

// known returns the file at path if it is in memory, and nil otherwise.
func (f *Files) known(path string) *file {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := f.files[path]
	if found != nil {
		f.turn++
		found.used = f.turn
	}
	return found
}

// keep puts a file into memory, in place of the one that nobody has asked for the longest if there is no room.
func (f *Files) keep(path string, body []byte) *file {
	sum := sha256.Sum256(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.files) >= maxFiles {
		oldest := ""
		for path, kept := range f.files {
			if oldest == "" || kept.used < f.files[oldest].used {
				oldest = path
			}
		}
		delete(f.files, oldest)
	}
	f.turn++
	kept := &file{body: body, etag: `"` + hex.EncodeToString(sum[:16]) + `"`, used: f.turn}
	f.files[path] = kept
	return kept
}
