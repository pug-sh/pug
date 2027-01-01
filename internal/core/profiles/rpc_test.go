package profiles

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
)

func TestToRPC(t *testing.T) {
	first := time.Date(2026, 5, 8, 9, 11, 12, 0, time.UTC)
	last, renamed := first.Add(time.Hour), first.Add(2*time.Hour)
	got, err := ToRPC(Profile{
		ID: "p-1", ProjectID: "project-1", ExternalID: "user-1", Properties: map[string]any{"name": "Ada"}, CreateTime: first, UpdateTime: renamed,
		Activity: &ProfileActivitySummary{
			FirstSeen: first, LastSeen: last, TotalEvents: 42, Pageviews: 17, Sessions: 5, Browser: "Chrome", BrowserVersion: "136",
			OS: "macOS", OSVersion: "15", Device: "Desktop", Country: "US", Region: "California", City: "San Francisco", Bot: true,
		},
	})
	want := profilesv1.Profile_builder{
		Id: proto.String("p-1"), ProjectId: proto.String("project-1"), ExternalId: proto.String("user-1"),
		Properties: &structpb.Struct{Fields: map[string]*structpb.Value{"name": structpb.NewStringValue("Ada")}},
		CreateTime: timestamppb.New(first), UpdateTime: timestamppb.New(renamed),
		Activity: profilesv1.ProfileActivitySummary_builder{
			FirstSeen: timestamppb.New(first), LastSeen: timestamppb.New(last),
			TotalEvents: proto.Int64(42), Pageviews: proto.Int64(17), Sessions: proto.Int64(5),
			Browser: proto.String("Chrome"), BrowserVersion: proto.String("136"), Os: proto.String("macOS"), OsVersion: proto.String("15"),
			Device: proto.String("Desktop"), Country: proto.String("US"), Region: proto.String("California"), City: proto.String("San Francisco"),
			Bot: proto.Bool(true),
		}.Build(),
	}.Build()
	if err != nil || !proto.Equal(got, want) {
		t.Errorf("ToRPC = %v, %v, want %v", got, err, want)
	}

	away, err := ToRPC(Profile{Activity: &ProfileActivitySummary{FirstSeen: first, LastPassiveEvent: last, TotalEvents: 1}})
	if a := away.GetActivity(); err != nil || a.HasLastSeen() || !a.GetLastPassiveEventTime().AsTime().Equal(last) {
		t.Errorf("ToRPC = %v, %v, want somebody who was never here and had a passive event at %v", away, err, last)
	}

	nobody, err := ToRPC(Profile{ID: "p-2"})
	if err != nil || nobody.GetProperties() == nil || nobody.HasActivity() {
		t.Errorf("ToRPC = %v, %v, want somebody with no traits and no activity", nobody, err)
	}
	if _, err := ToRPC(Profile{Properties: map[string]any{"since": first}}); err == nil {
		t.Error("ToRPC took a trait that the API can't return")
	}
}
