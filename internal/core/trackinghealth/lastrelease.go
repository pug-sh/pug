package trackinghealth

import (
	"context"
	"fmt"
	"time"

	"github.com/pug-sh/pug/internal/core/releases"
)

// lastReleaseWithin is how long before an event was last seen a new version can
// have gone out to be named with it.
const lastReleaseWithin = 24 * time.Hour

// releaseReader reads projects' new versions. It is *releases.Service, but in
// tests.
type releaseReader interface {
	List(ctx context.Context, projectIDs []string, from, to time.Time) (map[string][]releases.Release, error)
}

// nameReleases gives each of stopped the new version that went out last before
// the event would usually have come again. On a server that names none it does
// nothing.
func (r reader) nameReleases(ctx context.Context, stopped []sentKind) error {
	if r.releases == nil || len(stopped) == 0 {
		return nil
	}
	from, to := stopped[0].lastDay().last, stopped[0].dueAgain()
	for _, k := range stopped[1:] {
		if last := k.lastDay().last; last.Before(from) {
			from = last
		}
		if due := k.dueAgain(); due.After(to) {
			to = due
		}
	}
	versions, err := r.releases.List(ctx, []string{r.project.ID}, from.Add(-lastReleaseWithin), to.Add(releases.Late))
	if err != nil {
		return fmt.Errorf("the versions before the events that stopped: %w", err)
	}
	for i, k := range stopped {
		stopped[i].release = releases.LastBefore(versions[r.project.ID], k.lastDay().last.Add(-lastReleaseWithin), k.dueAgain())
	}
	return nil
}
