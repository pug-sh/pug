package recordings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	natsdeps "github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	// saveFor is how long a run starts new batches for. The next run saves what is left.
	saveFor = 3 * time.Minute
	// readAhead is how much NATS sends before it is read. NATS cuts off a client that falls
	// 64 MB behind.
	readAhead     = 32 << 20
	uploadsAtOnce = 50
)

// SaveConfig bounds one batch: its temporary files, and the rows it holds in memory.
type SaveConfig struct {
	BatchMaxBytes  int64 `env:"PUG_RECORDINGS_BATCH_MAX_BYTES,default=2000000000"`
	BatchMaxChunks int   `env:"PUG_RECORDINGS_BATCH_MAX_CHUNKS,default=100000"`
}

// Saver saves the chunks waiting in NATS: their bytes to file storage, one file per session, and a
// row for each to ClickHouse.
type Saver struct {
	js       jetstream.JetStream
	ch       driver.Conn
	store    Store
	erasures *dbread.Queries
	ledger   *dbwrite.Queries
	cfg      SaveConfig
}

func NewSaver(js jetstream.JetStream, ch driver.Conn, store Store, erasures *dbread.Queries, ledger *dbwrite.Queries, cfg SaveConfig) *Saver {
	return &Saver{js: js, ch: ch, store: store, erasures: erasures, ledger: ledger, cfg: cfg}
}

// Run saves the chunks waiting when it starts, a batch at a time. A batch leaves NATS only once its
// files and rows are saved. One that fails ends the run, and the next run repeats it: it reads the
// same chunks in the same order, so its files get the same names and its rows the same keys.
func (s *Saver) Run(ctx context.Context) error {
	stream, err := s.js.Stream(ctx, natsdeps.RecordingsStream)
	if err != nil {
		return saveFailed(ctx, "failed to look up the recordings stream", err)
	}
	waiting := stream.CachedInfo().State
	start := time.Now()
	for more := waiting.Msgs > 0; more; {
		if time.Since(start) > saveFor {
			slog.InfoContext(ctx, "recordings are left for the next run")
			return nil
		}
		if more, err = s.saveBatch(ctx, stream, waiting.LastSeq); err != nil {
			return err
		}
	}
	return nil
}

// saveBatch saves the oldest chunks waiting, and reports whether any numbered up to last are left.
func (s *Saver) saveBatch(ctx context.Context, stream jetstream.Stream, last uint64) (bool, error) {
	dir, err := os.MkdirTemp("", "pug-recordings-")
	if err != nil {
		return false, saveFailed(ctx, "failed to make a folder for a batch of recordings", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.WarnContext(ctx, "failed to delete a batch's temporary files", slogx.Error(err))
		}
	}()
	b := &batch{dir: dir, files: map[s3store.Prefix]*sessionFile{}}
	if err := s.read(ctx, stream, b, last); err != nil {
		return false, saveFailed(ctx, "failed to read a batch of recordings", err)
	}
	if err := s.upload(ctx, b); err != nil {
		return false, saveFailed(ctx, "failed to store a batch of recordings", err)
	}
	if err := InsertChunks(ctx, s.ch, b.rows); err != nil {
		return false, saveFailed(ctx, "failed to insert the rows of a batch of recordings", err)
	}
	if err := s.eraseCovered(ctx, b.rows); err != nil {
		return false, saveFailed(ctx, "failed to erase recordings an erasure covers", err)
	}
	if err := stream.Purge(ctx, jetstream.WithPurgeSequence(b.last+1)); err != nil {
		return false, saveFailed(ctx, "failed to delete a saved batch from the recordings stream", err)
	}
	slog.InfoContext(ctx, "saved recordings", slog.Int("chunks", len(b.rows)), slog.Int("files", len(b.files)),
		slog.Int64("bytes", b.bytes))
	return b.more, nil
}

