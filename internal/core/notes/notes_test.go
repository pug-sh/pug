package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/xid"
	"github.com/sethvargo/go-envconfig"

	coreannotations "github.com/pug-sh/pug/internal/core/annotations"
	"github.com/pug-sh/pug/internal/core/insights/rollup30m"
)

// runs is a source that counts the projects it was handed and returns err.
func runs(name string, err error, got *[]Project) source {
	return source{name: name, on: true, run: func(_ context.Context, projects []Project, _ time.Time) (Result, error) {
		if got != nil {
			*got = projects
		}
		return Result{Candidates: len(projects)}, err
	}}
}

func TestPassWithoutRollupJudgesNothing(t *testing.T) {
	f := newFixture(t)
	f.project(t, "")
	if err := f.ch.Conn.Exec(t.Context(), "DROP VIEW "+rollup30m.View); err != nil {
		t.Fatal(err)
	}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	res, err := f.svc.Pass(t.Context(), passNow)
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if got != nil || len(res) != 0 {
		t.Errorf("Pass handed a source %v and returned %v, want neither without the rollup", got, res)
	}
}

// A rebuild drops the rollup's view and empties its table while a pass runs. The
// project's visitors are back, but the pass counts none. It writes nothing then,
// even when the rebuild has made another view before the pass would write.
func TestRebuildDuringAPassWritesNothing(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("finished=%t", finished), func(t *testing.T) {
			f := newFixture(t)
			p := f.project(t, "")
			f.insert(t, blocks(p, "human", gapEnd, stopped(0))...)
			f.insert(t, visits(p, "back", 100, gapEnd.Add(time.Hour), 6*time.Hour, "")...)
			svc := f.gapsOn()
			gapPass(t, svc, gapNow)

			var view string
			if err := f.ch.Conn.QueryRow(t.Context(),
				"SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = ?", rollup30m.View).Scan(&view); err != nil {
				t.Fatal(err)
			}
			steps := []string{"DROP VIEW " + rollup30m.View + " SYNC", "TRUNCATE TABLE " + rollup30m.Table + " SYNC"}
			if finished {
				steps = append(steps, view)
			}
			rebuild := source{name: "rebuild", run: func(ctx context.Context, _ []Project, _ time.Time) (Result, error) {
				for _, q := range steps {
					if err := f.ch.Conn.Exec(ctx, q); err != nil {
						return Result{}, err
					}
				}
				return Result{}, nil
			}}
			svc.sources = append([]source{rebuild}, svc.sources...)
			if res := gapPass(t, svc, gapNow.Add(7*time.Hour)); res.Extended != 0 || res.Skipped != 1 {
				t.Errorf("result = %+v, want the note skipped", res)
			}
			checkGapSpan(t, f.oneGap(t, p), at(12, 12, 0), at(14, 12, 0))
		})
	}
}

func TestFailingSourceDoesNotStopTheNext(t *testing.T) {
	f := newFixture(t)
	f.project(t, "")
	boom := errors.New("boom")
	var got []Project
	f.svc.sources = []source{runs("failing", boom, nil), runs("ok", nil, &got)}

	res, err := f.svc.Pass(t.Context(), passNow)
	if !errors.Is(err, boom) {
		t.Errorf("Pass error = %v, want the failing source's", err)
	}
	if len(got) != 1 {
		t.Errorf("the second source was handed %v, want the project", got)
	}
	if want := map[string]Result{"failing": {Candidates: 1}, "ok": {Candidates: 1}}; !maps.Equal(res, want) {
		t.Errorf("Pass = %v, want %v", res, want)
	}
}

func TestPassSeesLiveProjectsWithZones(t *testing.T) {
	f := newFixture(t)
	kolkata, utc, mars := f.project(t, "Asia/Kolkata"), f.project(t, ""), f.project(t, "Mars/Olympus")
	deleted := f.project(t, "Europe/Berlin")
	if _, err := f.pg.Exec(t.Context(), "update projects set deletion_time = now() where id = $1", deleted); err != nil {
		t.Fatal(err)
	}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	if _, err := f.svc.Pass(t.Context(), passNow); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	zones := make(map[string]string, len(got))
	for _, p := range got {
		zones[p.ID] = p.Loc.String()
	}
	// A zone this server can't load is judged in UTC.
	if want := map[string]string{kolkata: "Asia/Kolkata", utc: "UTC", mars: "UTC"}; !maps.Equal(zones, want) {
		t.Errorf("the source was handed %v, want %v", zones, want)
	}
}

// A pass cut short leaves out the projects it didn't get to. The next pass starts further on, so it isn't always the
// same ones.
func TestEachPassStartsAtAnotherProject(t *testing.T) {
	f := newFixture(t)
	want := []string{f.project(t, ""), f.project(t, ""), f.project(t, "")}
	var got []Project
	f.svc.sources = []source{runs("fake", nil, &got)}

	var first []string
	for i := range want {
		if _, err := f.svc.Pass(t.Context(), passNow.Add(time.Duration(i)*5*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("the source was handed %d projects, want %d", len(got), len(want))
		}
		first = append(first, got[0].ID)
	}
	slices.Sort(first)
	slices.Sort(want)
	if !slices.Equal(first, want) {
		t.Errorf("the passes started at %v, want each of %v", first, want)
	}
}

func TestByZoneSplitsABigZone(t *testing.T) {
	kolkata := mustLoad(t, "Asia/Kolkata")
	var projects []Project
	for i := range 5001 {
		projects = append(projects, Project{ID: fmt.Sprintf("utc%d", i), Loc: time.UTC})
	}
	projects = append(projects, Project{ID: "kolkata", Loc: kolkata})

	seen := map[string]string{} // each project's zone
	for _, z := range byZone(projects) {
		if len(z.ids) > 5000 {
			t.Errorf("a group of %d projects, want 5,000 at most", len(z.ids))
		}
		for _, id := range z.ids {
			seen[id] = z.loc.String()
		}
	}
	if len(seen) != len(projects) || seen["utc0"] != "UTC" || seen["utc5000"] != "UTC" || seen["kolkata"] != "Asia/Kolkata" {
		t.Errorf("%d projects in groups, want all %d, each in its zone", len(seen), len(projects))
	}
}

func TestEachSwitchReadsItsVariable(t *testing.T) {
	for on, want := range map[string]Config{
		"":                                 {},
		"PUG_TRAFFIC_SOURCE_NOTES_ENABLED": {TrafficSources: true},
		"PUG_TRAFFIC_GAP_NOTES_ENABLED":    {TrafficGaps: true},
	} {
		var got Config
		if err := envconfig.ProcessWith(t.Context(), &envconfig.Config{
			Target: &got, Lookuper: envconfig.MapLookuper(map[string]string{on: "true"}),
		}); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("with %q on, Config = %+v, want %+v", on, got, want)
		}
	}
}

