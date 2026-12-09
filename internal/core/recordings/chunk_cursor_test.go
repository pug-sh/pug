package recordings

import "testing"

const (
	cursorSession = "0b9a3f4e-2c1d-4e5f-8a7b-1c2d3e4f5a6b"
	cursorStream  = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f"
	otherStream   = "2d3e4f5a-6b7c-4d8e-9f0a-1b2c3d4e5f6a"
)

func TestChunkCursorRoundTrips(t *testing.T) {
	token := ChunkCursor{SessionID: cursorSession, StreamID: cursorStream, Seq: 7}.Encode()
	got, err := DecodeChunkCursor(token, cursorSession, cursorStream)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got != 7 {
		t.Fatalf("seq = %d, want 7", got)
	}
}

// A token names the stream it pages, so it can't be replayed against another.
func TestChunkCursorRefusesAnotherStreamAndGarbage(t *testing.T) {
	token := ChunkCursor{SessionID: cursorSession, StreamID: cursorStream, Seq: 7}.Encode()
	for name, tc := range map[string]struct{ token, session, stream string }{
		"another stream":  {token, cursorSession, otherStream},
		"another session": {token, otherStream, cursorStream},
		"not base64":      {"!!!", cursorSession, cursorStream},
		"not json":        {"bm90IGpzb24", cursorSession, cursorStream},
		"negative seq":    {ChunkCursor{SessionID: cursorSession, StreamID: cursorStream, Seq: -1}.Encode(), cursorSession, cursorStream},
	} {
		if _, err := DecodeChunkCursor(tc.token, tc.session, tc.stream); err == nil {
			t.Errorf("%s: decoded, want an error", name)
		}
	}
}
