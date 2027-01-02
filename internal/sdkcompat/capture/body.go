package capture

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// Connect frames a streaming message as one flags byte, a 4-byte big-endian length, then the
// message. These are the flags.
const (
	FlagCompressed byte = 0x01
	FlagEndStream  byte = 0x02
)

// Envelope is one frame of a Connect stream.
type Envelope struct {
	Flags byte
	Data  []byte
}

// SplitEnvelopes splits a Connect stream body into its frames. Each frame's Data aliases b.
func SplitEnvelopes(b []byte) ([]Envelope, error) {
	var es []Envelope
	for len(b) > 0 {
		if len(b) < 5 {
			return nil, fmt.Errorf("stream cut inside a frame header: %d bytes left", len(b))
		}
		n := binary.BigEndian.Uint32(b[1:5])
		if uint64(len(b)-5) < uint64(n) {
			return nil, fmt.Errorf("stream frame of %d bytes has only %d", n, len(b)-5)
		}
		es = append(es, Envelope{Flags: b[0], Data: b[5 : 5+n]})
		b = b[5+n:]
	}
	return es, nil
}

// JoinEnvelopes frames es as a Connect stream body.
func JoinEnvelopes(es []Envelope) []byte {
	var out []byte
	for _, e := range es {
		out = append(out, e.Flags)
		out = binary.BigEndian.AppendUint32(out, uint32(len(e.Data)))
		out = append(out, e.Data...)
	}
	return out
}

// IsStream reports whether h describes a Connect streaming body, whose messages are framed.
func IsStream(h http.Header) bool {
	return strings.HasPrefix(h.Get("Content-Type"), "application/connect+")
}

// DecodeBody undoes the body's Content-Encoding, which an edge such as Cloudflare may have
// chosen from whatever the client offered.
func DecodeBody(h http.Header, body []byte) ([]byte, error) {
	return Decompress(h.Get("Content-Encoding"), body)
}

// Decompress undoes one content coding: identity, gzip, br, zstd or deflate. A Connect stream's
// compressed frames use the coding named in its Connect-Content-Encoding header.
func Decompress(encoding string, b []byte) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return b, nil
	case "gzip":
		r, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		return readAll("gzip", r)
	case "br":
		return readAll("br", brotli.NewReader(bytes.NewReader(b)))
	case "zstd":
		d, err := zstd.NewReader(nil)
		if err != nil {
			return nil, fmt.Errorf("zstd: %w", err)
		}
		defer d.Close()
		out, err := d.DecodeAll(b, nil)
		if err != nil {
			return nil, fmt.Errorf("zstd: %w", err)
		}
		return out, nil
	case "deflate":
		// RFC 9110's deflate is zlib-wrapped, but some servers send raw deflate.
		if r, err := zlib.NewReader(bytes.NewReader(b)); err == nil {
			if out, err := io.ReadAll(r); err == nil {
				return out, nil
			}
		}
		return readAll("deflate", flate.NewReader(bytes.NewReader(b)))
	default:
		return nil, fmt.Errorf("unsupported content encoding %q", encoding)
	}
}

func readAll(encoding string, r io.Reader) ([]byte, error) {
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", encoding, err)
	}
	return out, nil
}

// GETMessage reads the message of a Connect GET request from its query: the message parameter,
// in URL-safe base64 with optional padding when base64=1, then decompressed by its compression
// parameter. encoding is the query's encoding parameter, "proto" or "json".
func GETMessage(query string) (msg []byte, encoding string, err error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return nil, "", fmt.Errorf("query: %w", err)
	}
	encoding = q.Get("encoding")
	if encoding != "proto" && encoding != "json" {
		return nil, "", fmt.Errorf("unsupported query encoding %q", encoding)
	}
	msg = []byte(q.Get("message"))
	if q.Get("base64") == "1" {
		if msg, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(q.Get("message"), "=")); err != nil {
			return nil, "", fmt.Errorf("query message: %w", err)
		}
	}
	if c := q.Get("compression"); c != "" {
		if msg, err = Decompress(c, msg); err != nil {
			return nil, "", fmt.Errorf("query message: %w", err)
		}
	}
	return msg, encoding, nil
}

// Code is the Connect code a client reads from an answer: "" for success, else a code such as
// "invalid_argument". A failed stream says it in its end-stream frame under HTTP 200; an answer
// with no Connect error body, such as a proxy's HTML page, is mapped from its HTTP status as
// connect-go maps it.
func Code(status int, h http.Header, body []byte) string {
	if IsStream(h) {
		return streamCode(status, h, body)
	}
	if status >= 200 && status < 300 {
		return ""
	}
	if b, err := DecodeBody(h, body); err == nil {
		var e struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(b, &e) == nil && e.Code != "" {
			return e.Code
		}
	}
	return codeForStatus(status)
}

// Challenged reports whether an answer is Cloudflare challenging the client, which a script
// can't pass: a 403 marked cf-mitigated: challenge. It reads as a plain permission_denied
// otherwise.
func Challenged(status int, h http.Header) bool {
	return status == http.StatusForbidden && strings.EqualFold(h.Get("Cf-Mitigated"), "challenge")
}

func streamCode(status int, h http.Header, body []byte) string {
	if status < 200 || status >= 300 {
		return codeForStatus(status)
	}
	b, err := DecodeBody(h, body)
	if err != nil {
		return "internal"
	}
	es, err := SplitEnvelopes(b)
	if err != nil {
		return "internal"
	}
	for _, e := range es {
		if e.Flags&FlagEndStream == 0 {
			continue
		}
		data := e.Data
		if e.Flags&FlagCompressed != 0 {
			if data, err = Decompress(h.Get("Connect-Content-Encoding"), data); err != nil {
				return "internal"
			}
		}
		var end struct {
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &end); err != nil {
			return "internal"
		}
		if end.Error == nil {
			return ""
		}
		return end.Error.Code
	}
	// connect-go reports a stream that ends without its end-stream frame as internal.
	return "internal"
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "internal"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusNotFound:
		return "unimplemented"
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "unavailable"
	default:
		return "unknown"
	}
}
