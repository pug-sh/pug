package recordings

import (
	"context"
	"fmt"
	"hash/crc32"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
)

// chunkGroups is how many subjects chunks are spread over by session. One job reads
// them all; past what it can carry, the groups can be split between several.
const chunkGroups = 16

// ChunkPublisher sends uploaded chunks to NATS, where they wait for `pug cron recordings`.
type ChunkPublisher struct {
	js jetstream.JetStream
}

func NewChunkPublisher(js jetstream.JetStream) *ChunkPublisher {
	return &ChunkPublisher{js: js}
}

// Publish sends c. A resend of the same chunk inside JetStream's duplicate window
// is dropped there. The counted flag is part of the message id, so a retry that
// now counts its session isn't dropped as a duplicate of the one that didn't.
func (p *ChunkPublisher) Publish(ctx context.Context, c *workerrecordingsv1.UploadedChunk) error {
	data, err := proto.Marshal(c)
	if err != nil {
		return fmt.Errorf("recordings: marshal chunk: %w", err)
	}
	subject := fmt.Sprintf("%s.%d", natsdeps.RecordingsChunksSubject, crc32.ChecksumIEEE([]byte(c.GetSessionId()))%chunkGroups)
	if _, err := p.js.Publish(ctx, subject, data, jetstream.WithMsgID(chunkMsgID(c))); err != nil {
		return fmt.Errorf("recordings: publish chunk: %w", err)
	}
	return nil
}

func chunkMsgID(c *workerrecordingsv1.UploadedChunk) string {
	return fmt.Sprintf("%s/%s/%s/%d/%t",
		c.GetProjectId(), c.GetSessionId(), c.GetStreamId(), c.GetSequenceNumber(), c.GetCounted())
}
