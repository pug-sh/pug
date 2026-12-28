package projects

import (
	"context"
	"math"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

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
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	p := created.Msg.GetProject()
	return srv, ctxWithCustomerProject(ctx, customer, dbread.Project{ID: p.GetId(), OrgID: orgID}), p
}

func on() *projectsv1.RecordingSettings {
	return projectsv1.RecordingSettings_builder{
		Enabled:     proto.Bool(true),
		Share:       proto.Float64(0.5),
		MinDuration: durationpb.New(5 * time.Second),
		MonthlyCap:  proto.Int64(1000),
		MaskAllText: proto.Bool(true),
		Triggers: commonv1.RecordingTriggers_builder{
			RageClicked: proto.Bool(true),
			EventNames:  []string{"checkout_started"},
		}.Build(),
	}.Build()
}

func TestNewProjectHasRecordingDefaults(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	_, _, created := newRecordingProject(t)

	rec := created.GetRecording() // Create returns the stored row, so these are the column defaults
	if rec.GetEnabled() {
		t.Fatalf("want false: rec.GetEnabled()")
	}
	if got, want := float64(rec.GetShare()), float64(0.1); math.Abs(got-want) > 1e-9 {
		t.Fatalf("got %v, want %v within 1e-9", got, want)
	}
	if got, want := rec.GetMinDuration().AsDuration(), 10*time.Second; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if rec.HasMonthlyCap() {
		t.Fatalf("monthly cap = %d, want none until an admin sets one", rec.GetMonthlyCap())
	}
	if rec.GetMaskAllText() {
		t.Fatalf("want false: rec.GetMaskAllText()")
	}
	if rec.GetTriggers().GetRageClicked() {
		t.Fatalf("want false: rec.GetTriggers().GetRageClicked()")
	}
	if got := rec.GetTriggers().GetEventNames(); len(got) != 0 {
		t.Fatalf("event names = %v, want none", got)
	}
}

func TestUpdateMetaRecordingReplacesWhole(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, ctx, _ := newRecordingProject(t)

	first, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: on()}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// so the "off" below can't pass vacuously
	if !(first.Msg.GetProject().GetRecording().GetEnabled()) {
		t.Fatalf("want true: first.Msg.GetProject().GetRecording().GetEnabled()")
	}
	if got, want := first.Msg.GetProject().GetRecording().GetMonthlyCap(), int64(1000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	off := projectsv1.RecordingSettings_builder{
		Enabled:     proto.Bool(false),
		Share:       proto.Float64(0),
		MinDuration: durationpb.New(0),
		MonthlyCap:  proto.Int64(0),
		MaskAllText: proto.Bool(false),
	}.Build()
	resp, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: off}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rec := resp.Msg.GetProject().GetRecording()
	if rec.GetEnabled() {
		t.Fatalf("want false: rec.GetEnabled()")
	}
	// an explicit 0 is stored, not read as "unchanged"
	if got := rec.GetShare(); got != 0 {
		t.Fatalf("share = %v, want 0", got)
	}
	if got := rec.GetMinDuration().AsDuration(); got != 0 {
		t.Fatalf("min duration = %v, want 0", got)
	}
	if !rec.HasMonthlyCap() || rec.GetMonthlyCap() != 0 {
		t.Fatalf("monthly cap = %v (set: %t), want 0", rec.GetMonthlyCap(), rec.HasMonthlyCap())
	}
	if rec.GetMaskAllText() {
		t.Fatalf("want false: rec.GetMaskAllText()")
	}
	// the whole message replaced the triggers too
	if rec.GetTriggers().GetRageClicked() {
		t.Fatalf("want false: rec.GetTriggers().GetRageClicked()")
	}
	if got := rec.GetTriggers().GetEventNames(); len(got) != 0 {
		t.Fatalf("event names = %v, want none", got)
	}

	// and one without a cap takes the project's away
	off.ClearMonthlyCap()
	resp, err = srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: off}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rec := resp.Msg.GetProject().GetRecording(); rec.HasMonthlyCap() {
		t.Fatalf("monthly cap = %d, want none", rec.GetMonthlyCap())
	}
}

func TestUpdateMetaWithoutRecordingKeepsIt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	srv, ctx, _ := newRecordingProject(t)

	_, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{Recording: on()}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp, err := srv.UpdateMeta(ctx, connect.NewRequest(projectsv1.UpdateMetaRequest_builder{DisplayName: proto.String("renamed")}.Build()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rec := resp.Msg.GetProject().GetRecording()
	if !rec.GetEnabled() {
		t.Fatalf("want true: rec.GetEnabled()")
	}
	if got, want := float64(rec.GetShare()), float64(0.5); math.Abs(got-want) > 1e-9 {
		t.Fatalf("got %v, want %v within 1e-9", got, want)
	}
	if got, want := rec.GetMonthlyCap(), int64(1000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !rec.GetMaskAllText() {
		t.Fatal("mask_all_text was saved off")
	}
	if !(rec.GetTriggers().GetRageClicked()) {
		t.Fatalf("want true: rec.GetTriggers().GetRageClicked()")
	}
	if got, want := rec.GetTriggers().GetEventNames(), []string{"checkout_started"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
