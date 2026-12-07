package audiences

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"

	"github.com/pug-sh/pug/internal/app/server/rpc"
	"github.com/pug-sh/pug/internal/apperr"
	coreaudiences "github.com/pug-sh/pug/internal/core/audiences"
	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	audiencesv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1"
	"github.com/pug-sh/pug/internal/gen/proto/dashboard/audiences/v1/audiencesv1connect"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/pug-sh/pug/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestPreviewRequiresProject(t *testing.T) {
	server := NewServer(nil)
	_, err := server.Preview(t.Context(), connect.NewRequest(&audiencesv1.PreviewRequest{}))
	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Code() != connect.CodeUnauthenticated {
		t.Fatalf("Preview without principal: %v", err)
	}
}

func TestAudienceErrors(t *testing.T) {
	cases := []struct {
		err  error
		code connect.Code
	}{
		{coreaudiences.ErrNotFound, connect.CodeNotFound},
		{coreaudiences.ErrChanged, connect.CodeFailedPrecondition},
		{coreaudiences.ErrInvalidRules, connect.CodeInvalidArgument},
		{coreaudiences.ErrInvalidName, connect.CodeInvalidArgument},
	}
	for _, tc := range cases {
		var appErr *apperr.Error
		if err := audienceError(t.Context(), tc.err); !errors.As(err, &appErr) || appErr.Code() != tc.code {
			t.Errorf("audienceError(%v) = %v, want %v", tc.err, err, tc.code)
		}
	}
}

func TestAudienceRequestsRequireIDsAndRevision(t *testing.T) {
	for _, msg := range []proto.Message{
		&audiencesv1.GetRequest{},
		&audiencesv1.DeleteRequest{},
	} {
		if err := protovalidate.Validate(msg); err == nil {
			t.Errorf("%T accepts a missing audience ID", msg)
		}
	}

	err := protovalidate.Validate(audiencesv1.UpdateRequest_builder{
		Id:   proto.String("0123456789abcdefghij"),
		Name: proto.String("Trial users"),
	}.Build())
	var validationErr *protovalidate.ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("Update validation error = %v", err)
	}
	for _, violation := range validationErr.Violations {
		for _, element := range violation.Proto.GetField().GetElements() {
			if element.GetFieldName() == "revision" {
				return
			}
		}
	}
	t.Errorf("Update accepts a missing revision: %v", err)
}

func TestSavedAudienceLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("requires Postgres and ClickHouse")
	}
	ctx := t.Context()
	pg := testutil.SetupPostgres(t).PgW
	ch := testutil.SetupClickHouse(t).Conn
	orgID, projectID := xid.New().String(), xid.New().String()
	if _, err := pg.Exec(ctx, "insert into orgs (id, display_name) values ($1, 'org')", orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(ctx, "insert into projects (id, org_id, display_name) values ($1, $2, 'project')", projectID, orgID); err != nil {
		t.Fatal(err)
	}
	profileID := xid.New().String()
	if err := ch.Exec(ctx, "INSERT INTO profiles (project_id, id, external_id, properties) VALUES (?, ?, ?, ?)",
		projectID, profileID, "maya", `{"plan":"pro"}`); err != nil {
		t.Fatal(err)
	}

	path, handler := audiencesv1connect.NewAudiencesServiceHandler(
		NewServer(coreaudiences.NewService(pg, ch)),
		connect.WithInterceptors(rpc.ErrorInterceptor(), validate.NewInterceptor(validate.WithoutErrorDetails())),
	)
	auth := authn.NewMiddleware(func(context.Context, *http.Request) (any, error) {
		return &rpc.Principal{Project: &dbread.Project{ID: projectID}}, nil
	})
	mux := http.NewServeMux()
	mux.Handle(path, auth.Wrap(handler))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := audiencesv1connect.NewAudiencesServiceClient(server.Client(), server.URL)

	planIs := func(plan string) *audiencesv1.AudienceRuleSet {
		return audiencesv1.AudienceRuleSet_builder{Groups: []*audiencesv1.AudienceRuleGroup{
			audiencesv1.AudienceRuleGroup_builder{Rules: []*audiencesv1.AudienceRule{
				audiencesv1.AudienceRule_builder{ProfileTrait: commonv1.PropertyFilter_builder{
					Property: proto.String("plan"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_EQUALS.Enum(),
					Value:    proto.String(plan),
				}.Build()}.Build(),
			}}.Build(),
		}}.Build()
	}
	freeRules := planIs("free")
	created, err := client.Create(ctx, connect.NewRequest(audiencesv1.CreateRequest_builder{
		Name: proto.String("  Free users  "), RuleSet: freeRules,
	}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	id := created.Msg.GetAudience().GetId()
	if id == "" || created.Msg.GetAudience().GetRevision() != 1 {
		t.Fatalf("create = %v, want an ID and revision 1", created.Msg)
	}
	get := connect.NewRequest(audiencesv1.GetRequest_builder{Id: proto.String(id)}.Build())
	loaded, err := client.Get(ctx, get)
	if err != nil {
		t.Fatal(err)
	}
	if audience := loaded.Msg.GetAudience(); audience.GetName() != "Free users" || !proto.Equal(audience.GetRuleSet(), freeRules) {
		t.Fatalf("get = %v, want the trimmed name and free-plan rule", audience)
	}

	update := audiencesv1.UpdateRequest_builder{
		Id: proto.String(id), Revision: proto.Int32(1), Name: proto.String("Pro users"), RuleSet: planIs("pro"),
	}.Build()
	updated, err := client.Update(ctx, connect.NewRequest(update))
	if err != nil {
		t.Fatal(err)
	}
	if updated.Msg.GetAudience().GetRevision() != 2 {
		t.Fatalf("update = %v, want revision 2", updated.Msg)
	}
	if _, err := client.Update(ctx, connect.NewRequest(update)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale update = %v, want failed precondition", err)
	}
	listed, err := client.List(ctx, connect.NewRequest(&audiencesv1.ListRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if rows := listed.Msg.GetAudiences(); len(rows) != 1 || rows[0].GetId() != id || rows[0].GetName() != "Pro users" {
		t.Fatalf("list = %v, want the updated audience", listed.Msg)
	}

	saved, err := client.Preview(ctx, connect.NewRequest(audiencesv1.PreviewRequest_builder{
		AudienceId: proto.String(id),
	}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Msg.GetCount() != 1 || !slices.Equal(saved.Msg.GetProfileIds(), []string{profileID}) || saved.Msg.GetEvaluationTime() == nil {
		t.Fatalf("saved preview = %v, want the matching pro profile and evaluation time", saved.Msg)
	}
	draft, err := client.Preview(ctx, connect.NewRequest(audiencesv1.PreviewRequest_builder{
		RuleSet: freeRules,
	}.Build()))
	if err != nil {
		t.Fatal(err)
	}
	if draft.Msg.GetCount() != 0 || len(draft.Msg.GetProfileIds()) != 0 {
		t.Fatalf("draft preview = %v, want no matching profiles", draft.Msg)
	}

	if _, err := client.Delete(ctx, connect.NewRequest(audiencesv1.DeleteRequest_builder{Id: proto.String(id)}.Build())); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(ctx, connect.NewRequest(get.Msg)); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("get after delete = %v, want not found", err)
	}
}
