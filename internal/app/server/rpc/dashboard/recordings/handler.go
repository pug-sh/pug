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
	// maxChunksBytes bounds one GetRecordingChunks response.
	maxChunksBytes = 4 << 20
	estimateWindow = 30 * 24 * time.Hour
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
			Reason:    recordingsv1.Unavailable_UNAVAILABLE_NO_STORAGE.Enum(),
		}.Build()), nil
	}
	d, err := s.elig.For(ctx, *p)
	if err != nil {
		return nil, internal(ctx, "read recording eligibility", err, p.ID)
	}
	if !d.OrgAllowed {
		return connect.NewResponse(recordingsv1.GetRecordingStatusResponse_builder{
			Available: new(false),
			Reason:    recordingsv1.Unavailable_UNAVAILABLE_ORG_NOT_ENABLED.Enum(),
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
		Available:          new(true),
		OrgMonthlyLimit:    new(orgLimit),
		OrgUsed:            new(orgUsed),
		ProjectUsed:        new(projectUsed),
		ProjectUsedFlagged: new(flagged),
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
		RageClicks:   rf.GetRageClicks(),
		DeadClicks:   rf.GetDeadClicks(),
		MinDuration:  time.Duration(rf.GetMinDurationMs()) * time.Millisecond,
		PageContains: rf.GetPageContains(),
		DistinctID:   rf.GetDistinctId(),
		IncludeBots:  rf.GetIncludeBots(),
	}
	if from := rf.GetFrom(); from != nil {
		f.From = from.AsTime()
	}
	if to := rf.GetTo(); to != nil {
		f.To = to.AsTime()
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
		SessionId:    new(s.SessionID),
		DistinctId:   new(s.DistinctID),
		StartedAt:    timestamppb.New(s.FirstAt),
		EndedAt:      timestamppb.New(s.LastAt),
		DurationMs:   new(s.LastAt.Sub(s.FirstAt).Milliseconds()),
		Streams:      new(s.Streams),
		Pages:        new(s.Pages),
		FirstPageUrl: new(s.FirstPage),
		RageClicks:   new(s.RageClicks),
		DeadClicks:   new(s.DeadClicks),
		Platform:     corerecordings.PlatformFromName(s.Platform).Enum(),
		Trigger:      corerecordings.TriggerFromName(s.Trigger).Enum(),
		Bot:          new(s.Bot),
	}.Build()
}

func (s *Server) GetSessionRecording(
	ctx context.Context,
	req *connect.Request[recordingsv1.GetSessionRecordingRequest],
) (*connect.Response[recordingsv1.GetSessionRecordingResponse], error) {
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
	out := make([]*recordingsv1.RecordingStream, 0, len(streams))
	for _, st := range streams {
		out = append(out, recordingsv1.RecordingStream_builder{
			StreamId:   new(st.StreamID),
			StartedAt:  timestamppb.New(st.StartedAt),
			EndedAt:    timestamppb.New(st.EndedAt),
			PageUrl:    new(st.PageURL),
			ChunkCount: new(st.ChunkCount),
			MaxSeq:     new(st.MaxSeq),
			Bytes:      new(st.Bytes),
		}.Build())
	}
	return connect.NewResponse(recordingsv1.GetSessionRecordingResponse_builder{
		Streams: out,
		Counted: new(counted),
	}.Build()), nil
}

func (s *Server) GetRecordingChunks(
	ctx context.Context,
	req *connect.Request[recordingsv1.GetRecordingChunksRequest],
) (*connect.Response[recordingsv1.GetRecordingChunksResponse], error) {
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
	metas, err := corerecordings.ReadChunkMeta(ctx, s.ch, projectID, sessionID, streamID, req.Msg.GetFromSeq(), req.Msg.GetToSeq())
	if err != nil {
		return nil, internal(ctx, "read recording chunks", err, projectID)
	}

	resp := recordingsv1.GetRecordingChunksResponse_builder{Done: new(true)}.Build()
	var chunks []*recordingsv1.RecordingChunk
	var total int64
	for _, m := range metas {
		// Stop before the chunk that would pass the cap, unless it is the first:
		// one chunk always fits, since an upload is at most 1 MiB.
		if len(chunks) > 0 && total+int64(m.Bytes) > maxChunksBytes {
			resp.SetDone(false)
			resp.SetNextSeq(m.Seq)
			break
		}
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
		total += int64(len(data))
		chunks = append(chunks, recordingsv1.RecordingChunk_builder{
			Seq:          new(m.Seq),
			Data:         data,
			FirstEventAt: timestamppb.New(m.FirstEventAt),
			LastEventAt:  timestamppb.New(m.LastEventAt),
		}.Build())
	}
	resp.SetChunks(chunks)
	return connect.NewResponse(resp), nil
}

func (s *Server) GetRecordingEstimate(
	ctx context.Context,
	_ *connect.Request[recordingsv1.GetRecordingEstimateRequest],
) (*connect.Response[recordingsv1.GetRecordingEstimateResponse], error) {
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
	return connect.NewResponse(recordingsv1.GetRecordingEstimateResponse_builder{RecentSessions: new(n)}.Build()), nil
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
