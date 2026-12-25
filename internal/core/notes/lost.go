package notes

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// lostEvery is how far apart LostEvents looks. A day that pug lost is then a block
// of one of its looks, give or take 3 hours, and a project has fallen with up to a
// fifth of a usual day left.
const lostEvery = 6 * time.Hour

// LostEvents returns an error when so many projects fell far below usual on the
// same day in [from, to), two days at least, that pug itself may have lost their
// events, by the rule that holds back traffic gap notes. It returns one too when
// it can't tell, as while the 30-minute rollup is being built. Its callers log
// and record it.
func (s *Service) LostEvents(ctx context.Context, from, to time.Time) error {
	build, err := s.rollupBuild(ctx)
	if err != nil {
		return fmt.Errorf("look up the 30-minute rollup: %w", err)
	}
	if build == "" {
		return errors.New("the 30-minute rollup is not built, so nothing tells whether pug lost events")
	}
	projects, err := s.projects(ctx)
	if err != nil {
		return fmt.Errorf("list projects: %w", err)
	}
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}

	// Each look is at the two days before its end, so the first and the last look
	// have the span's first and last days.
	var ends []time.Time
	for end := from.Add(2 * blockLen); end.Before(to); end = end.Add(lostEvery) {
		ends = append(ends, end.Truncate(halfHour))
	}
	var lost error
	for _, end := range append(ends, to.Truncate(halfHour)) {
		counts, err := reader{ch: s.ch, now: end}.readGapCounts(ctx, ids, end)
		if err != nil {
			return fmt.Errorf("read the projects' 24-hour blocks: %w", err)
		}
		judged := judgeGaps(projects, counts, end)
		if fell, together := fellTogether(judged); together {
			lost = fmt.Errorf("%d of %d projects fell far below usual on the same day, in the 48 hours before %s, so pug itself may have lost their events",
				fell, len(judged), end.UTC().Format(time.DateTime))
			break
		}
	}
	// A rebuild empties the rollup first, which looks like a loss.
	switch now, err := s.rollupBuild(ctx); {
	case err != nil:
		return fmt.Errorf("look up the 30-minute rollup: %w", err)
	case now != build:
		return errors.New("a rebuild of the 30-minute rollup began meanwhile, so nothing tells whether pug lost events")
	}
	return lost
}
