package profiles

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
	"github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1/profilesv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/slogx"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Server struct {
	profilesv1connect.UnimplementedProfilesServiceHandler
	service  *coreprofiles.Service
	insights *coreinsights.Service
}

// NewServer returns the handler over service. A list by funnel or by path asks
// insights whom the chart counts, and is refused without it.
func NewServer(service *coreprofiles.Service, insights *coreinsights.Service) *Server {
	if service == nil {
		panic("profiles: service is nil")
	}
	return &Server{
		service:  service,
		insights: insights,
	}
}

// Delete enqueues erasure of the data subject identified by profile id. The
// PostgreSQL profile is soft-deleted synchronously; the irreversible hard
// erasure (events, rollups, and the ClickHouse profile) is the erasure pass's,
// which pug cron erasure runs. Returns the request id for tracking.
func (s *Server) Delete(
	ctx context.Context,
	req *connect.Request[profilesv1.DeleteRequest],
) (*connect.Response[profilesv1.DeleteResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	profileID := req.Msg.GetId()
	requestID, status, err := s.service.RequestErasureByID(ctx, principal.Project.ID, profileID, requestedBy(principal))
	if err != nil {
		if errors.Is(err, coreprofiles.ErrProfileNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProfileNotFound, "profile not found", apperr.Resource("profile", profileID))
		}
		// Already logged + recorded at the service layer; only translate for the client.
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to delete profile"))
	}

	return connect.NewResponse(profilesv1.DeleteResponse_builder{
		RequestId: proto.String(requestID),
		Status:    complianceStatusToProto(status).Enum(),
	}.Build()), nil
}

// DeleteDataSubject enqueues erasure of the data subject identified by
// external_id. Unlike Delete, it succeeds even when no profile row exists, since
// events can be keyed directly by external_id.
func (s *Server) DeleteDataSubject(
	ctx context.Context,
	req *connect.Request[profilesv1.DeleteDataSubjectRequest],
) (*connect.Response[profilesv1.DeleteDataSubjectResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	externalID := req.Msg.GetExternalId()
	requestID, status, err := s.service.RequestErasureByExternalID(ctx, principal.Project.ID, externalID, requestedBy(principal))
	if err != nil {
		if errors.Is(err, coreprofiles.ErrProfileNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProfileNotFound, "profile not found", apperr.Resource("profile", externalID))
		}
		// Already logged + recorded at the service layer; only translate for the client.
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to erase data subject"))
	}

	return connect.NewResponse(profilesv1.DeleteDataSubjectResponse_builder{
		RequestId: proto.String(requestID),
		Status:    complianceStatusToProto(status).Enum(),
	}.Build()), nil
}

