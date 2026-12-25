package notes

import (
	"context"
	"fmt"
	"time"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/releases"
	commonreleasesv1 "github.com/pug-sh/pug/internal/gen/proto/common/releases/v1"
)

// lastReleaseWithin is how long before a fall a new version can have gone out to be named in its note.
const lastReleaseWithin = 24 * time.Hour

// lastRelease returns the new version of p's websites and apps that went out last before at, of those pug first saw at from or
// later, and nil for none. With the switch for new versions off it is always nil: what notes say of them isn't shown yet.
func (s *Service) lastRelease(ctx context.Context, p Project, from, at time.Time) (*commonreleasesv1.Release, error) {
	if !s.cfg.Releases {
		return nil, nil
	}
	versions, err := s.releases.List(ctx, []string{p.ID}, from, at.Add(releases.Late))
	if err != nil {
		return nil, fmt.Errorf("notes: %w", err) // List has logged and recorded it
	}
	return releases.LastBefore(versions[p.ID], from, at), nil
}

// lastReleaseText is the sentence that names r in a note about a fall, after a space, its time in loc. It is "" for no version.
func lastReleaseText(r *commonreleasesv1.Release, loc *time.Location) string {
	if r == nil {
		return ""
	}
	what := "A new version of " + cut(r.GetHostname(), maxDomainRunes)
	if !r.HasHostname() {
		what = fmt.Sprintf("Version %s on %s", r.GetVersion(), coreannotations.PlatformName(r.GetPlatform()))
	}
	return fmt.Sprintf(" %s went out on %s.", what, r.GetReleaseTime().AsTime().In(loc).Format("Jan 2 around 15:04"))
}
