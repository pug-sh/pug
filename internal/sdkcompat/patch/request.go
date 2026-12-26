package patch

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

// Patches is what a replay changes in the requests it sends.
type Patches struct {
	Shift   time.Duration     // whole seconds, added to every Timestamp
	Strings map[string]string // a value the captured server minted -> the one the new server minted
}

// ShiftFor is how far a capture's timestamps move: the time from when the capture stopped to
// now, in whole seconds, so every timestamp lands as long before now as it was before the
// capture stopped.
func ShiftFor(capturedAt, now time.Time) time.Duration {
	return now.Sub(capturedAt).Truncate(time.Second)
}

// Request patches req's messages for method m. A request that needs no change comes back with
// its bytes as captured, compression included; a changed body or frame is recompressed with its
// own encoding. A Connect GET carries its message in the URL; one that needs a change is refused.
func Request(req capture.Request, m protoreflect.MethodDescriptor, p Patches) (capture.Request, error) {
	switch req.Method {
	case http.MethodOptions:
		return req, nil
	case http.MethodGet:
		data, encoding, err := capture.GETMessage(req.Query)
		if err != nil {
			return req, fmt.Errorf("%s: %w", req.Path, err)
		}
		patched, err := one(data, encoding == "json", m.Input(), p)
		if err != nil {
			return req, fmt.Errorf("%s: %w", req.Path, err)
		}
		if !bytes.Equal(patched, data) {
			return req, fmt.Errorf("%s: can't patch a Connect GET request", req.Path)
		}
		return req, nil
	}

	ce := req.Header.Get("Content-Encoding")
	body, err := capture.Decompress(ce, req.Body)
	if err != nil {
		return req, fmt.Errorf("%s: %w", req.Path, err)
	}
	ct := req.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return req, fmt.Errorf("%s: content type %q: %w", req.Path, ct, err)
	}
	var patched []byte
	switch mediaType {
	case "application/proto", "application/json":
		patched, err = one(body, mediaType == "application/json", m.Input(), p)
	case "application/connect+proto", "application/connect+json":
		patched, err = frames(body, mediaType == "application/connect+json", req.Header.Get("Connect-Content-Encoding"), m.Input(), p)
	default:
		return req, fmt.Errorf("%s: unsupported content type %q", req.Path, ct)
	}
	if err != nil {
		return req, fmt.Errorf("%s: %w", req.Path, err)
	}
	if bytes.Equal(patched, body) {
		return req, nil
	}
	if req.Body, err = compress(ce, patched); err != nil {
		return req, fmt.Errorf("%s: %w", req.Path, err)
	}
	return req, nil
}

func one(b []byte, asJSON bool, md protoreflect.MessageDescriptor, p Patches) ([]byte, error) {
	if asJSON {
		return JSON(b, md, p)
	}
	return Proto(b, md, p)
}

// frames patches each message frame of a stream, recompressing a compressed one, and rewrites
// the frame lengths. A stream that needs no change comes back as it was.
func frames(body []byte, asJSON bool, encoding string, md protoreflect.MessageDescriptor, p Patches) ([]byte, error) {
	fs, err := capture.SplitEnvelopes(body)
	if err != nil {
		return nil, err
	}
	changed := false
	for i, f := range fs {
		if f.Flags&capture.FlagEndStream != 0 {
			continue
		}
		data := f.Data
		compressed := f.Flags&capture.FlagCompressed != 0
		if compressed {
			if data, err = capture.Decompress(encoding, data); err != nil {
				return nil, fmt.Errorf("frame %d: %w", i, err)
			}
		}
		patched, err := one(data, asJSON, md, p)
		if err != nil {
			return nil, fmt.Errorf("frame %d: %w", i, err)
		}
		if bytes.Equal(patched, data) {
			continue
		}
		if compressed {
			if patched, err = compress(encoding, patched); err != nil {
				return nil, fmt.Errorf("frame %d: %w", i, err)
			}
		}
		fs[i].Data = patched
		changed = true
	}
	if !changed {
		return body, nil
	}
	return capture.JoinEnvelopes(fs), nil
}

// compress undoes capture.Decompress: identity, gzip, br, zstd or deflate (zlib-wrapped, as
// RFC 9110 defines it).
func compress(encoding string, b []byte) ([]byte, error) {
	var buf bytes.Buffer
	var w io.WriteCloser
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return b, nil
	case "gzip":
		w = gzip.NewWriter(&buf)
	case "br":
		w = brotli.NewWriter(&buf)
	case "zstd":
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			return nil, fmt.Errorf("zstd: %w", err)
		}
		w = zw
	case "deflate":
		w = zlib.NewWriter(&buf)
	default:
		return nil, fmt.Errorf("unsupported content encoding %q", encoding)
	}
	if _, err := w.Write(b); err != nil {
		return nil, fmt.Errorf("%s: %w", encoding, err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("%s: %w", encoding, err)
	}
	return buf.Bytes(), nil
}