// GetDeletionRequest returns the status of an erasure request (the DSAR audit
// trail) so a controller can prove fulfilment.
func (s *Server) GetDeletionRequest(
	ctx context.Context,
	req *connect.Request[profilesv1.GetDeletionRequestRequest],
) (*connect.Response[profilesv1.GetDeletionRequestResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	requestID := req.Msg.GetRequestId()
	dr, err := s.service.GetDeletionRequest(ctx, principal.Project.ID, requestID)
	if err != nil {
		if errors.Is(err, coreprofiles.ErrDeletionRequestNotFound) {
			return nil, apperr.NotFound(apperr.ReasonDeletionRequestNotFound, "deletion request not found", apperr.Resource("deletion_request", requestID))
		}
		// Already logged + recorded at the service layer; only translate for the client.
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get deletion request"))
	}

	return connect.NewResponse(toDeletionRequestResponse(dr)), nil
}

// requestedBy returns the initiating customer id for accountability, or "" for
// API-key callers (Principal.Customer is nil on the API-key auth path).
func requestedBy(p *rpc.Principal) string {
	if p.Customer != nil {
		return p.Customer.ID
	}
	return ""
}

// complianceStatusToProto maps the service's ComplianceStatus to the wire enum.
func complianceStatusToProto(s coreprofiles.ComplianceStatus) profilesv1.ComplianceRequestStatus {
	switch s {
	case coreprofiles.ComplianceStatusPending:
		return profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PENDING
	case coreprofiles.ComplianceStatusProcessing:
		return profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_PROCESSING
	case coreprofiles.ComplianceStatusCompleted:
		return profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_COMPLETED
	case coreprofiles.ComplianceStatusFailed:
		return profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_FAILED
	default:
		return profilesv1.ComplianceRequestStatus_COMPLIANCE_REQUEST_STATUS_UNSPECIFIED
	}
}

func toDeletionRequestResponse(dr dbread.ComplianceRequest) *profilesv1.GetDeletionRequestResponse {
	resp := profilesv1.GetDeletionRequestResponse_builder{
		RequestId:        proto.String(dr.ID),
		Status:           complianceStatusToProto(coreprofiles.ComplianceStatus(dr.Status)).Enum(),
		EventsIdentified: proto.Int64(dr.EventsAffected),
		RequestedAt:      postgres.TimestamptzToTimestamp(dr.RequestedAt),
	}.Build()
	if dr.ExternalID.Valid {
		resp.SetExternalId(dr.ExternalID.String)
	}
	if dr.ProfileID.Valid {
		resp.SetProfileId(dr.ProfileID.String)
	}
	if dr.CompletedAt.Valid {
		resp.SetCompletedAt(postgres.TimestamptzToTimestamp(dr.CompletedAt))
	}
	if dr.Error.Valid {
		resp.SetError(dr.Error.String)
	}
	return resp
}

func (s *Server) Get(
	ctx context.Context,
	req *connect.Request[profilesv1.GetRequest],
) (*connect.Response[profilesv1.GetResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	pbProfile, err := s.getProfile(ctx, principal.Project.ID, req.Msg.GetId(), req.Msg.GetIncludeBots())
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(profilesv1.GetResponse_builder{
		Profile: pbProfile,
	}.Build()), nil
}

func (s *Server) GetByExternalId(
	ctx context.Context,
	req *connect.Request[profilesv1.GetByExternalIdRequest],
) (*connect.Response[profilesv1.GetByExternalIdResponse], error) {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return nil, err
	}

	pbProfile, err := s.getProfileByExternalID(ctx, principal.Project.ID, req.Msg.GetExternalId(), req.Msg.GetIncludeBots())
	if err != nil {
		return nil, err
	}

	return connect.NewResponse(profilesv1.GetByExternalIdResponse_builder{
		Profile: pbProfile,
	}.Build()), nil
}

// profileListSort maps the requested sort onto the reader's. UNSPECIFIED is
// create time, the order the list had before it took a sort.
func profileListSort(sort profilesv1.ProfileListSort) coreprofiles.ListSort {
	switch sort {
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_FIRST_SEEN:
		return coreprofiles.ListSortFirstSeen
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_SEEN:
		return coreprofiles.ListSortLastSeen
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_PASSIVE_EVENT:
		return coreprofiles.ListSortLastPassiveEvent
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_LAST_EVENT:
		return coreprofiles.ListSortLastEvent
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_PAGEVIEWS:
		return coreprofiles.ListSortPageviews
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_TOTAL_EVENTS:
		return coreprofiles.ListSortTotalEvents
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_SESSIONS:
		return coreprofiles.ListSortSessions
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_PROPERTY:
		return coreprofiles.ListSortProperty
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_EVENT:
		return coreprofiles.ListSortEventCount
	case profilesv1.ProfileListSort_PROFILE_LIST_SORT_CREATE_TIME:
		return coreprofiles.ListSortCreateTime
	default:
		return coreprofiles.ListSortCreateTime
	}
}

// profileListOrder maps the request onto the reader's order. An unset
// direction is descending, the only order the list had before it took one. The
// event sort is by the condition's measure, when it has one.
// It returns coreprofiles.ErrInvalidListOrder for an order the reader cannot
// serve, such as an auto property the activity summary does not carry.
func profileListOrder(msg *profilesv1.ListRequest) (coreprofiles.ListOrder, error) {
	order := coreprofiles.ListOrder{
		Sort:      profileListSort(msg.GetSort()),
		Ascending: msg.GetSortDirection() == profilesv1.ProfileListSortDirection_PROFILE_LIST_SORT_DIRECTION_ASCENDING,
	}
	if order.Sort == coreprofiles.ListSortEventCount && msg.GetEventCondition().HasMeasure() {
		order.Sort = coreprofiles.ListSortEventValue
	}
	if p := msg.GetSortProperty(); p != nil {
		order.Property = coreprofiles.ListProperty{Name: p.GetProperty(), Source: profileListPropertySource(p.GetSource())}
	}
	if err := order.Validate(); err != nil {
		return coreprofiles.ListOrder{}, err
	}
	return order, nil
}

// profileListPropertySource maps a sort property's source onto the reader's.
// A person carries neither an event's custom properties nor a session's pages,
// so those map to no source, which the reader refuses.
func profileListPropertySource(source commonv1.PropertySource) coreprofiles.PropertySource {
	switch source {
	case commonv1.PropertySource_PROPERTY_SOURCE_PROFILE:
		return coreprofiles.PropertySourceProfile
	case commonv1.PropertySource_PROPERTY_SOURCE_AUTO:
		return coreprofiles.PropertySourceAuto
	case commonv1.PropertySource_PROPERTY_SOURCE_CUSTOM,
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_ENTRY,
		commonv1.PropertySource_PROPERTY_SOURCE_SESSION_EXIT:
		return ""
	default:
		return ""
	}
}

// pageSize is the size of each page List streams when the request sets no
// page_size.
const pageSize = 100

func (s *Server) List(
	ctx context.Context,
	req *connect.Request[profilesv1.ListRequest],
	stream *connect.ServerStream[profilesv1.ListResponse],
) error {
	principal, err := rpc.MustGetPrincipalWithProject(ctx)
	if err != nil {
		return err
	}

	msg, err := s.fillIn(ctx, principal.Project.ID, req.Msg)
	if err != nil {
		return rpc.InsightErr(err)
	}
	order, err := profileListOrder(msg)
	if err != nil {
		return apperr.Invalid(apperr.ReasonInvalidProfileSort, "unsupported sort property")
	}
	if err := checkConditionSize(msg); err != nil {
		return apperr.Invalid(apperr.ReasonInvalidProfileFilter, err.Error())
	}
	condition, err := conditionDigest(msg)
	if err != nil {
		slog.ErrorContext(ctx, "failed digesting a list's condition", slogx.Error(err))
		telemetry.RecordError(ctx, err)
		return connect.NewError(connect.CodeInternal, errors.New("failed to list profiles"))
	}
	var after *coreprofiles.ListKey

	if token := msg.GetPageToken(); token != "" {
		cursor, err := decodeProfileListCursor(token)
		if err != nil {
			return apperr.Invalid(apperr.ReasonInvalidPageToken, "invalid page token")
		}
		// The seek values are keys in the order the token was issued under;
		// seeking another order on them would skip or repeat people.
		if cursor.Order != order {
			return apperr.Invalid(apperr.ReasonInvalidPageToken,
				"page token was issued for a different sort; restart from an empty token to change it")
		}
		if cursor.Condition != condition {
			return apperr.Invalid(apperr.ReasonInvalidPageToken,
				"page token was issued for a different event_condition, funnel_condition or path_condition; restart from an empty token to change it")
		}
		after = &cursor.Key
	}

	chFilterCond, err := buildProfileFilterCondition(msg.GetFilterGroups(), msg.GetFilterGroupsOperator())
	if err != nil {
		return apperr.Invalid(apperr.ReasonInvalidProfileFilter, "invalid filters")
	}
	listEvent, err := buildListEvent(msg.GetEventCondition(), principal.Project.ID)
	if err != nil {
		return apperr.Invalid(apperr.ReasonInvalidProfileFilter, "invalid event_condition")
	}
	listInsight, err := s.buildListInsight(msg, principal.Project.ID)
	if err != nil {
		if msg.HasPathCondition() {
			return apperr.Invalid(apperr.ReasonInvalidProfileFilter, "invalid path_condition")
		}
		return apperr.Invalid(apperr.ReasonInvalidProfileFilter, "invalid funnel_condition")
	}
	if s.service == nil {
		return connect.NewError(connect.CodeInternal, errors.New("profiles list is unavailable"))
	}

	// A page_size asks for one page: List sends it and ends the stream, so no
	// query runs for a page nobody reads. Its cap is the proto rule's.
	size := int32(pageSize)
	onePage := msg.GetPageSize() > 0
	if onePage {
		size = msg.GetPageSize()
	}

	includeBots := msg.GetIncludeBots() || chartOf(msg).GetSpec().GetIncludeBots()
	for {
		if err := ctx.Err(); err != nil {
			return rpc.ConnectCtxErr(err)
		}

		first := after == nil
		chProfiles, counts, err := s.readPage(ctx, coreprofiles.ListParams{
			ProjectID:   principal.Project.ID,
			PageSize:    size + 1,
			Filter:      chFilterCond,
			Event:       listEvent,
			Insight:     listInsight,
			IncludeBots: includeBots,
			Order:       order,
			After:       after,
		})
		if err != nil && (listEvent != nil || listInsight != nil) {
			// The service or its reader logged it.
			return rpc.InsightErr(err)
		}
		if err != nil {
			// The cursor's key stays out of the log: a property key is a
			// person's value, which can be personal data.
			var cursorID string
			if after != nil {
				cursorID = after.ID
			}
			slog.ErrorContext(ctx, "failed listing profiles",
				slogx.Error(err),
				slog.String("project_id", principal.Project.ID),
				slog.String("sort", string(order.Sort)),
				slog.Bool("ascending", order.Ascending),
				slog.String("sort_property", order.Property.Name),
				slog.Bool("has_cursor", after != nil),
				slog.String("cursor_id", cursorID))
			telemetry.RecordError(ctx, err)
			return connect.NewError(connect.CodeInternal, errors.New("failed to list profiles"))
		}

		page, err := buildProfilePage(ctx, chProfiles, int(size))
		if err != nil {
			return err
		}
		// An insight's counts are sent even when there is nobody to list.
		if page.isEmpty() && counts == nil {
			break
		}
		last := page.last
		after = &last

		nextPageToken := ""
		if page.hasNextPage {
			nextPageToken, err = profileListCursor{Order: order, Condition: condition, Key: last}.encode()
			if err != nil {
				slog.ErrorContext(ctx, "failed encoding page token", slogx.Error(err))
				telemetry.RecordError(ctx, err)
				return connect.NewError(connect.CodeInternal, errors.New("failed to list profiles"))
			}
		}

		listResp := profilesv1.ListResponse_builder{Profiles: page.profiles}.Build()
		setCounts(listResp, msg, counts)
		if nextPageToken != "" {
			listResp.SetNextPageToken(nextPageToken)
		}
		if first {
			passive, err := s.service.HasPassiveEvents(ctx, principal.Project.ID, includeBots)
			if err != nil {
				slog.ErrorContext(ctx, "failed looking for passive events", slogx.Error(err),
					slog.String("project_id", principal.Project.ID))
				telemetry.RecordError(ctx, err)
				return connect.NewError(connect.CodeInternal, errors.New("failed to list profiles"))
			}
			listResp.SetHasPassiveEvents(passive)
		}
		if err := stream.Send(listResp); err != nil {
			slog.ErrorContext(ctx, "failed sending profile stream", slogx.Error(err),
				slog.String("project_id", principal.Project.ID))
			telemetry.RecordError(ctx, err)
			return connect.NewError(connect.CodeInternal, errors.New("failed to stream profiles"))
		}

		if onePage || !page.hasNextPage {
			break
		}
	}

	return nil
}

type profilePage struct {
	profiles    []*profilesv1.Profile
	hasNextPage bool
	// last is the key of the page's last person, which the next page seeks past.
	last coreprofiles.ListKey
}

func (p profilePage) isEmpty() bool {
	return len(p.profiles) == 0
}

// buildProfilePage keeps the first size of profiles as the page. The query reads
// one more than that, so a longer list means there is a next page.
func buildProfilePage(ctx context.Context, profiles []coreprofiles.ListedProfile, size int) (profilePage, error) {
	if len(profiles) == 0 {
		return profilePage{}, nil
	}

	hasNextPage := len(profiles) > size
	pageProfiles := profiles
	if hasNextPage {
		pageProfiles = profiles[:size]
	}

	out := make([]*profilesv1.Profile, 0, len(pageProfiles))
	for _, p := range pageProfiles {
		pbProfile, err := convertProfile(p.Profile)
		if err != nil {
			slog.ErrorContext(ctx, "failed converting profile", slogx.Error(err), slog.String("profile_id", p.ID))
			telemetry.RecordError(ctx, err)
			return profilePage{}, connect.NewError(connect.CodeInternal, errors.New("failed to convert profile data"))
		}
		if p.Event != nil {
			pbProfile.SetEventSummary(profilesv1.ProfileEventSummary_builder{
				Count: proto.Int64(p.Event.Count),
				Value: p.Event.Value,
			}.Build())
		}
		// A funnel that counts people has no values.
		if p.Funnel != nil && len(p.Funnel.Values) > 0 {
			pbProfile.SetFunnelSummary(profilesv1.ProfileFunnelSummary_builder{
				Count:  proto.Int64(p.Funnel.Count),
				Values: p.Funnel.Values,
			}.Build())
		}
		out = append(out, pbProfile)
	}

	return profilePage{
		profiles:    out,
		hasNextPage: hasNextPage,
		last:        pageProfiles[len(pageProfiles)-1].Key,
	}, nil
}

func (s *Server) getProfile(ctx context.Context, projectID, id string, includeBots bool) (*profilesv1.Profile, error) {
	if s.service == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("profiles read is unavailable"))
	}
	profile, err := s.service.GetByID(ctx, projectID, id, includeBots)
	if err != nil {
		if errors.Is(err, coreprofiles.ErrProfileNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProfileNotFound, "profile not found", apperr.Resource("profile", id))
		}
		slog.ErrorContext(ctx, "failed reading profile from clickhouse", slogx.Error(err), slog.String("profile_id", id))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get profile"))
	}
	pbProfile, err := convertProfile(profile)
	if err != nil {
		slog.ErrorContext(ctx, "failed converting profile", slogx.Error(err), slog.String("profile_id", id))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to convert profile data"))
	}
	return pbProfile, nil
}

