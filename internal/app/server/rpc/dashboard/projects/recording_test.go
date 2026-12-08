package projects

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	projectsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/projects/v1"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

// newRecordingProject creates a project through the handler and returns a context
// acting as its org admin, and the project as Create read it back from the row.
func newRecordingProject(t *testing.T) (*server, context.Context, *projectsv1.Project) {
	t.Helper()
	srv, customer, orgID := newIntegrationServer(t)
	ctx := context.Background()
	created, err := srv.Create(ctxWithCustomer(ctx, customer), connect.NewRequest(projectsv1.CreateRequest_builder{
		OrgId:       proto.String(orgID),
		DisplayName: proto.String("replay project"),
	}.Build()))
	require.NoError(t, err)
	p := created.Msg.GetProject()
	return srv, ctxWithCustomerProject(ctx, customer, dbread.Project{ID: p.GetId(), OrgID: orgID}), p
}

func on() *projectsv1.RecordingSettings {
	return projectsv1.RecordingSettings_builder{
		Enabled:       proto.Bool(true),
		Share:         proto.Float64(0.5),
		MinDurationMs: proto.Int32(5000),
		MonthlyCap:    proto.Int64(1000),
		MaskAllText:   proto.Bool(true),
		Triggers: commonv1.RecordingTriggers_builder{
			RageClicks: proto.Bool(true),
			EventNames: []string{"checkout_started"},
		}.Build(),
	}.Build()
}

func TestNewProjectHasRecordingDefaults(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	_, _, created := newRecordingProject(t)

	rec := created.GetRecording() // Create returns the stored row, so these are the column defaults
	require.False(t, rec.GetEnabled())
	require.InDelta(t, 0.1, rec.GetShare(), 1e-9)
	require.Equal(t, int32(10000), rec.GetMinDurationMs())
	require.Equal(t, int64(5000), rec.GetMonthlyCap())
	require.False(t, rec.GetMaskAllText())
	require.False(t, rec.GetTriggers().GetRageClicks())
	require.Empty(t, rec.GetTriggers().GetEventNames())
}

func TestUpdateMetaRecordingReplacesWhole(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, ctx, _ := newRecordingProject(t)

	first, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: on()}.Build()))
	require.NoError(t, err)
	require.True(t, first.Msg.GetProject().GetRecording().GetEnabled()) // so the "off" below can't pass vacuously
	require.Equal(t, int64(1000), first.Msg.GetProject().GetRecording().GetMonthlyCap())

	off := projectsv1.RecordingSettings_builder{
		Enabled:       proto.Bool(false),
		Share:         proto.Float64(0),
		MinDurationMs: proto.Int32(0),
		MonthlyCap:    proto.Int64(0),
		MaskAllText:   proto.Bool(false),
	}.Build()
	resp, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: off}.Build()))
	require.NoError(t, err)

	rec := resp.Msg.GetProject().GetRecording()
	require.False(t, rec.GetEnabled())
	require.Zero(t, rec.GetShare()) // an explicit 0 is stored, not read as "unchanged"
	require.Zero(t, rec.GetMinDurationMs())
	require.Zero(t, rec.GetMonthlyCap())
	require.False(t, rec.GetMaskAllText())
	require.False(t, rec.GetTriggers().GetRageClicks()) // the whole message replaced the triggers too
	require.Empty(t, rec.GetTriggers().GetEventNames())
}

func TestUpdateMetaWithoutRecordingKeepsIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, ctx, _ := newRecordingProject(t)

	_, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: on()}.Build()))
	require.NoError(t, err)
	resp, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{DisplayName: proto.String("renamed")}.Build()))
	require.NoError(t, err)

	rec := resp.Msg.GetProject().GetRecording()
	require.True(t, rec.GetEnabled())
	require.InDelta(t, 0.5, rec.GetShare(), 1e-9)
	require.Equal(t, int64(1000), rec.GetMonthlyCap())
	require.True(t, rec.GetTriggers().GetRageClicks())
	require.Equal(t, []string{"checkout_started"}, rec.GetTriggers().GetEventNames())
}
