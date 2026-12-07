package protoset

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

type readableExchange struct {
	Index    int               `json:"index"`
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Status   int               `json:"status"`
	Code     string            `json:"code,omitempty"`
	Request  []json.RawMessage `json:"request,omitempty"`
	Response []json.RawMessage `json:"response,omitempty"`
}

// Readable renders c for the people reviewing it, as readable.json: per exchange its method,
// path, status and code, and the messages it carried as protojson. What r can't decode is
// written as {"undecoded": "<base64 of the bytes as captured>"}. The same capture always
// renders to the same bytes.
func Readable(c *capture.Capture, r *Registry) ([]byte, error) {
	out := make([]readableExchange, 0, len(c.Exchanges))
	for i, e := range c.Exchanges {
		x := readableExchange{
			Index:  i,
			Method: e.Request.Method,
			Path:   e.Request.Path,
			Status: e.Response.Status,
			Code:   e.Response.Code,
		}
		sent := e.Request.Body
		if e.Request.Method == http.MethodGet {
			sent = []byte(e.Request.Query)
		}
		m, err := r.Method(e.Request.Path)
		if err != nil {
			if e.Request.Method != http.MethodOptions {
				x.Request = undecoded(sent)
			}
			if success(e.Response) {
				x.Response = undecoded(e.Response.Body)
			}
			out = append(out, x)
			continue
		}
		msgs, err := r.Request(m, e.Request)
		x.Request = r.rendered(msgs, err, sent)
		msgs, err = r.Response(m, e.Response)
		x.Response = r.rendered(msgs, err, e.Response.Body)
		out = append(out, x)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, fmt.Errorf("render capture: %w", err)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, bytes.TrimSpace(buf.Bytes()), "", "  "); err != nil {
		return nil, fmt.Errorf("render capture: %w", err)
	}
	indented.WriteByte('\n')
	return indented.Bytes(), nil
}

// rendered writes msgs as protojson, or the raw bytes as undecoded when decoding failed.
func (r *Registry) rendered(msgs []*dynamicpb.Message, err error, raw []byte) []json.RawMessage {
	if err != nil {
		return undecoded(raw)
	}
	out := make([]json.RawMessage, 0, len(msgs))
	for _, msg := range msgs {
		js, err := protojson.MarshalOptions{Resolver: r.types}.Marshal(msg)
		if err != nil {
			return undecoded(raw)
		}
		// protojson varies its whitespace on purpose; compacting makes the output stable.
		var compact bytes.Buffer
		if err := json.Compact(&compact, js); err != nil {
			return undecoded(raw)
		}
		out = append(out, compact.Bytes())
	}
	return out
}

// undecoded holds bytes that couldn't be decoded. Base64 needs no JSON escaping.
func undecoded(raw []byte) []json.RawMessage {
	return []json.RawMessage{json.RawMessage(`{"undecoded":"` + base64.StdEncoding.EncodeToString(raw) + `"}`)}
}