func (s *Server) getProfileByExternalID(ctx context.Context, projectID, externalID string, includeBots bool) (*profilesv1.Profile, error) {
	if s.service == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("profiles read is unavailable"))
	}
	profile, err := s.service.GetByExternalID(ctx, projectID, externalID, includeBots)
	if err != nil {
		if errors.Is(err, coreprofiles.ErrProfileNotFound) {
			return nil, apperr.NotFound(apperr.ReasonProfileNotFound, "profile not found", apperr.Resource("profile", externalID))
		}
		slog.ErrorContext(ctx, "failed reading profile by external ID from clickhouse", slogx.Error(err), slog.String("external_id", externalID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to get profile"))
	}
	pbProfile, err := convertProfile(profile)
	if err != nil {
		slog.ErrorContext(ctx, "failed converting profile", slogx.Error(err), slog.String("external_id", externalID))
		telemetry.RecordError(ctx, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to convert profile data"))
	}
	return pbProfile, nil
}

func convertProfile(p coreprofiles.Profile) (*profilesv1.Profile, error) {
	propertiesMap := p.Properties
	if propertiesMap == nil {
		propertiesMap = make(map[string]any)
	}
	properties, err := structpb.NewStruct(propertiesMap)
	if err != nil {
		return nil, err
	}

	return profilesv1.Profile_builder{
		CreateTime: timestamppb.New(p.CreateTime),
		ExternalId: proto.String(p.ExternalID),
		Id:         proto.String(p.ID),
		Properties: properties,
		ProjectId:  proto.String(p.ProjectID),
		UpdateTime: timestamppb.New(p.UpdateTime),
		Activity:   convertActivitySummary(p.Activity),
	}.Build(), nil
}

func convertActivitySummary(a *coreprofiles.ProfileActivitySummary) *profilesv1.ProfileActivitySummary {
	if a == nil {
		return nil
	}
	out := profilesv1.ProfileActivitySummary_builder{
		FirstSeen:      timestamppb.New(a.FirstSeen),
		TotalEvents:    proto.Int64(a.TotalEvents),
		Pageviews:      proto.Int64(a.Pageviews),
		Sessions:       proto.Int64(a.Sessions),
		Browser:        proto.String(a.Browser),
		BrowserVersion: proto.String(a.BrowserVersion),
		Os:             proto.String(a.OS),
		OsVersion:      proto.String(a.OSVersion),
		Device:         proto.String(a.Device),
		Country:        proto.String(a.Country),
		Region:         proto.String(a.Region),
		City:           proto.String(a.City),
		Bot:            proto.Bool(a.Bot),
	}.Build()
	if !a.LastSeen.IsZero() {
		out.SetLastSeen(timestamppb.New(a.LastSeen))
	}
	if !a.LastPassiveEvent.IsZero() {
		out.SetLastPassiveEventTime(timestamppb.New(a.LastPassiveEvent))
	}
	return out
}
