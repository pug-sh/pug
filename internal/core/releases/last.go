package releases

import (
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
)

// Late is how long after a moment pug can first see a version that went out before it: two of its reads. Whoever asks
// LastBefore about one lists the versions that much past it.
const Late = 30 * time.Minute

// LastBefore returns the last of versions, given the earliest first, that can have gone out before at, of those pug first saw at
// from or later. It returns nil for none. Pug first sees a version at its next read, which can come after at. So what counts is
// when it last saw the version before it, as long as it saw the new one within Late of at.
func LastBefore(versions []Release, from, at time.Time) *commonreleasesv1.Release {
	for _, v := range slices.Backward(versions) {
		if !v.After.Before(at) || !v.Seen.Before(at.Add(Late)) {
			continue
		}
		if v.Seen.Before(from) {
			return nil
		}
		b := commonreleasesv1.Release_builder{ReleaseTime: timestamppb.New(v.Seen)}
		if v.Kind == Website {
			b.Hostname = proto.String(v.Target)
		} else {
			b.Platform, b.Version = proto.String(v.Target), proto.String(v.Version)
		}
		return b.Build()
	}
	return nil
}