func TestKeyDigest(t *testing.T) {
	const key = "referrer:news.example.com"
	d := keyDigest(key)
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(d) {
		t.Errorf("keyDigest(%q) = %q, want 12 hex digits", key, d)
	}
	if again := keyDigest(key); again != d {
		t.Errorf("keyDigest(%q) = %q, then %q", key, d, again)
	}
	if other := keyDigest("referrer:other.example.com"); other == d {
		t.Errorf("two keys share the digest %q", d)
	}
}

// Off, note writes nothing and counts what it would write: a note, or more of
// the live one the caller found.
func TestNoteCountsWhatItWouldWrite(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var res Result
	w := sourceWrite(project)
	for _, live := range []*coreannotations.PugNote{nil, {ID: xid.New().String(), Span: w.Span}} {
		w.Live = live
		if err := f.svc.note(t.Context(), false, w, &res); err != nil {
			t.Fatal(err)
		}
	}
	if want := (Result{Written: 1, Extended: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 0 {
		t.Errorf("%d notes stored with the switch off, want none", n)
	}
}

// On, note counts what the writer did: it writes a note, then extends it.
func TestNoteWritesThenExtends(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var res Result
	w := sourceWrite(project)
	if err := f.svc.note(t.Context(), true, w, &res); err != nil {
		t.Fatal(err)
	}
	live, err := f.notes.LivePugNote(t.Context(), project, w.Origin, w.GroupKey, w.EndedAfter)
	if err != nil || live == nil {
		t.Fatalf("LivePugNote = %+v, %v; want the note just written", live, err)
	}
	w.Live = live
	if err := f.svc.note(t.Context(), true, w, &res); err != nil {
		t.Fatal(err)
	}
	if want := (Result{Written: 1, Extended: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 1 {
		t.Errorf("%d notes stored, want one", n)
	}
}

// A note another write made or changed since the pass read the key is skipped,
// not a failure: the next pass reads it again.
func TestNoteSkipsANoteChangedSinceRead(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	w := sourceWrite(project)
	if _, _, err := f.notes.WritePugNote(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	// w read no note: the pass read the key before the write above.
	var res Result
	if err := f.svc.note(t.Context(), true, w, &res); err != nil {
		t.Fatalf("note: %v", err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 1 {
		t.Errorf("%d notes stored, want one", n)
	}
}

// A rebuild that began since the pass read the rollup skips the note, whichever
// source it is.
func TestNoteSkipsAnotherBuildsCounts(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	f.svc.build = "an earlier build"
	var res Result
	if err := f.svc.note(t.Context(), true, sourceWrite(project), &res); err != nil {
		t.Fatal(err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 0 {
		t.Errorf("%d notes stored, want none", n)
	}
}

// A project deleted since the pass read it is skipped, not a failure.
func TestNoteSkipsAProjectGone(t *testing.T) {
	f := newFixture(t)
	var res Result
	if err := f.svc.note(t.Context(), true, sourceWrite(xid.New().String()), &res); err != nil {
		t.Fatalf("note: %v", err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
}

// A group key holds a referrer domain, which a client sent, and a log is out
// of reach of any erasure: note logs the key's digest instead.
func TestNoteLogsTheKeysDigest(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var res Result
	for _, on := range []bool{false, true} {
		if err := f.svc.note(t.Context(), on, sourceWrite(project), &res); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(logs.String(), keyDigest("referrer:news.example.com")); got != 2 {
		t.Errorf("the key's digest is in %d log lines, want 2:\n%s", got, logs.String())
	}
	if strings.Contains(logs.String(), "news.example.com") {
		t.Errorf("the key is in the log:\n%s", logs.String())
	}
}

// A step that the deadline stops has said so. A ClickHouse read says it by the timeout of its connection, which has the
// pass's deadline too, or by the context's error, whichever comes first.
func TestCutShortIsSaidOnce(t *testing.T) {
	over, cancel := context.WithCancel(t.Context())
	cancel()
	refused := errors.New("refused")
	for _, c := range []struct {
		name string
		ctx  context.Context
		errs []error
		want int
	}{
		{"in time, with a failure", t.Context(), []error{refused}, 1},
		{"between steps", over, nil, 1},
		{"between steps, after a failure", over, []error{refused}, 2},
		{"during a step", over, []error{refused, fmt.Errorf("write note: %w", context.DeadlineExceeded)}, 2},
		{"during a read, by its connection", over, []error{errors.Join(refused, &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded})}, 1},
	} {
		if got := cutShort(c.ctx, "the test", c.errs); len(got) != c.want {
			t.Errorf("%s: %d errors, want %d: %v", c.name, len(got), c.want, got)
		}
	}
}
