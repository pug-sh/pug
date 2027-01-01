package profiles

import (
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	profilesv1 "github.com/pug-sh/pug/internal/gen/proto/shared/profiles/v1"
)

// ToRPC is a person as the API returns them.
func ToRPC(p Profile) (*profilesv1.Profile, error) {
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
		Activity:   activityToRPC(p.Activity),
	}.Build(), nil
}

func activityToRPC(a *ProfileActivitySummary) *profilesv1.ProfileActivitySummary {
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