func saveFailed(ctx context.Context, msg string, err error) error {
	slog.ErrorContext(ctx, msg, slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return fmt.Errorf("recordings: %s: %w", msg, err)
}

// batch is what one round of saving has read.
type batch struct {
	dir   string
	files map[s3store.Prefix]*sessionFile // by the session's folder in file storage
	rows  []ChunkRow
	bytes int64
	last  uint64 // the number of the last message read
	more  bool
}

// sessionFile is the chunks of one session in a batch, back to back in the order they were read.
type sessionFile struct {
	path, key string
	size      int64
}

// read fills b with the oldest chunks waiting, until the message numbered last or a full batch. The
// ordered consumer goes back for a message it missed: nothing is acknowledged here, and saveBatch
// deletes everything up to the last one read. It reads at least one, whatever the limits: NATS
// takes a purge up to nothing as a purge of everything.
func (s *Saver) read(ctx context.Context, stream jetstream.Stream, b *batch, last uint64) error {
	cons, err := stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{MaxResetAttempts: 5})
	if err != nil {
		return err
	}
	msgs, err := cons.Messages(jetstream.PullMaxBytes(readAhead))
	if err != nil {
		return err
	}
	defer msgs.Stop()
	for {
		msg, err := msgs.Next(jetstream.NextContext(ctx))
		if err != nil {
			return err
		}
		meta, err := msg.Metadata()
		if err != nil {
			return err
		}
		b.last = meta.Sequence.Stream
		b.more = b.last < last && meta.NumPending > 0
		if err := b.add(ctx, msg.Data(), meta); err != nil {
			return err
		}
		if !b.more || b.bytes >= s.cfg.BatchMaxBytes || len(b.rows) >= s.cfg.BatchMaxChunks {
			return nil
		}
	}
}

// add appends a chunk to its session's file and notes its row. A chunk that can't be saved is
// dropped: a batch is one insert, so a bad row would fail everyone's on every run.
func (b *batch) add(ctx context.Context, data []byte, meta *jetstream.MsgMetadata) error {
	var (
		c      workerrecordingsv1.UploadedChunk
		row    ChunkRow
		folder s3store.Prefix
	)
	err := proto.Unmarshal(data, &c)
	if err == nil {
		row, folder, err = chunkRow(&c)
	}
	if err != nil {
		slog.ErrorContext(ctx, "dropped a recording chunk that can't be saved", slogx.Error(err),
			slog.String("project_id", c.GetProjectId()), slog.Uint64("message", meta.Sequence.Stream))
		telemetry.RecordError(ctx, err)
		return nil
	}
	f := b.files[folder]
	if f == nil {
		f = &sessionFile{
			path: filepath.Join(b.dir, strconv.Itoa(len(b.files))),
			key:  objectName(folder, meta.Sequence.Stream, meta.Timestamp),
		}
		b.files[folder] = f
	}
	if err := f.append(c.GetData()); err != nil {
		return err
	}
	row.Object, row.ObjectOffset = f.key, uint64(f.size)
	size := int64(len(c.GetData()))
	f.size += size
	b.bytes += size
	b.rows = append(b.rows, row)
	return nil
}

