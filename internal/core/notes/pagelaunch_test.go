package notes

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/autoprop"
	commonannotationsv1 "github.com/pug-sh/pug/internal/gen/proto/common/annotations/v1"
	annotationsv1 "github.com/pug-sh/pug/internal/gen/proto/dashboard/annotations/v1"
	"github.com/pug-sh/pug/internal/testutil"
)

// launchPath is the new page of the page launch tests.
const launchPath = "/blog/launch"

// pageViews gives n visitors, prefix-0 to prefix-(n-1), one view each of path,
// evenly over [from, from+over).
func pageViews(project, prefix string, n int, from time.Time, over time.Duration, path string) []testutil.Event {
	return tagged(visits(project, prefix, n, from, over, ""), attribution.PropPathname, path)
}

// launchDay gives n visitors to path on March d, 20 minutes apart from 10:00
// UTC.
func launchDay(project, path string, n, d int) []testutil.Event {
	return pageViews(project, fmt.Sprintf("launch%d", d), n, at(d, 10, 0), time.Duration(n)*20*time.Minute, path)
}

func (f *fixture) launchesOn() *Service {
	return f.service(Config{PageLaunches: true})
}

// launchPass runs svc's pass at now, and returns what the page launch source
// did.
func launchPass(t *testing.T, svc *Service, now time.Time) Result {
	t.Helper()
	res, err := svc.Pass(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return res["page_launch"]
}

// created sets when the project was created.
func (f *fixture) created(t *testing.T, project string, when time.Time) {
	t.Helper()
	if _, err := f.pg.Exec(t.Context(), "update projects set create_time = $1 where id = $2", when, project); err != nil {
		t.Fatal(err)
	}
}

// launchProject seeds a project in zone, created Jan 1, with 10 visitors to
// its home page on each day from Feb 10 to Mar 13.
func (f *fixture) launchProject(t *testing.T, zone string) string {
	t.Helper()
	p := f.project(t, zone)
	f.created(t, p, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	f.insert(t, tagged(everyDay(p, "day", 10, -18, 13), attribution.PropPathname, "/")...)
	return p
}

// storedLaunch is a page launch note as stored.
type storedLaunch struct {
	groupKey, text, emoji, category string
	start, end                      time.Time
	details                         *annotationsv1.PageLaunchDetails
}

// launchNotes returns the project's page launch notes, oldest first.
func (f *fixture) launchNotes(t *testing.T, project string) []storedLaunch {
	t.Helper()
	rows, err := f.pg.Query(t.Context(), `select group_key, text, emoji, category, start_time, end_time, details
		from annotations where project_id = $1 and origin = 'ORIGIN_PAGE_LAUNCH' order by start_time`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedLaunch
	for rows.Next() {
		var (
			n       storedLaunch
			details []byte
		)
		if err := rows.Scan(&n.groupKey, &n.text, &n.emoji, &n.category, &n.start, &n.end, &details); err != nil {
			t.Fatal(err)
		}
		n.details = &annotationsv1.PageLaunchDetails{}
		if err := protojson.Unmarshal(details, n.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// oneLaunch returns the project's page launch note, and fails unless it has one
// exactly.
func (f *fixture) oneLaunch(t *testing.T, project string) storedLaunch {
	t.Helper()
	got := f.launchNotes(t, project)
	if len(got) != 1 {
		t.Fatalf("%d page launch notes, want 1", len(got))
	}
	return got[0]
}

// checkLaunch fails unless n is the page launch note of path spanning [start,
// end) with text, first viewed at first, with visitors since then and peak
// visitors on the day starting peakDay.
func checkLaunch(t *testing.T, n storedLaunch, path string, start, end time.Time, text string, first time.Time,
	visitors, peak int64, peakDay time.Time,
) {
	t.Helper()
	if !n.start.Equal(start) || !n.end.Equal(end) {
		t.Errorf("note spans [%s, %s), want [%s, %s)", n.start.UTC(), n.end.UTC(), start, end)
	}
	if n.text != text {
		t.Errorf("text = %q, want %q", n.text, text)
	}
	key := pageKey(strings.TrimRight(path, "/"))
	if n.groupKey != key || n.emoji != launchEmoji || n.category != commonannotationsv1.Category_CATEGORY_TRAFFIC.String() {
		t.Errorf("group key %q, emoji %q, category %s; want %q, a rocket and traffic", n.groupKey, n.emoji, n.category, key)
	}
	d := n.details
	if d.GetPath() != CleanValue(path) || !d.GetFirstViewTime().AsTime().Equal(first) || d.GetVisitorCount() != visitors ||
		d.GetPeakDayVisitorCount() != peak || !d.GetPeakDayStartTime().AsTime().Equal(peakDay) {
		t.Errorf("details = %v; want %q first viewed at %s, %d visitors, peak %d on %s",
			d, CleanValue(path), first, visitors, peak, peakDay)
	}
}

// checkNoLaunch fails if the pass wrote anything, or the project has a page
// launch note.
func (f *fixture) checkNoLaunch(t *testing.T, res Result, project string) {
	t.Helper()
	if res.Written != 0 || res.Extended != 0 {
		t.Errorf("result = %+v, want nothing written", res)
	}
	if got := f.launchNotes(t, project); len(got) != 0 {
		t.Errorf("%d page launch notes, want none: %+v", len(got), got)
	}
}

func TestPageLaunch(t *testing.T) {
	now := at(14, 18, 0)
	// 15 visitors from 10:00, 20 minutes apart, end in the half hour from
	// 14:30.
	end := at(14, 15, 0)

	t.Run("a new page", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 15 visitors on Mar 14.", at(14, 10, 0), 15, 15, at(14, 0, 0))
		if res.Candidates != 1 || res.Written != 1 {
			t.Errorf("result = %+v, want 1 candidate and 1 note", res)
		}
	})

	t.Run("14 visitors", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 14, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
		if res.Candidates != 0 {
			t.Errorf("result = %+v, want no candidate", res)
		}
	})

	t.Run("first viewed days before", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "early", 2, at(11, 21, 0), time.Minute, launchPath)...)
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 15 visitors on Mar 14, first viewed Mar 11.", at(11, 21, 0), 17, 15, at(14, 0, 0))
	})

	t.Run("first viewed 6 days before", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "early", 1, at(8, 0, 0), time.Minute, launchPath)...)
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		if got := f.launchNotes(t, p); len(got) != 1 {
			t.Errorf("%d page launch notes, want 1", len(got))
		}
	})

	t.Run("first viewed 7 days before", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "early", 1, at(7, 23, 50), time.Minute, launchPath)...)
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
		if res.Candidates != 0 {
			t.Errorf("result = %+v, want no candidate", res)
		}
	})

	t.Run("an old page", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "old", 1, at(-40, 12, 0), time.Minute, launchPath)...)
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
		if res.Candidates != 1 {
			t.Errorf("result = %+v, want 1 candidate, which its first view rules out", res)
		}
	})

	t.Run("a page of the project's first 14 days", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			first int
			want  int
		}{
			{"14 days after the first", 0, 1}, // Feb 28
			{"13 days after the first", 1, 0}, // Mar 1
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newFixture(t)
				p := f.project(t, "")
				f.created(t, p, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
				f.insert(t, everyDay(p, "day", 10, c.first, 13)...)
				f.insert(t, launchDay(p, launchPath, 15, 14)...)
				launchPass(t, f.launchesOn(), now)
				if got := f.launchNotes(t, p); len(got) != c.want {
					t.Errorf("%d page launch notes, want %d", len(got), c.want)
				}
			})
		}
	})

	t.Run("a project created 9 days before", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.created(t, p, at(5, 12, 0))
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
	})

	// Its pages were there before it sent a page view, so none is new until it has
	// sent them on 14 days. One that a wrong clock dates before the project existed
	// is on none of those days.
	t.Run("web tracking added to an older project", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.project(t, "")
		f.insert(t, serverEvents(p, 10, -18, 28)...)
		f.insert(t, pageViews(p, "clock", 1, time.Date(2020, 1, 1, 0, 5, 0, 0, time.UTC), time.Minute, "/")...)
		for d := 14; d <= 28; d++ {
			f.insert(t, pageViews(p, fmt.Sprintf("home%d", d), 20, at(d, 10, 0), 4*time.Hour, "/")...)
		}
		f.insert(t, pageViews(p, "pricing", 20, at(14, 10, 0), 4*time.Hour, "/pricing")...)
		f.checkNoLaunch(t, launchPass(t, svc, now), p)
		f.insert(t, launchDay(p, "/after-13", 15, 27)...)
		f.insert(t, launchDay(p, "/after-14", 15, 28)...)
		launchPass(t, svc, at(28, 18, 0)) // judges the 27th too
		if got := f.oneLaunch(t, p).details.GetPath(); got != "/after-14" {
			t.Errorf("the note is of %s, want only the page first viewed after 14 days of page views", got)
		}
	})

	// One visitor's clock is wrong. Two may be an import's, whose pages are old.
	t.Run("a view dated before the project existed", func(t *testing.T) {
		f := newFixture(t)
		one, two := f.launchProject(t, ""), f.launchProject(t, "")
		for p, n := range map[string]int{one: 1, two: 2} {
			f.insert(t, pageViews(p, "clock", n, time.Date(2020, 1, 1, 0, 5, 0, 0, time.UTC), time.Minute, launchPath)...)
			f.insert(t, launchDay(p, launchPath, 15, 14)...)
		}
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, one), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 15 visitors on Mar 14.", at(14, 10, 0), 15, 15, at(14, 0, 0))
		if got := f.launchNotes(t, two); len(got) != 0 {
			t.Errorf("two visitors before the project existed: %d page launch notes, want none", len(got))
		}
	})

	// As when a site starts sending its pages to paths with one. /docs/ was last
	// viewed before the 28 days that rule a page out first.
	t.Run("an old page whose path gained or lost its trailing slash", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "gained", 2, at(1, 12, 0), time.Minute, "/pricing")...)
		f.insert(t, pageViews(p, "lost", 2, at(-30, 12, 0), time.Minute, "/docs/")...)
		f.insert(t, launchDay(p, "/pricing/", 15, 14)...)
		f.insert(t, launchDay(p, "/docs", 16, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
		if res.Candidates != 1 {
			t.Errorf("result = %+v, want 1 candidate, /docs, which its older views rule out", res)
		}
	})

	// Ten without the slash and nine with it, three of whom did both.
	t.Run("a new page viewed with a trailing slash and without", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "bare", 10, at(14, 10, 0), 3*time.Hour, launchPath)...)
		f.insert(t, pageViews(p, "bare", 3, at(14, 11, 0), time.Hour, launchPath+"/")...)
		f.insert(t, pageViews(p, "slash", 6, at(14, 12, 0), 3*time.Hour, launchPath+"/")...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 16 visitors on Mar 14.", at(14, 10, 0), 16, 16, at(14, 0, 0))
	})

	t.Run("a new page viewed without its trailing slash days before", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "early", 2, at(11, 21, 0), time.Minute, launchPath)...)
		f.insert(t, launchDay(p, launchPath+"/", 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 15 visitors on Mar 14, first viewed Mar 11.", at(11, 21, 0), 17, 15, at(14, 0, 0))
	})

	// Without its slash, a home page's path is empty.
	t.Run("a home page", func(t *testing.T) {
		f := newFixture(t)
		p := f.project(t, "")
		f.insert(t, tagged(everyDay(p, "day", 10, -18, 13), attribution.PropPathname, "/blog")...)
		f.insert(t, launchDay(p, "/", 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), "/", at(14, 10, 0), end,
			"New page / drew 15 visitors on Mar 14.", at(14, 10, 0), 15, 15, at(14, 0, 0))
	})

	t.Run("a launched page whose path gains a trailing slash", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 13)...)
		launchPass(t, svc, at(13, 18, 0))
		f.insert(t, launchDay(p, launchPath+"/", 18, 14)...)
		launchPass(t, svc, now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(13, 10, 0), at(14, 16, 0),
			"New page /blog/launch drew 18 visitors on Mar 14, first viewed Mar 13.", at(13, 10, 0), 33, 18, at(14, 0, 0))
	})

	// The day before has no view without the slash, and each pass judges it again
	// first, which must not put the slash back.
	t.Run("a launched page whose path loses its trailing slash", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath+"/", 18, 13)...)
		f.insert(t, launchDay(p, launchPath+"/", 15, 14)...)
		launchPass(t, svc, now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath+"/", at(13, 10, 0), end,
			"New page /blog/launch/ drew 18 visitors on Mar 13.", at(13, 10, 0), 33, 18, at(13, 0, 0))
		// One of the day's visitors again, so that only the path changes.
		f.insert(t, pageViews(p, "launch14", 1, at(14, 10, 5), time.Minute, launchPath)...)
		if res := launchPass(t, svc, now.Add(5*time.Minute)); res.Extended != 1 || res.Written != 0 {
			t.Errorf("result = %+v, want the note extended once", res)
		}
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(13, 10, 0), end,
			"New page /blog/launch drew 18 visitors on Mar 13.", at(13, 10, 0), 33, 18, at(13, 0, 0))
		if res := launchPass(t, svc, now.Add(10*time.Minute)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
	})

	t.Run("a bot's views", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, tagged(launchDay(p, launchPath, 15, 14), autoprop.PropBot, "true")...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
	})

	t.Run("a path holding an address", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, "/go/https://example.com/x", 15, 14)...)
		res := launchPass(t, f.launchesOn(), now)
		f.checkNoLaunch(t, res, p)
		if res.Skipped != 1 {
			t.Errorf("result = %+v, want the page skipped", res)
		}
	})

	t.Run("a long path", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		path := "/blog/" + strings.Repeat("a", 150)
		f.insert(t, launchDay(p, path, 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), path, at(14, 10, 0), end,
			"New page "+CleanValue(path)+" drew 15 visitors on Mar 14.", at(14, 10, 0), 15, 15, at(14, 0, 0))
	})

	t.Run("the day grows", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, svc, now)
		f.insert(t, pageViews(p, "later", 5, at(14, 18, 10), 10*time.Minute, launchPath)...)
		res := launchPass(t, svc, at(14, 20, 0))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), at(14, 18, 30),
			"New page /blog/launch drew 20 visitors on Mar 14.", at(14, 10, 0), 20, 20, at(14, 0, 0))
		if res.Extended != 1 || res.Written != 0 {
			t.Errorf("result = %+v, want the note extended", res)
		}
	})

	t.Run("in a half hour's first minute", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "rush", 20, at(14, 12, 0), 15*time.Second, launchPath)...)
		if res := launchPass(t, svc, at(14, 12, 0).Add(20*time.Second)); res.Candidates != 1 || res.Written != 0 || res.Skipped != 1 {
			t.Errorf("a pass 20 s into the half hour = %+v, want 1 candidate, skipped", res)
		}
		launchPass(t, svc, at(14, 12, 5))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 12, 0), at(14, 12, 5),
			"New page /blog/launch drew 20 visitors on Mar 14.", at(14, 12, 0), 20, 20, at(14, 0, 0))
	})

	// The 15th comes after the last pass of the page's seventh day. The next day's
	// passes judge that day once more, by its own window.
	t.Run("15 visitors after the day's last pass", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "first", 1, at(8, 10, 0), time.Minute, launchPath)...)
		f.insert(t, pageViews(p, "evening", 14, at(14, 20, 0), 3*time.Hour, launchPath)...)
		f.checkNoLaunch(t, launchPass(t, svc, at(14, 23, 55)), p)
		f.insert(t, pageViews(p, "last", 1, at(14, 23, 56), time.Minute, launchPath)...)
		launchPass(t, svc, at(15, 0, 5))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 20, 0), at(15, 0, 0),
			"New page /blog/launch drew 15 visitors on Mar 14, first viewed Mar 8.", at(8, 10, 0), 16, 15, at(14, 0, 0))
	})

	t.Run("the day's last visitors", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, pageViews(p, "evening", 20, at(14, 20, 0), 3*time.Hour, launchPath)...)
		launchPass(t, svc, at(14, 23, 55))
		f.insert(t, pageViews(p, "last", 2, at(14, 23, 56), 2*time.Minute, launchPath)...)
		if res := launchPass(t, svc, at(15, 0, 5)); res.Extended != 1 || res.Written != 0 {
			t.Errorf("the next day's first pass: result = %+v, want the note extended", res)
		}
		if res := launchPass(t, svc, at(15, 0, 10)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 20, 0), at(15, 0, 0),
			"New page /blog/launch drew 22 visitors on Mar 14.", at(14, 20, 0), 22, 22, at(14, 0, 0))
	})

	// The next day's passes judge the day once more, so they take in a view that
	// comes as late as that.
	t.Run("a view earlier that day that comes late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, svc, now)
		f.insert(t, pageViews(p, "late", 1, at(14, 8, 10), time.Minute, launchPath)...)
		launchPass(t, svc, now.Add(5*time.Minute))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 8, 0), end,
			"New page /blog/launch drew 16 visitors on Mar 14.", at(14, 8, 0), 16, 16, at(14, 0, 0))
		f.insert(t, pageViews(p, "later", 1, at(14, 6, 40), time.Minute, launchPath)...)
		launchPass(t, svc, at(15, 9, 0))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 6, 30), end,
			"New page /blog/launch drew 17 visitors on Mar 14.", at(14, 6, 30), 17, 17, at(14, 0, 0))
		if res := launchPass(t, svc, at(15, 9, 5)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
	})

	// Such as from an app that was offline. They count toward the page's visitors
	// and move its first view back, but no day before the note's can be its busiest.
	t.Run("visitors of the day before that come late", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 18, 14)...) // to 15:40
		launchPass(t, svc, bestNow)
		f.insert(t, pageViews(p, "late", 20, at(13, 10, 0), 2*time.Hour, launchPath)...)
		launchPass(t, svc, bestNow.Add(5*time.Minute))
		if res := launchPass(t, svc, bestNow.Add(10*time.Minute)); res.Extended != 0 || res.Written != 0 {
			t.Errorf("the pass after it: result = %+v, want nothing written", res)
		}
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), at(14, 16, 0),
			"New page /blog/launch drew 18 visitors on Mar 14, first viewed Mar 13.", at(13, 10, 0), 38, 18, at(14, 0, 0))
		// One of them again, so that only the first view moves.
		f.insert(t, pageViews(p, "late", 1, at(12, 9, 0), time.Minute, launchPath)...)
		launchPass(t, svc, bestNow.Add(15*time.Minute))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), at(14, 16, 0),
			"New page /blog/launch drew 18 visitors on Mar 14, first viewed Mar 12.", at(12, 9, 0), 38, 18, at(14, 0, 0))
	})

	t.Run("busy on the day before too, with no pass between", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 24, 13)...)
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(13, 10, 0), end,
			"New page /blog/launch drew 24 visitors on Mar 13.", at(13, 10, 0), 39, 24, at(13, 0, 0))
	})

	// ClickHouse takes 256 KiB of query text, and these 80 paths have 4 KB each.
	t.Run("more long paths than a query can name", func(t *testing.T) {
		f := newFixture(t)
		var projects []string
		for i := range 4 {
			p := f.launchProject(t, "")
			projects = append(projects, p)
			var e []testutil.Event
			for j := range 20 {
				path := fmt.Sprintf("/%d/%d/%s", i, j, strings.Repeat(launchEmoji, 1000))
				e = append(e, pageViews(p, fmt.Sprintf("long%d", j), 15, at(14, 10, 0), time.Hour, path)...)
			}
			f.insert(t, e...)
		}
		launchPass(t, f.launchesOn(), bestNow)
		for _, p := range projects {
			if got := f.launchNotes(t, p); len(got) != 20 {
				t.Errorf("%d page launch notes, want one for each of 20 pages", len(got))
			}
		}
	})

	// The pass's time is every project's. An old page takes none of the places,
	// and neither does one whose path a note can't print.
	t.Run("more new pages than a pass judges", func(t *testing.T) {
		f := newFixture(t)
		p, other := f.launchProject(t, ""), f.launchProject(t, "")
		e := append(launchDay(other, launchPath, 18, 14), pageViews(p, "first", 1, at(1, 10, 0), time.Minute, "/old")...)
		e = append(e, pageViews(p, "old", 60, at(14, 10, 0), time.Hour, "/old")...)
		e = append(e, pageViews(p, "address", 50, at(14, 10, 0), time.Hour, "/go/https://example.com/")...)
		for i := range 22 {
			e = append(e, pageViews(p, fmt.Sprintf("new%d", i), 15+i, at(14, 10, 0), time.Hour, fmt.Sprintf("/new/%d", i))...)
		}
		f.insert(t, e...)
		if res := launchPass(t, f.launchesOn(), bestNow); res.Written != 21 || res.Skipped != 3 {
			t.Errorf("result = %+v, want 21 written, and the address and two pages past the 20 skipped", res)
		}
		got := f.launchNotes(t, p)
		if len(got) != 20 {
			t.Errorf("%d page launch notes for 22 new pages, want 20", len(got))
		}
		for _, n := range got {
			if path, v := n.details.GetPath(), n.details.GetPeakDayVisitorCount(); v < 17 || !strings.HasPrefix(path, "/new/") {
				t.Errorf("a note of %q with %d visitors, want the 20 busiest new pages, of 17 or more", path, v)
			}
		}
		f.oneLaunch(t, other)
	})

	t.Run("a pass with nothing new", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, svc, now)
		if res := launchPass(t, svc, now.Add(5*time.Minute)); res.Written != 0 || res.Extended != 0 {
			t.Errorf("result = %+v, want nothing written", res)
		}
	})

	t.Run("the next days", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, svc, now)
		f.insert(t, launchDay(p, launchPath, 20, 15)...)
		launchPass(t, svc, at(15, 20, 0))
		// 20 visitors from 10:00 on Mar 15 end in the half hour from 16:00.
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), at(15, 16, 30),
			"New page /blog/launch drew 20 visitors on Mar 15, first viewed Mar 14.", at(14, 10, 0), 35, 20, at(15, 0, 0))

		// A day under the peak keeps it.
		f.insert(t, launchDay(p, launchPath, 16, 17)...)
		launchPass(t, svc, at(17, 20, 0))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), at(17, 15, 30),
			"New page /blog/launch drew 20 visitors on Mar 15, first viewed Mar 14.", at(14, 10, 0), 51, 20, at(15, 0, 0))
	})

	t.Run("past its launch week", func(t *testing.T) {
		f := newFixture(t)
		svc := f.launchesOn()
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, svc, now)
		f.insert(t, launchDay(p, launchPath, 30, 21)...)
		res := launchPass(t, svc, at(21, 22, 0))
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 15 visitors on Mar 14.", at(14, 10, 0), 15, 15, at(14, 0, 0))
		if res.Written != 0 || res.Extended != 0 {
			t.Errorf("result = %+v, want nothing written", res)
		}
	})

	t.Run("in the project's zone", func(t *testing.T) {
		// 19:00 UTC on Mar 7 is 00:30 on Mar 8 in India: 6 of its days
		// before Mar 14, though 7 of UTC's.
		f := newFixture(t)
		p := f.launchProject(t, "Asia/Kolkata")
		f.insert(t, pageViews(p, "early", 1, at(7, 19, 0), time.Minute, launchPath)...)
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		launchPass(t, f.launchesOn(), now)
		checkLaunch(t, f.oneLaunch(t, p), launchPath, at(14, 10, 0), end,
			"New page /blog/launch drew 15 visitors on Mar 14, first viewed Mar 8.", at(7, 19, 0), 16, 15, at(13, 18, 30))
	})

	t.Run("switched off", func(t *testing.T) {
		f := newFixture(t)
		p := f.launchProject(t, "")
		f.insert(t, launchDay(p, launchPath, 15, 14)...)
		res, err := f.svc.Pass(t.Context(), now)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.launchNotes(t, p); len(got) != 0 || res["page_launch"].Written != 1 {
			t.Errorf("%d notes and result %+v; want none written, and 1 counted", len(got), res["page_launch"])
		}
	})
}
