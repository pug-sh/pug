package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/xid"

	"github.com/pug-sh/pug/internal/attribution"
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

// TestOneSurgeGetsANoteFromEachSource: an AI assistant sends a crowd to a new
// page, and makes the day the project's best. Each source notes what it saw,
// whatever the others noted.
func TestOneSurgeGetsANoteFromEachSource(t *testing.T) {
	f := newFixture(t)
	p := f.launchProject(t, "UTC")
	f.insert(t, tagged(landings(p, "surge", 40, 14, launchPath), attribution.PropReferrerDomain, "chatgpt.com")...)
	svc := f.service(Config{TrafficSources: true, TrafficGaps: true, Milestones: true, PageLaunches: true, CookielessShifts: true})
	if _, err := svc.Pass(t.Context(), at(14, 20, 5)); err != nil {
		t.Fatal(err)
	}

	rows, err := f.pg.Query(t.Context(), "select origin || ' ' || group_key from annotations where project_id = $1", p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{
		"ORIGIN_MILESTONE " + bestDayKey,
		"ORIGIN_MILESTONE " + firstAIKey,
		"ORIGIN_PAGE_LAUNCH " + pageKey(launchPath),
		"ORIGIN_TRAFFIC_SOURCE " + sourceKey("chatgpt.com"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("notes = %q, want %q", got, want)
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

// Off, note writes nothing and counts what it would write: the caller says
// whether it would extend a note.
func TestNoteCountsWhatItWouldWrite(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var res Result
	for _, extending := range []bool{false, true} {
		if err := f.svc.note(t.Context(), false, extending, sourceWrite(project), &res); err != nil {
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

// On, the writer says whether it extended a note, whatever the caller
// thought: another pass may have written one since the caller looked.
func TestNoteWritesThenExtends(t *testing.T) {
	f := newFixture(t)
	project := f.project(t, "")
	var res Result
	w := sourceWrite(project)
	if err := f.svc.note(t.Context(), true, false, w, &res); err != nil {
		t.Fatal(err)
	}
	live, err := f.notes.LivePugNote(t.Context(), project, w.Origin, w.GroupKey, w.EndedAfter)
	if err != nil || live == nil {
		t.Fatalf("LivePugNote = %+v, %v; want the note just written", live, err)
	}
	w.Live = live
	if err := f.svc.note(t.Context(), true, true, w, &res); err != nil {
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
	if err := f.svc.note(t.Context(), true, false, w, &res); err != nil {
		t.Fatalf("note: %v", err)
	}
	if want := (Result{Skipped: 1}); res != want {
		t.Errorf("note counted %+v, want %+v", res, want)
	}
	if n := f.countNotes(t, project); n != 1 {
		t.Errorf("%d notes stored, want one", n)
	}
}

// A project deleted since the pass read it is skipped, not a failure.
func TestNoteSkipsAProjectGone(t *testing.T) {
	f := newFixture(t)
	var res Result
	if err := f.svc.note(t.Context(), true, false, sourceWrite(xid.New().String()), &res); err != nil {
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
		if err := f.svc.note(t.Context(), on, false, sourceWrite(project), &res); err != nil {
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
