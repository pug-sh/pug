package recordings

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// ChunkCursor is a ListRecordingChunks page token: the seq the next page starts
// at, bound to the stream it pages.
type ChunkCursor struct {
	SessionID string `json:"session"`
	StreamID  string `json:"stream"`
	Seq       int32  `json:"seq"`
}

func (c ChunkCursor) Encode() string {
	b, _ := json.Marshal(c) // strings and an int never fail
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeChunkCursor reads a token Encode wrote for this session and stream, and
// returns the seq the page starts at.
func DecodeChunkCursor(token, sessionID, streamID string) (int32, error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, fmt.Errorf("invalid page token: %w", err)
	}
	var c ChunkCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return 0, fmt.Errorf("invalid page token: %w", err)
	}
	if c.SessionID != sessionID || c.StreamID != streamID {
		return 0, errors.New("invalid page token: another stream's")
	}
	if c.Seq < 0 {
		return 0, errors.New("invalid page token: negative seq")
	}
	return c.Seq, nil
}
