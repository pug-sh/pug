// Package recordings implements sdk.recordings.v1, session replay for the SDKs.
// It is built and tested but not served yet: the server mounts it once the SDKs
// record.
package recordings

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/botdetect"
	corerecordings "github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	sdkrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1"
	"github.com/pug-sh/pug/internal/gen/proto/sdk/recordings/v1/sdkrecordingsv1connect"
	workerrecordingsv1 "github.com/pug-sh/pug/internal/gen/proto/workers/recordings/v1"
	"github.com/pug-sh/pug/internal/geo"
	"github.com/pug-sh/pug/internal/slogx"
)

// unavailableMsg is every per-project or per-org refusal's message, so whoever holds
// a public key learns nothing about which one it was.
const unavailableMsg = "recording is not available for this session"

var cdnHeaderParseFailedCounter metric.Int64Counter

func init() {
	cdnHeaderParseFailedCounter, _ = otel.Meter("github.com/pug-sh/pug/internal/app/server/rpc/sdk/recordings").Int64Counter(
		"recordings.cdn_header_parse_failed_total",
		metric.WithDescription("CDN-injected header could not be parsed on a recording upload. The upload is read as if the header were absent."),
	)
}

type indexPublisher interface {
	Publish(ctx context.Context, rec *workerrecordingsv1.ChunkIndexed) error
}

// Server is sdk.recordings.v1.
type Server struct {
	sdkrecordingsv1connect.UnimplementedRecordingsServiceHandler

	store  corerecordings.Store
	pub    indexPublisher
	elig   *corerecordings.Eligibility
	limits *corerecordings.Limits
	now    func() time.Time
}

func NewServer(store corerecordings.Store, pub *corerecordings.IndexPublisher, elig *corerecordings.Eligibility, limits *corerecordings.Limits) *Server {
	return &Server{store: store, pub: pub, elig: elig, limits: limits, now: time.Now}
}