func (sf *sessionFile) append(data []byte) error {
	f, err := os.OpenFile(sf.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func (s *Saver) upload(ctx context.Context, b *batch) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(uploadsAtOnce)
	for _, sf := range b.files {
		g.Go(func() error {
			f, err := os.Open(sf.path)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			return s.store.Put(ctx, sf.key, f)
		})
	}
	return g.Wait()
}

// eraseCovered erases the sessions of rows that an erasure covers: one that names a chunk's distinct
// id or took its session before, and is still open or completed at or after the chunk arrived. Each
// goes whole, since recording_sessions folds every chunk's person into one row. It runs after the
// insert: an erasure that starts later finds the rows itself, and one that ran before them shows here.
func (s *Saver) eraseCovered(ctx context.Context, rows []ChunkRow) error {
	if len(rows) == 0 {
		return nil
	}
	projects := map[string]bool{}
	oldest := rows[0].ReceivedAt
	for _, r := range rows {
		projects[r.ProjectID] = true
		if r.ReceivedAt.Before(oldest) {
			oldest = r.ReceivedAt
		}
	}
	erasures, err := s.erasures.ListErasuresCoveringChunks(ctx, dbread.ListErasuresCoveringChunksParams{
		ProjectIds: slices.Collect(maps.Keys(projects)),
		ReceivedAt: postgres.NewTimestamptz(oldest),
	})
	if err != nil {
		return err
	}
	type key struct{ project, id string }
	byPerson, bySession := map[key][]dbread.ListErasuresCoveringChunksRow{}, map[key][]dbread.ListErasuresCoveringChunksRow{}
	for _, e := range erasures {
		for _, id := range e.DistinctIds {
			k := key{e.ProjectID, id}
			byPerson[k] = append(byPerson[k], e)
		}
		for _, id := range e.SessionIds {
			k := key{e.ProjectID, id}
			bySession[k] = append(bySession[k], e)
		}
	}
	erase := map[Session]bool{}
	takes := map[key][]string{} // the sessions each erasure takes
	for _, r := range rows {
		for _, e := range slices.Concat(byPerson[key{r.ProjectID, r.DistinctID}], bySession[key{r.ProjectID, r.SessionID}]) {
			if e.Open || !e.CompletedAt.Time.Before(r.ReceivedAt) {
				erase[Session{r.ProjectID, r.SessionID, r.SessionDay}] = true
				k := key{e.ProjectID, e.ID}
				takes[k] = append(takes[k], r.SessionID)
			}
		}
	}
	if len(erase) == 0 {
		return nil
	}
	for e, sessions := range takes {
		if err := s.ledger.AddErasedSessions(ctx, dbwrite.AddErasedSessionsParams{
			SessionIds: sessions, ID: e.id, ProjectID: e.project,
		}); err != nil {
			return err
		}
	}
	if _, err := EraseSessions(ctx, s.ch, s.store, slices.Collect(maps.Keys(erase))); err != nil {
		return err
	}
	slog.InfoContext(ctx, "erased recordings of people whose erasure covers them", slog.Int("sessions", len(erase)))
	return nil
}

// chunkRow is c's row, but for where its bytes are, and its session's folder in file storage. It
// fails on a chunk that can't be saved.
func chunkRow(c *workerrecordingsv1.UploadedChunk) (ChunkRow, s3store.Prefix, error) {
	if err := protovalidate.Validate(c); err != nil {
		return ChunkRow{}, s3store.Prefix{}, err
	}
	day := c.GetSessionStartTime().AsTime().Truncate(24 * time.Hour)
	folder, err := s3store.SessionPrefix(day, c.GetProjectId(), c.GetSessionId())
	if err != nil {
		return ChunkRow{}, s3store.Prefix{}, err
	}
	return ChunkRow{
		ProjectID:        c.GetProjectId(),
		OrgID:            c.GetOrgId(),
		SessionDay:       day,
		SessionID:        strings.ToLower(c.GetSessionId()), // as ClickHouse gives a UUID back
		StreamID:         c.GetStreamId(),
		Seq:              uint32(c.GetSequenceNumber()),
		DistinctID:       c.GetDistinctId(),
		SessionStartedAt: c.GetSessionStartTime().AsTime(),
		StreamStartedAt:  c.GetStreamStartTime().AsTime(),
		FirstEventAt:     c.GetFirstEventTime().AsTime(),
		LastEventAt:      c.GetLastEventTime().AsTime(),
		PageURL:          c.GetPageUrl(),
		Platform:         PlatformName(c.GetPlatform()),
		Trigger:          TriggerName(c.GetTrigger()),
		RageClicks:       uint32(c.GetRageClickCount()),
		DeadClicks:       uint32(c.GetDeadClickCount()),
		Bytes:            uint32(len(c.GetData())),
		Counted:          flag(c.GetCounted()),
		Bot:              flag(c.GetBot()),
		SDKVersion:       c.GetSdkVersion(),
		ReceivedAt:       c.GetReceiveTime().AsTime(),
	}, folder, nil
}

func flag(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}
