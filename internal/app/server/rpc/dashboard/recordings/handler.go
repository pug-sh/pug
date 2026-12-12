// Package recordings serves dashboard.recordings.v1: session replay's reads for the
// dashboard.
package recordings

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/s3store"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	recordingsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/recordings/v1/recordingsv1connect"
	"github.com/pug-sh/pug/internal/slogx"
)

const (
	defaultPageSize = 50
	// maxChunksBytes bounds one ListRecordingChunks page.
	maxChunksBytes = 4 << 20
	// maxChunkPageSize is ListRecordingChunks' page size when none is asked for,
	// and its validated maximum.
	maxChunkPageSize = 1000
	estimateWindow   = 30 * 24 * time.Hour
)

var _ recordingsv1connect.RecordingsServiceHandler = (*Server)(nil)

type Server struct {
	ch     driver.Conn
	store  corerecordings.Store
	elig   *corerecordings.Eligibility
	limits *corerecordings.Limits
	now    func() time.Time
}

// NewServer serves the dashboard's recordings reads. store is nil on a server
// without file storage: the calls that need it answer FAILED_PRECONDITION.
func NewServer(ch driver.Conn, store corerecordings.Store, elig *corerecordings.Eligibility, limits *corerecordings.Limits) *Server {
	return &Server{ch: ch, store: store, elig: elig, limits: limits, now: time.Now}
}

func (s *Server) GetRecordingStatus(
	ctx context.Context,
	_ *connect.Request[recordingsv1.GetRecordingStatusRequest],
) (*connect.Response[recordingsv1.GetRecordingStatusResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	p := principal.Project
	if s.store == nil {
		return connect.NewResponse(recordingsv1.GetRecordingStatusResponse_builder{
			Available: new(false),
			Reason:    recordingsv1.UnavailableReason_UNAVAILABLE_REASON_NO_STORAGE.Enum(),
		}.Build()), nil
	}
	d, err := s.elig.For(ctx, *p)
	if err != nil {
		return nil, internal(ctx, "read recording eligibility", err, p.ID)
	}
	if !d.OrgAllowed {
		return connect.NewResponse(recordingsv1.GetRecordingStatusResponse_builder{
			Available: new(false),
			Reason:    recordingsv1.UnavailableReason_UNAVAILABLE_REASON_ORG_NOT_ENABLED.Enum(),
		}.Build()), nil
	}
	projectUsed, orgUsed, err := s.limits.Used(ctx, p.ID, p.OrgID, d.Period)
	if err != nil {
		return nil, internal(ctx, "read recording usage", err, p.ID)
	}
	flagged, err := corerecordings.ReadFlaggedSessions(ctx, s.ch, p.ID, d.Period.Start(), d.Period.End())
	if err != nil {
		return nil, internal(ctx, "read flagged recordings", err, p.ID)
	}
	var orgLimit int64
	if d.OrgLimit != nil {
		orgLimit = *d.OrgLimit
	}
	return connect.NewResponse(recordingsv1.GetRecordingStatusResponse_builder{
		Available:                    new(true),
		OrgMonthlyLimit:              new(orgLimit),
		OrgRecordingCount:            new(corerecordings.WireCount(orgUsed)),
		ProjectRecordingCount:        new(corerecordings.WireCount(projectUsed)),
		ProjectFlaggedRecordingCount: new(corerecordings.WireCount(flagged)),
	}.Build()), nil
}

func (s *Server) ListRecordings(
	ctx context.Context,
	req *connect.Request[recordingsv1.ListRecordingsRequest],
) (*connect.Response[recordingsv1.ListRecordingsResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	var after *corerecordings.Cursor
	if token := req.Msg.GetPageToken(); token != "" {
		if after, err = corerecordings.DecodeCursor(token); err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidPageToken, "invalid page token")
		}
	}
	pageSize := int(req.Msg.GetPageSize())
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	rf := req.Msg.GetFilter()
	f := corerecordings.Filter{
		RageClicks:   rf.GetRageClicked(),
		DeadClicks:   rf.GetDeadClicked(),
		MinDuration:  rf.GetMinDuration().AsDuration(),
		PageContains: rf.GetPageContains(),
		DistinctID:   rf.GetDistinctId(),
		IncludeBots:  rf.GetIncludeBots(),
	}
	if rf.HasTimeRange() {
		f.From, f.To = rf.GetTimeRange().GetFrom().AsTime(), rf.GetTimeRange().GetTo().AsTime()
	}
	sessions, next, err := corerecordings.ListRecordings(ctx, s.ch, principal.Project.ID, f, pageSize, after)
	if err != nil {
		return nil, internal(ctx, "list recordings", err, principal.Project.ID)
	}
	summaries := make([]*recordingsv1.RecordingSummary, 0, len(sessions))
	for _, ss := range sessions {
		summaries = append(summaries, summaryToRPC(ss))
	}
	resp := recordingsv1.ListRecordingsResponse_builder{Recordings: summaries}.Build()
	if next != nil {
		resp.SetNextPageToken(next.Encode())
	}
	return connect.NewResponse(resp), nil
}

