package recordings

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
)

// IndexPublisher sends each stored chunk's index record to the recordings index
// worker over NATS.
type IndexPublisher struct {
	js jetstream.JetStream
}

func NewIndexPublisher(js jetstream.JetStream) *IndexPublisher {
	return &IndexPublisher{js: js}
}

// Publish sends rec. A resend of the same chunk inside JetStream's duplicate window
// is dropped there. The counted flag is part of the message id, so a retry that
// now counts its session isn't dropped as a duplicate of the one that didn't.
func (p *IndexPublisher) Publish(ctx context.Context, rec *workerrecordingsv1.ChunkIndexed) error {
	data, err := proto.Marshal(rec)
	if err != nil {
		return fmt.Errorf("recordings: marshal index record: %w", err)
	}
	if _, err := p.js.Publish(ctx, natsdeps.RecordingsIndexSubject, data, jetstream.WithMsgID(indexMsgID(rec))); err != nil {
		return fmt.Errorf("recordings: publish index record: %w", err)
	}
	return nil
}

func indexMsgID(rec *workerrecordingsv1.ChunkIndexed) string {
	h := sha256.New()
	for _, s := range []string{rec.GetProjectId(), rec.GetSessionId(), rec.GetStreamId()} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	var seq [4]byte
	binary.BigEndian.PutUint32(seq[:], uint32(rec.GetSequenceNumber()))
	h.Write(seq[:])
	if rec.GetCounted() {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
