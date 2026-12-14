package bursts

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func TestNoteText(t *testing.T) {
	base := func() *annotationsv1.BurstDetails_builder {
		return &annotationsv1.BurstDetails_builder{
			NewVisitorCount:      proto.Int64(180),
			PageViewCount:        proto.Int64(360),
			ReferredVisitorCount: proto.Int64(0),
			Os:                   proto.String("Windows"),
			Browser:              proto.String("Firefox"),
			BrowserVersion:       proto.String("140.0.2"),
			ScreenSize:           proto.String("1366x768"),
			Hostname:             proto.String("example.com"),
		}
	}
	with := func(change func(*annotationsv1.BurstDetails_builder)) *annotationsv1.BurstDetails {
		b := base()
		change(b)
		return b.Build()
	}
	cases := []struct {
		name string
		d    *annotationsv1.BurstDetails
		span time.Duration
		want string
	}{
		{"spec example", base().Build(), 3 * time.Minute,
			"Likely automated: 180 new visitors in 3 minutes from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages each, on example.com"},
		{"under a minute", base().Build(), 40 * time.Second,
			"Likely automated: 180 new visitors in under a minute from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages each, on example.com"},
		{"one minute", base().Build(), 61 * time.Second,
			"Likely automated: 180 new visitors in 1 minute from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages each, on example.com"},
		{"89 minutes", base().Build(), 89 * time.Minute,
			"Likely automated: 180 new visitors in 89 minutes from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages each, on example.com"},
		{"90 minutes", base().Build(), 90 * time.Minute,
			"Likely automated: 180 new visitors in 2 hours from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages each, on example.com"},
		{"all referred, 3 pages", with(func(b *annotationsv1.BurstDetails_builder) {
			b.ReferredVisitorCount = proto.Int64(180)
			b.PageViewCount = proto.Int64(540)
		}), 3 * time.Minute,
			"Likely automated: 180 new visitors in 3 minutes from one setup (Windows, Firefox 140, 1366x768), all with a referrer, about 3 pages each, on example.com"},
		{"some referred", with(func(b *annotationsv1.BurstDetails_builder) { b.ReferredVisitorCount = proto.Int64(5) }), 3 * time.Minute,
			"Likely automated: 180 new visitors in 3 minutes from one setup (Windows, Firefox 140, 1366x768), 5 with a referrer, about 2 pages each, on example.com"},
		{"browser only, 1 page", annotationsv1.BurstDetails_builder{
			NewVisitorCount: proto.Int64(180),
			PageViewCount:   proto.Int64(180),
			Browser:         proto.String("Firefox"),
		}.Build(), 3 * time.Minute,
			"Likely automated: 180 new visitors in 3 minutes from one setup (Firefox), none with a referrer, about 1 page each"},
		{"empty setup", annotationsv1.BurstDetails_builder{
			NewVisitorCount: proto.Int64(180),
			PageViewCount:   proto.Int64(360),
		}.Build(), 3 * time.Minute,
			"Likely automated: 180 new visitors in 3 minutes from one setup, none with a referrer, about 2 pages each"},
	}
	for _, tc := range cases {
		if got := noteText(tc.d, tc.span); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}

	// A note's text holds at most 500 characters, so a long hostname is cut
	// rather than failing the insert.
	long := with(func(b *annotationsv1.BurstDetails_builder) { b.Hostname = proto.String(strings.Repeat("a", 600)) })
	got := noteText(long, 3*time.Minute)
	if n := utf8.RuneCountInString(got); n != 500 {
		t.Errorf("text for a 600-character hostname has %d characters, want 500", n)
	}
	if prefix := "Likely automated: 180 new visitors in 3 minutes from one setup (Windows, Firefox 140, 1366x768), none with a referrer, about 2 pages each, on aaa"; !strings.HasPrefix(got, prefix) {
		t.Errorf("text for a 600-character hostname = %q, want it to start %q", got, prefix)
	}
}
