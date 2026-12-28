package projects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	"github.com/pug-sh/pug/internal/core/projects"
	"github.com/pug-sh/pug/internal/core/recordings"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	projectsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/projects/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/pug-sh/pug/internal/tzx"
)

// Authorization (org-role gating) is enforced centrally by
// rpc.AuthzInterceptor from the permission registry, before any handler runs:
// project lifecycle writes are admin-only, and Get and BatchGet serve every
// role, viewers included. Create additionally has a race-safe admin check in
// its CTE.
type server struct {
	service *projects.Service
}

func NewServer(service *projects.Service) *server {
	return &server{service: service}
}

// Get returns the project specified by x-project-id header.
func (s *server) Get(
	ctx context.Context,
	_ *connect.Request[projectsv1.GetRequest],
) (*connect.Response[projectsv1.GetResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	msg, err := projectMsg(ctx, roToRPCMsg, *principal.Project)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(projectsv1.GetResponse_builder{Project: msg}.Build()), nil
}

// BatchGet returns all projects for the given org.
func (s *server) BatchGet(
	ctx context.Context,
	req *connect.Request[projectsv1.BatchGetRequest],
) (*connect.Response[projectsv1.BatchGetResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	orgID := req.Msg.GetOrgId()
	projectsData, err := s.service.GetProjectsByOrgID(ctx, orgID)
	if err != nil {
		slog.ErrorContext(ctx, "failed reading from db", slogx.Error(err), slog.String("org_id", orgID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	result := make([]*projectsv1.Project, 0, len(projectsData))
	for _, p := range projectsData {
		msg, err := projectMsg(ctx, roToRPCMsg, p)
		if err != nil {
			return nil, err
		}
		result = append(result, msg)
	}

	return connect.NewResponse(projectsv1.BatchGetResponse_builder{Projects: result}.Build()), nil
}

// Create creates a new project in the given org.
func (s *server) Create(
	ctx context.Context,
	req *connect.Request[projectsv1.CreateRequest],
) (*connect.Response[projectsv1.CreateResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithCustomer(ctx)
	if err != nil {
		return nil, err
	}

	projectData, err := s.service.CreateProjectAsAdmin(ctx, req.Msg.GetOrgId(), principal.Customer.ID, req.Msg.GetDisplayName(), req.Msg.GetReportingTimezone())
	if err != nil {
		if errors.Is(err, projects.ErrAdminRequired) {
			return nil, apperr.PermissionDenied(apperr.ReasonOrgAdminRequired, "admin role required")
		}
		if errors.Is(err, projects.ErrProjectNameTaken) {
			return nil, apperr.AlreadyExists(apperr.ReasonProjectNameTaken, "a project with this name already exists")
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	msg, err := projectMsg(ctx, wToRPCMsg, projectData)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(projectsv1.CreateResponse_builder{Project: msg}.Build()), nil
}

// ListApiKeys returns the API keys of the project specified by the x-project-id
// header. Public keys are returned in full; a private key is only ever a mask.
func (s *server) ListApiKeys(
	ctx context.Context,
	_ *connect.Request[projectsv1.ListApiKeysRequest],
) (*connect.Response[projectsv1.ListApiKeysResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	keys, err := s.service.ListApiKeys(ctx, principal.Project.ID)
	if err != nil {
		slog.ErrorContext(ctx, "failed listing api keys", slogx.Error(err), slog.String("project_id", principal.Project.ID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	result := make([]*projectsv1.ApiKey, 0, len(keys))
	for _, k := range keys {
		result = append(result, apiKeyToRPCMsg(k))
	}

	return connect.NewResponse(projectsv1.ListApiKeysResponse_builder{ApiKeys: result}.Build()), nil
}

// CreateApiKey mints a key for the project specified by the x-project-id header.
// The response carries the key in full; for a private key that is the only time
// it exists outside the caller, since only its digest is stored.
func (s *server) CreateApiKey(
	ctx context.Context,
	req *connect.Request[projectsv1.CreateApiKeyRequest],
) (*connect.Response[projectsv1.CreateApiKeyResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	kind, ok := kindFromRPCEnum(req.Msg.GetKind())
	if !ok {
		// Unreachable: the request is protovalidated defined_only + not_in [0].
		// Reaching this means a new enum value shipped without a mapping.
		err := fmt.Errorf("unmapped api key kind %v", req.Msg.GetKind())
		slog.ErrorContext(ctx, "failed to map api key kind", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	created, err := s.service.CreateApiKey(ctx, principal.Project.ID, kind, req.Msg.GetDisplayName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(projectsv1.CreateApiKeyResponse_builder{
		ApiKey: createdApiKeyToRPCMsg(created.Key),
		Key:    proto.String(created.RawKey),
	}.Build()), nil
}

// DeleteApiKey revokes a key of the project specified by the x-project-id header.
// It takes effect immediately; the project keeps working through its other keys.
func (s *server) DeleteApiKey(
	ctx context.Context,
	req *connect.Request[projectsv1.DeleteApiKeyRequest],
) (*connect.Response[projectsv1.DeleteApiKeyResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.service.DeleteApiKey(ctx, principal.Project.ID, req.Msg.GetId()); err != nil {
		if errors.Is(err, projects.ErrApiKeyNotFound) {
			return nil, apperr.NotFound(apperr.ReasonApiKeyNotFound, "API key not found", apperr.Resource("api_key", req.Msg.GetId()))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(&projectsv1.DeleteApiKeyResponse{}), nil
}

// Delete hides the project specified by x-project-id header, revokes its keys and
// queues its data for erasure.
func (s *server) Delete(
	ctx context.Context,
	_ *connect.Request[projectsv1.DeleteRequest],
) (*connect.Response[projectsv1.DeleteResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := rpc.MustGetPrincipalWithCustomer(ctx); err != nil {
		return nil, err
	}
	project := principal.Project

	if err := s.service.DeleteProject(ctx, project.OrgID, project.ID, "customer "+principal.Customer.ID); err != nil {
		if errors.Is(err, projects.ErrProjectNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProjectNotFound, "project not found", apperr.Resource("project", project.ID))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(&projectsv1.DeleteResponse{}), nil
}

// UpdateMeta partially updates the editable metadata (display name, reporting
// timezone, default theme and recording settings) of the project specified by the
// x-project-id header.
// An omitted field is left unchanged; a present reporting_timezone of "" resets it
// to UTC, and a present default_theme of "" clears it.
func (s *server) UpdateMeta(
	ctx context.Context,
	req *connect.Request[projectsv1.UpdateMetaRequest],
) (*connect.Response[projectsv1.UpdateMetaResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	// Partial update: each field is presence-tracked (edition 2023). A nil pointer
	// means "leave unchanged": NewNullableText emits SQL NULL and the query's
	// coalesce(...) preserves the stored value. reporting_timezone is validated and
	// normalized only when the client actually sent it; a present "" resets to UTC.
	var tz *string
	if req.Msg.HasReportingTimezone() {
		if err := tzx.Validate(req.Msg.GetReportingTimezone()); err != nil {
			return nil, apperr.Invalid(apperr.ReasonInvalidTimezone,
				fmt.Sprintf("invalid timezone %q", req.Msg.GetReportingTimezone()))
		}
		n := tzx.Normalize(req.Msg.GetReportingTimezone())
		tz = &n
	}

	wParams := dbwrite.UpdateProjectMetaParams{
		OrgID:             principal.Project.OrgID,
		ID:                principal.Project.ID,
		DisplayName:       postgres.NewNullableText(proto.ValueOrNil(req.Msg.HasDisplayName(), req.Msg.GetDisplayName)),
		ReportingTimezone: postgres.NewNullableText(tz),
		DefaultTheme:      postgres.NewNullableText(proto.ValueOrNil(req.Msg.HasDefaultTheme(), req.Msg.GetDefaultTheme)),
	}
	// The recording settings replace each other whole: a present message writes every
	// column, its falses and zeros included, and an absent one writes none. A message
	// with no cap leaves the project uncapped.
	if rec := req.Msg.GetRecording(); rec != nil {
		wParams.RecordingEnabled = pgtype.Bool{Bool: rec.GetEnabled(), Valid: true}
		wParams.RecordingShare = pgtype.Float8{Float64: rec.GetShare(), Valid: true}
		// Validated 0 to 600 s; the column holds whole milliseconds.
		wParams.RecordingMinDurationMs = pgtype.Int4{Int32: int32(rec.GetMinDuration().AsDuration().Milliseconds()), Valid: true}
		wParams.RecordingCapped = pgtype.Bool{Bool: rec.HasMonthlyCap(), Valid: true}
		wParams.RecordingMonthlyCap = pgtype.Int8{Int64: rec.GetMonthlyCap(), Valid: rec.HasMonthlyCap()}
		wParams.RecordingMaskAllText = pgtype.Bool{Bool: rec.GetMaskAllText(), Valid: true}
		wParams.RecordingTriggers = recordings.EncodeTriggers(rec.GetTriggers())
	}
	projectData, err := s.service.UpdateProjectMeta(ctx, wParams)
	if err != nil {
		if errors.Is(err, projects.ErrProjectNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProjectNotFound, "project not found", apperr.Resource("project", wParams.ID))
		}
		if errors.Is(err, projects.ErrProjectNameTaken) {
			return nil, apperr.AlreadyExists(apperr.ReasonProjectNameTaken, "a project with this name already exists")
		}
		slog.ErrorContext(ctx, "failed to update project meta", slogx.Error(err), slog.String("project_id", wParams.ID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	msg, err := projectMsg(ctx, wToRPCMsg, projectData)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(projectsv1.UpdateMetaResponse_builder{Project: msg}.Build()), nil
}

// UpdateFCMServiceJSON updates the FCM service JSON for the project specified by x-project-id header.
func (s *server) UpdateFCMServiceJSON(
	ctx context.Context,
	req *connect.Request[projectsv1.UpdateFCMServiceJSONRequest],
) (*connect.Response[projectsv1.UpdateFCMServiceJSONResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	wParams := dbwrite.UpdateFCMServiceJSONParams{
		OrgID:          principal.Project.OrgID,
		FcmServiceJson: postgres.NewText(req.Msg.GetFcmServiceJson()),
		ID:             principal.Project.ID,
	}
	if _, err := s.service.UpdateFCMServiceJSON(ctx, wParams); err != nil {
		if errors.Is(err, projects.ErrProjectNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProjectNotFound, "project not found", apperr.Resource("project", wParams.ID))
		}
		slog.ErrorContext(ctx, "failed to update project FCM service JSON", slogx.Error(err), slog.String("project_id", wParams.ID), slog.String("org_id", wParams.OrgID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	return connect.NewResponse(&projectsv1.UpdateFCMServiceJSONResponse{}), nil
}

// projectMsg converts a project with toMsg, and logs, records and answers Internal
// for a row it can't convert.
func projectMsg[P any](ctx context.Context, toMsg func(P) (*projectsv1.Project, error), p P) (*projectsv1.Project, error) {
	msg, err := toMsg(p)
	if err != nil {
		slog.ErrorContext(ctx, "failed to read a project", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return msg, nil
}
