package devices

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/deps/nats"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	devicesv1 "github.com/pug-sh/pug/internal/gen/proto/sdk/devices/v1"
	"github.com/pug-sh/pug/internal/slogx"
	"google.golang.org/protobuf/proto"
)

type Server struct {
	producer jetstream.JetStream
}

func NewServer(js jetstream.JetStream) *Server {
	return &Server{
		producer: js,
	}
}

func (s *Server) Subscribe(
	ctx context.Context,
	req *connect.Request[devicesv1.SubscribeRequest],
) (*connect.Response[devicesv1.SubscribeResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	msg := devicesv1.DeviceOperationMessage_builder{
		DeviceId:  proto.String(req.Msg.GetDeviceId()),
		ProjectId: proto.String(principal.Project.ID),
		Subscribe: devicesv1.SubscribePayload_builder{
			Platform:          proto.String(req.Msg.GetPlatform()),
			ProfileExternalId: proto.String(req.Msg.GetProfileExternalId()),
			ProfileId:         proto.String(req.Msg.GetProfileId()),
			Token:             proto.String(req.Msg.GetToken()),
			Properties:        req.Msg.GetProperties(),
		}.Build(),
	}.Build()

	data, err := proto.Marshal(msg)
	if err != nil {
		slog.ErrorContext(ctx, "failed to marshal subscribe message", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to process request"))
	}

	if _, err = s.producer.Publish(ctx, nats.DeviceOpsSubject, data); err != nil {
		slog.ErrorContext(ctx, "failed to publish subscribe operation to NATS", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to process request"))
	}

	return connect.NewResponse(&devicesv1.SubscribeResponse{}), nil
}

func (s *Server) UpdateStatus(
	ctx context.Context,
	req *connect.Request[devicesv1.UpdateStatusRequest],
) (*connect.Response[devicesv1.UpdateStatusResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	msg := devicesv1.DeviceOperationMessage_builder{
		DeviceId:  proto.String(req.Msg.GetId()),
		ProjectId: proto.String(principal.Project.ID),
		UpdateStatus: devicesv1.UpdateStatusPayload_builder{
			Status: proto.String(req.Msg.GetStatus()),
		}.Build(),
	}.Build()

	data, err := proto.Marshal(msg)
	if err != nil {
		slog.ErrorContext(ctx, "failed to marshal device operation message", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to process request"))
	}

	if _, err = s.producer.Publish(ctx, nats.DeviceOpsSubject, data); err != nil {
		slog.ErrorContext(ctx, "failed to publish device operation to NATS", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to process request"))
	}

	return connect.NewResponse(&devicesv1.UpdateStatusResponse{}), nil
}

func (s *Server) UpdateToken(
	ctx context.Context,
	req *connect.Request[devicesv1.UpdateTokenRequest],
) (*connect.Response[devicesv1.UpdateTokenResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	msg := devicesv1.DeviceOperationMessage_builder{
		DeviceId:  proto.String(req.Msg.GetId()),
		ProjectId: proto.String(principal.Project.ID),
		UpdateToken: devicesv1.UpdateTokenPayload_builder{
			Token: proto.String(req.Msg.GetToken()),
		}.Build(),
	}.Build()

	data, err := proto.Marshal(msg)
	if err != nil {
		slog.ErrorContext(ctx, "failed to marshal device operation message", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to process request"))
	}

	if _, err = s.producer.Publish(ctx, nats.DeviceOpsSubject, data); err != nil {
		slog.ErrorContext(ctx, "failed to publish device operation to NATS", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to process request"))
	}

	return connect.NewResponse(&devicesv1.UpdateTokenResponse{}), nil
}
