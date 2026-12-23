package notes

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
)

func TestPageLaunchText(t *testing.T) {
	ist := mustLoad(t, "Asia/Kolkata")
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	for _, c := range []struct {
		name           string
		first, peakDay time.Time
		peak           int64
		loc            *time.Location
		want           string
	}{
		{"first viewed that day", day(2026, 5, 14).Add(9 * time.Hour), day(2026, 5, 14), 24, time.UTC,
			"New page /blog/launch drew 24 visitors on May 14."},
		{"first viewed before", day(2026, 5, 12).Add(21 * time.Hour), day(2026, 5, 14), 150, time.UTC,
			"New page /blog/launch drew 150 visitors on May 14, first viewed May 12."},
		{"thousands", day(2026, 5, 12), day(2026, 5, 14), 12500, time.UTC,
			"New page /blog/launch drew 12,500 visitors on May 14, first viewed May 12."},
		{"over a new year", day(2026, 12, 30), day(2027, 1, 2), 20, time.UTC,
			"New page /blog/launch drew 20 visitors on Jan 2, first viewed Dec 30, 2026."},
		// 19:00 UTC on May 13 is 00:30 on May 14 in India, the day the peak
		// started at 18:30 UTC on May 13.
		{"in the project's zone", day(2026, 5, 13).Add(19 * time.Hour), day(2026, 5, 13).Add(18*time.Hour + 30*time.Minute), 30, ist,
			"New page /blog/launch drew 30 visitors on May 14."},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := annotationsv1.PageLaunchDetails_builder{
				Path:                proto.String("/blog/launch"),
				FirstViewTime:       timestamppb.New(c.first),
				VisitorCount:        proto.Int64(c.peak + 5),
				PeakDayVisitorCount: proto.Int64(c.peak),
				PeakDayStartTime:    timestamppb.New(c.peakDay),
			}.Build()
			if got := pageLaunchText(d, c.loc); got != c.want {
				t.Errorf("pageLaunchText = %q, want %q", got, c.want)
			}
		})
	}
}

func TestPageKey(t *testing.T) {
	long := strings.Repeat("\u00e9", 1024)
	// A page's key never changes, or a page noted before a release would be
	// noted again after it.
	if got, want := pageKey("/blog/a"), "page:f3c419e6c8f7d10c36feb81ee4052bf7"; got != want {
		t.Errorf("pageKey(/blog/a) = %q, want %q", got, want)
	}
	if pageKey("/blog/a") == pageKey("/blog/b") || pageKey(long) == pageKey(long+"x") {
		t.Error("two paths share a key")
	}
	for _, p := range []string{"/", "/blog/a", long} {
		if got := pageKey(p); len(got) != len("page:")+32 || !strings.HasPrefix(got, "page:") {
			t.Errorf("pageKey of a %d-byte path = %q, want page: and 32 hex digits", len(p), got)
		}
	}
}