func summaryToRPC(s corerecordings.SessionSummary) *recordingsv1.RecordingSummary {
	return recordingsv1.RecordingSummary_builder{
		SessionId:      new(s.SessionID),
		DistinctId:     new(s.DistinctID),
		StartTime:      timestamppb.New(s.FirstAt),
		EndTime:        timestamppb.New(s.LastAt),
		Duration:       durationpb.New(s.LastAt.Sub(s.FirstAt)),
		StreamCount:    new(s.Streams),
		PageCount:      new(s.Pages),
		FirstPageUrl:   new(s.FirstPage),
		RageClickCount: new(s.RageClicks),
		DeadClickCount: new(s.DeadClicks),
		Platform:       corerecordings.PlatformFromName(s.Platform).Enum(),
		Trigger:        corerecordings.TriggerFromName(s.Trigger).Enum(),
		Bot:            new(s.Bot),
	}.Build()
}

// errRecordingNotFound answers a read of a session with no counted chunk. Below the
// project's minimum length a session isn't a recording: it isn't listed, and it
// isn't readable either, until a later chunk takes it past the minimum.
func errRecordingNotFound() error {
	return apperr.NotFound(apperr.ReasonRecordingNotFound, "recording not found")
}

func (s *Server) GetRecording(
	ctx context.Context,
	req *connect.Request[recordingsv1.GetRecordingRequest],
) (*connect.Response[recordingsv1.GetRecordingResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	streams, counted, err := corerecordings.ReadStreams(ctx, s.ch, principal.Project.ID, req.Msg.GetSessionId())
	if err != nil {
		return nil, internal(ctx, "read session recording", err, principal.Project.ID)
	}
	if !counted {
		return nil, errRecordingNotFound()
	}
	out := make([]*recordingsv1.RecordingStream, 0, len(streams))
	for _, st := range streams {
		out = append(out, recordingsv1.RecordingStream_builder{
			StreamId:          new(st.StreamID),
			StartTime:         timestamppb.New(st.StartedAt),
			EndTime:           timestamppb.New(st.EndedAt),
			PageUrl:           new(st.PageURL),
			ChunkCount:        new(int32(st.ChunkCount)),
			MaxSequenceNumber: new(int32(st.MaxSeq)),
			SizeBytes:         new(st.Bytes),
		}.Build())
	}
	return connect.NewResponse(recordingsv1.GetRecordingResponse_builder{Streams: out}.Build()), nil
}

func (s *Server) ListRecordingChunks(
	ctx context.Context,
	req *connect.Request[recordingsv1.ListRecordingChunksRequest],
) (*connect.Response[recordingsv1.ListRecordingChunksResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if s.store == nil {
		return nil, apperr.FailedPrecondition(apperr.ReasonRecordingStorageNotConfigured, "recording storage is not configured")
	}
	projectID, sessionID, streamID := principal.Project.ID, req.Msg.GetSessionId(), req.Msg.GetStreamId()
	var from int32
	if token := req.Msg.GetPageToken(); token != "" {
		if from, err = corerecordings.DecodeChunkCursor(token, sessionID, streamID); err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidPageToken, "invalid page token")
		}
	}
	counted, err := corerecordings.CountedSessions(ctx, s.ch, projectID, []string{sessionID})
	if err != nil {
		return nil, internal(ctx, "read whether the session counted", err, projectID)
	}
	if !counted[sessionID] {
		return nil, errRecordingNotFound()
	}
	pageSize := int(req.Msg.GetPageSize())
	if pageSize == 0 {
		pageSize = maxChunkPageSize
	}
	// One row past the page says whether there is a next one.
	metas, err := corerecordings.ReadChunkMeta(ctx, s.ch, projectID, sessionID, streamID, uint32(from), pageSize+1)
	if err != nil {
		return nil, internal(ctx, "read recording chunks", err, projectID)
	}

	resp := &recordingsv1.ListRecordingChunksResponse{}
	var chunks []*recordingsv1.RecordingChunk
	var total int64
	for i, m := range metas {
		// Stop at the page size, or before the chunk that would pass the byte cap
		// unless it is the first: one chunk always fits, since an upload is at most
		// 1 MiB.
		if i == pageSize || (i > 0 && total+int64(m.Bytes) > maxChunksBytes) {
			resp.SetNextPageToken(corerecordings.ChunkCursor{SessionID: sessionID, StreamID: streamID, Seq: int32(m.Seq)}.Encode())
			break
		}
		total += int64(m.Bytes)
		data, err := s.store.Get(ctx, corerecordings.ChunkKey(m.SessionDay, projectID, sessionID, streamID, m.Seq))
		if errors.Is(err, s3store.ErrNotFound) {
			// Deleted since it was indexed: an erasure, purge or retention between the
			// two. Worth a look if it recurs, since the index then outlives its objects.
			slog.WarnContext(ctx, "an indexed recording chunk has no object; skipped",
				slog.String("project_id", projectID), slog.String("session_id", sessionID),
				slog.String("stream_id", streamID), slog.Uint64("seq", uint64(m.Seq)))
			continue
		}
		if err != nil {
			return nil, internal(ctx, "fetch recording chunk", err, projectID)
		}
		chunks = append(chunks, recordingsv1.RecordingChunk_builder{
			SequenceNumber: new(int32(m.Seq)),
			Data:           data,
			FirstEventTime: timestamppb.New(m.FirstEventAt),
			LastEventTime:  timestamppb.New(m.LastEventAt),
		}.Build())
	}
	resp.SetChunks(chunks)
	return connect.NewResponse(resp), nil
}

func (s *Server) EstimateRecordings(
	ctx context.Context,
	_ *connect.Request[recordingsv1.EstimateRecordingsRequest],
) (*connect.Response[recordingsv1.EstimateRecordingsResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	p := principal.Project
	minDuration := time.Duration(p.RecordingMinDurationMs) * time.Millisecond
	n, err := corerecordings.EstimateSessions(ctx, s.ch, p.ID, s.now().Add(-estimateWindow), minDuration)
	if err != nil {
		return nil, internal(ctx, "estimate recordings", err, p.ID)
	}
	return connect.NewResponse(recordingsv1.EstimateRecordingsResponse_builder{RecentSessionCount: new(corerecordings.WireCount(n))}.Build()), nil
}

// internal logs err and answers Internal with msg alone, so no query or bucket
// detail reaches the caller.
func internal(ctx context.Context, msg string, err error, projectID string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return rpc.ConnectCtxErr(ctxErr)
	}
	slog.ErrorContext(ctx, msg, slogx.Error(err), slog.String("project_id", projectID))
	telemetry.RecordError(ctx, err)
	return connect.NewError(connect.CodeInternal, errors.New(msg))
}
