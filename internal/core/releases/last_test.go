package releases

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
)

func TestLastBefore(t *testing.T) {
	fall := time.Date(2026, 3, 4, 15, 0, 0, 0, time.UTC)
	from := fall.Add(-24 * time.Hour)
	// seen is a version that pug first saw d after the fall, a quarter of an hour after it last saw the one before it.
	seen := func(v Release, d time.Duration) Release {
		v.Seen = fall.Add(d)
		v.After = v.Seen.Add(-15 * time.Minute)
		return v
	}
	site := func(host string, d time.Duration) Release {
		return seen(Release{Kind: Website, Target: host, Version: "0123abcd"}, d)
	}
	website := func(host string, d time.Duration) *commonreleasesv1.Release {
		return commonreleasesv1.Release_builder{Hostname: proto.String(host), ReleaseTime: timestamppb.New(fall.Add(d))}.Build()
	}
	for _, c := range []struct {
		name     string
		versions []Release // the earliest first
		want     *commonreleasesv1.Release
	}{
		{"none", nil, nil},
		{"a website's", []Release{site("example.com", -40*time.Minute)}, website("example.com", -40*time.Minute)},
		{
			"an app's", []Release{seen(Release{Kind: App, Target: "android", Version: "2.4.0"}, -3*time.Hour)},
			commonreleasesv1.Release_builder{
				Platform: proto.String("android"), Version: proto.String("2.4.0"), ReleaseTime: timestamppb.New(fall.Add(-3 * time.Hour)),
			}.Build(),
		},
		{
			"the last of two", []Release{site("example.com", -3*time.Hour), site("app.example.com", -40*time.Minute)},
			website("app.example.com", -40*time.Minute),
		},
		{
			// It broke the tracking ten minutes before the fall was over, and pug's next read came five seconds after that.
			"one that pug saw only after the fall", []Release{site("example.com", -3*time.Hour), site("example.com", 5*time.Second)},
			website("example.com", 5*time.Second),
		},
		{
			// The version before it was still there when the fall was over.
			"not one that went out after it", []Release{site("example.com", -3*time.Hour), site("example.com", 15*time.Minute)},
			website("example.com", -3*time.Hour),
		},
		{
			// Pug couldn't read the site from before the fall until a while after it.
			"not one that pug saw half an hour later", []Release{
				site("example.com", -3*time.Hour),
				{Kind: Website, Target: "example.com", After: fall.Add(-time.Minute), Seen: fall.Add(Late)},
			},
			website("example.com", -3*time.Hour),
		},
		{
			"one that pug saw just before that", []Release{
				{Kind: Website, Target: "example.com", After: fall.Add(-time.Minute), Seen: fall.Add(Late - time.Second)},
			},
			website("example.com", Late-time.Second),
		},
		{"one from the start of the time", []Release{site("example.com", -24*time.Hour)}, website("example.com", -24*time.Hour)},
		{"not one before it", []Release{site("example.com", -24*time.Hour-time.Second)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := LastBefore(c.versions, from, fall); !proto.Equal(got, c.want) {
				t.Errorf("LastBefore = %v, want %v", got, c.want)
			}
		})
	}
}