// GetRecordingSettings answers whether this project's sessions may record and, if so, with
// what settings. Off reads the same whatever the reason.
func (s *Server) GetRecordingSettings(
	ctx context.Context,
	_ *connect.Request[sdkrecordingsv1.GetRecordingSettingsRequest],
) (*connect.Response[sdkrecordingsv1.GetRecordingSettingsResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	p := *principal.Project

	d, err := s.elig.For(ctx, p)
	if err != nil {
		return nil, fault(ctx, "failed to read recording eligibility", err, p.ID, connect.CodeInternal)
	}
	off := connect.NewResponse(sdkrecordingsv1.GetRecordingSettingsResponse_builder{Enabled: proto.Bool(false)}.Build())
	if !d.Allowed {
		return off, nil
	}
	reached, err := s.limits.Reached(ctx, corerecordings.CountInput{
		ProjectID: p.ID, OrgID: p.OrgID, ProjectCap: d.Settings.ProjectCap, OrgLimit: d.OrgLimit, Period: d.Period,
	})
	if err != nil {
		return nil, fault(ctx, "failed to read recording counters", err, p.ID, connect.CodeInternal)
	}
	if reached {
		return off, nil
	}
	return connect.NewResponse(sdkrecordingsv1.GetRecordingSettingsResponse_builder{
		Enabled:       proto.Bool(true),
		Share:         proto.Float64(d.Settings.Share),
		MinDurationMs: proto.Int32(int32(d.Settings.MinDuration / time.Millisecond)),
		Triggers:      d.Settings.Triggers,
		MaskAllText:   proto.Bool(d.Settings.MaskAllText),
	}.Build()), nil
}

// UploadRecordingChunk stores one chunk of a session's recording, after checking, in order: that
// the session may record, that it isn't a crawler's, the day's byte budget, and
// whether it counts against the caps.
func (s *Server) UploadRecordingChunk(
	ctx context.Context,
	req *connect.Request[sdkrecordingsv1.UploadRecordingChunkRequest],
) (*connect.Response[sdkrecordingsv1.UploadRecordingChunkResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, rpc.ConnectCtxErr(err)
	}
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	p := *principal.Project
	msg := req.Msg

	d, err := s.elig.For(ctx, p)
	if err != nil {
		return nil, fault(ctx, "failed to read recording eligibility", err, p.ID, connect.CodeInternal)
	}
	if !d.Allowed {
		return nil, apperr.FailedPrecondition(apperr.ReasonRecordingUnavailable, unavailableMsg)
	}

	// Crawlers are refused and datacenter networks flagged, on the web only, the way
	// events are tagged: an app's HTTP client names no browser.
	web := msg.GetPlatform() == commonv1.RecordingPlatform_RECORDING_PLATFORM_WEB
	if web {
		if _, crawler := botdetect.MatchUserAgent(req.Header().Get("User-Agent")); crawler {
			return nil, apperr.PermissionDenied(apperr.ReasonRecordingRefused, "recording refused")
		}
	}
	bot := false
	if web && principal.AuthType == rpc.AuthTypePublicKey {
		asn, ok, err := botdetect.ASNFromHeader(req.Header())
		switch {
		case err != nil:
			// Read as no header, as the events handler does.
			slog.WarnContext(ctx, "failed to parse ASN from CDN header", slogx.Error(err),
				slog.String("project_id", p.ID), slog.String("asn", req.Header().Get(botdetect.HeaderASN)))
			cdnHeaderParseFailedCounter.Add(ctx, 1, metric.WithAttributes(
				attribute.String("project_id", p.ID),
				attribute.String("header", botdetect.HeaderASN),
			))
		case ok:
			_, bot = botdetect.MatchASN(asn)
		}
	}

	first, err := s.limits.FirstMoment(ctx, p.ID, msg.GetSessionId(), msg.GetFirstEventTime().AsTime())
	if err != nil {
		return nil, fault(ctx, "failed to read the session's first moment", err, p.ID, connect.CodeUnavailable)
	}
	// The byte budget goes before the count: an upload it refuses is never stored,
	// so it mustn't spend a cap slot.
	data := msg.GetData()
	reserved, within, err := s.limits.AddBytes(ctx, p.ID, int64(len(data)), corerecordings.DailyByteBudget(d.Settings.ProjectCap))
	if err != nil {
		return nil, fault(ctx, "failed to check the recording byte budget", err, p.ID, connect.CodeUnavailable)
	}
	if !within {
		return nil, apperr.Err(connect.CodeResourceExhausted, apperr.ReasonRecordingBudgetExhausted,
			"the project's recording uploads for today are used up")
	}

	// Behind no proxy there is no client IP header, and the per-IP brake is skipped.
	clientIP, _ := geo.ClientIPWithSource(req.Header())
	count := corerecordings.CountInput{
		ProjectID:   p.ID,
		OrgID:       p.OrgID,
		SessionID:   msg.GetSessionId(),
		StreamID:    msg.GetStreamId(),
		Seq:         uint32(msg.GetSequenceNumber()), // validated 0..100000
		Span:        msg.GetLastEventTime().AsTime().Sub(first),
		MinDuration: d.Settings.MinDuration,
		ProjectCap:  d.Settings.ProjectCap,
		OrgLimit:    d.OrgLimit,
		Period:      d.Period,
		ClientIP:    clientIP,
	}
	result, err := s.limits.Count(ctx, count)
	if err != nil {
		s.giveBack(ctx, p.ID, reserved, nil)
		return nil, fault(ctx, "failed to count the recorded session", err, p.ID, connect.CodeUnavailable)
	}
	if result == corerecordings.Refused {
		s.giveBack(ctx, p.ID, reserved, nil)
		return nil, apperr.FailedPrecondition(apperr.ReasonRecordingUnavailable, unavailableMsg)
	}
	// From here a failure leaves the chunk unstored or unindexed, and the SDK
	// retries it: it gives back its bytes and, if it counted, its count.
	var counted *corerecordings.CountInput
	if result == corerecordings.Counted {
		counted = &count
	}

	key := corerecordings.ChunkKey(msg.GetSessionStartTime().AsTime(), p.ID, msg.GetSessionId(), msg.GetStreamId(), uint32(msg.GetSequenceNumber()))
	if err := s.store.Put(ctx, key, data); err != nil {
		s.giveBack(ctx, p.ID, reserved, counted)
		return nil, fault(ctx, "failed to store a recording chunk", err, p.ID, connect.CodeUnavailable)
	}
	rec := workerrecordingsv1.ChunkIndexed_builder{
		ProjectId:        proto.String(p.ID),
		OrgId:            proto.String(p.OrgID),
		SessionId:        proto.String(msg.GetSessionId()),
		StreamId:         proto.String(msg.GetStreamId()),
		SequenceNumber:   proto.Int32(msg.GetSequenceNumber()),
		DistinctId:       proto.String(msg.GetDistinctId()),
		SessionStartTime: msg.GetSessionStartTime(),
		StreamStartTime:  msg.GetStreamStartTime(),
		FirstEventTime:   msg.GetFirstEventTime(),
		LastEventTime:    msg.GetLastEventTime(),
		PageUrl:          proto.String(msg.GetPageUrl()),
		Platform:         msg.GetPlatform().Enum(),
		SdkVersion:       proto.String(msg.GetSdkVersion()),
		Trigger:          msg.GetTrigger().Enum(),
		RageClickCount:   proto.Int32(msg.GetRageClickCount()),
		DeadClickCount:   proto.Int32(msg.GetDeadClickCount()),
		SizeBytes:        proto.Int64(int64(len(data))),
		Counted:          proto.Bool(result == corerecordings.Counted),
		Bot:              proto.Bool(bot),
		ReceiveTime:      timestamppb.New(s.now()),
	}.Build()
	if err := s.pub.Publish(ctx, rec); err != nil {
		s.giveBack(ctx, p.ID, reserved, counted)
		return nil, fault(ctx, "failed to publish a recording chunk's index record", err, p.ID, connect.CodeUnavailable)
	}
	return connect.NewResponse(&sdkrecordingsv1.UploadRecordingChunkResponse{}), nil
}

// giveBack returns what an upload that then failed reserved: its bytes and, when
// it counted its session, the count. It runs even when the request's context has
// ended, and a failure only logs: the upload has already failed.
func (s *Server) giveBack(ctx context.Context, projectID string, bytes corerecordings.ByteReservation, counted *corerecordings.CountInput) {
	ctx = context.WithoutCancel(ctx)
	if err := s.limits.ReturnBytes(ctx, bytes); err != nil {
		slog.WarnContext(ctx, "failed to return a failed upload's bytes", slogx.Error(err), slog.String("project_id", projectID))
	}
	if counted == nil {
		return
	}
	if err := s.limits.Release(ctx, *counted); err != nil {
		slog.WarnContext(ctx, "failed to release a failed upload's count", slogx.Error(err), slog.String("project_id", projectID))
	}
}

// fault logs and records an error this handler detected, and answers with code: an
// outage of Redis, storage or NATS is Unavailable, so the SDK retries.
func fault(ctx context.Context, msg string, err error, projectID string, code connect.Code) error {
	slog.ErrorContext(ctx, msg, slogx.Error(err), slog.String("project_id", projectID))
	telemetry.RecordError(ctx, err)
	return connect.NewError(code, errors.New(msg))
}
