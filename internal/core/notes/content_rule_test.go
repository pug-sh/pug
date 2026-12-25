package notes

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func TestContentLaunchText(t *testing.T) {
	// New content that 1,234 of the app's 5,000 visitors opened on March 14, the day it came.
	launch := func(property, id, name string) *annotationsv1.ContentLaunchDetails {
		return annotationsv1.ContentLaunchDetails_builder{
			IdProperty: proto.String(property), ContentId: proto.String(id), DisplayName: proto.String(name),
			FirstEventTime: timestamppb.New(at(14, 9, 0)), PeakDayStartTime: timestamppb.New(at(14, 0, 0)),
			PeakDayVisitorCount: proto.Int64(1234), PeakDayAppVisitorCount: proto.Int64(5000), UsualDailyVisitorCount: proto.Int64(4000),
		}.Build()
	}
	const drew = " drew 1,234 visitors on Mar 14, 25% of the app's that day."
	for _, tc := range []struct{ property, id, name, want string }{
		{"content_id", "harbour-lights", "", "New content harbour-lights" + drew},
		{"contentId", "10452", "", "New content 10452" + drew},
		{"content_id", "10452", "Harbour Lights", `New content "Harbour Lights"` + drew},
		{"product_id", "rain-jacket", "", "New product rain-jacket" + drew},
		{"productId", "10452", "Rain jacket", `New product "Rain jacket"` + drew},
		{"video_id", "10452", "", "New video 10452" + drew},
		{"audioId", "10452", "", "New audio 10452" + drew},
		{"item_id", "10452", "", "New item 10452" + drew},
		// An id that nobody can read stays in the details.
		{"content_id", "7f9c24e5-2f31-4b07-9d3e-5a1c8b6f0e42", "", "New content" + drew},
		{"productId", "64f1c0a9b2e87d", "", "A new product" + drew},
		{"video_id", "64f1c0a9b2e87d", "", "A new video" + drew},
		{"audio_id", "64f1c0a9b2e87d", "", "New audio" + drew},
		{"itemId", "64f1c0a9b2e87d", "", "A new item" + drew},
		{"productId", "64f1c0a9b2e87d", "Rain jacket", `New product "Rain jacket"` + drew},
	} {
		if got := contentLaunchText(launch(tc.property, tc.id, tc.name), time.UTC); got != tc.want {
			t.Errorf("%s %s:\n got %q\nwant %q", tc.property, tc.id, got, tc.want)
		}
	}

	said := launch("content_id", "harbour-lights", "")
	played := annotationsv1.GoalOutcome_builder{DisplayName: proto.String("Played it"), VisitorCount: proto.Int64(1100), PendingVisitorCount: proto.Int64(0)}.Build()
	shared := annotationsv1.GoalOutcome_builder{DisplayName: proto.String("Shared it")}.Build() // nobody did
	said.SetGoals([]*annotationsv1.GoalOutcome{played, shared})
	const reached = " Played it: 1,100 of them (89%) within a day."
	for _, tc := range []struct {
		others int64
		want   string
	}{{0, ""}, {1, " 1 other new one drew 15 visitors or more."}, {12, " 12 other new ones drew 15 visitors or more."}} {
		said.SetPeakDayOtherLaunchCount(tc.others)
		if got, want := contentLaunchText(said, time.UTC), "New content harbour-lights"+drew+reached+tc.want; got != want {
			t.Errorf("with %d others:\n got %q\nwant %q", tc.others, got, want)
		}
	}

	earlier := launch("content_id", "harbour-lights", "")
	earlier.SetFirstEventTime(timestamppb.New(at(12, 20, 0)))
	if got, want := contentLaunchText(earlier, time.UTC), "New content harbour-lights"+drew+" First opened on Mar 12."; got != want {
		t.Errorf("opened two days earlier:\n got %q\nwant %q", got, want)
	}
	// 20:00 UTC on March 12 is March 13 in India, and the peak day starts on the 13th in UTC.
	earlier.SetPeakDayStartTime(timestamppb.New(at(13, 18, 30)))
	if got, want := contentLaunchText(earlier, mustLoad(t, "Asia/Kolkata")), "New content harbour-lights"+drew+" First opened on Mar 13."; got != want {
		t.Errorf("in the project's zone:\n got %q\nwant %q", got, want)
	}
}

func TestReadableID(t *testing.T) {
	for id, want := range map[string]bool{
		"10452":                                true,
		"harbour-lights-season-2-episode-4":    true,
		"tt10452337":                           true,
		"123456789012345":                      true, // a number, however long
		"abcdefghijklmnop":                     true, // a word, however long
		"a1b2c3d4e5f":                          true, // 11 in a row
		"a1b2c3d4e5f6":                         false,
		"film-a1b2c3d4e5f6":                    false,
		"7f9c24e5-2f31-4b07-9d3e-5a1c8b6f0e42": false,
		"7F9C24E5-2F31-4B07-9D3E-512345678942": false,
	} {
		if got := readableID(id); got != want {
			t.Errorf("readableID(%q) = %t, want %t", id, got, want)
		}
	}
}
