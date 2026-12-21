package erasure

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// request is a frozen request in project p1, with a profile and n identifiers.
func request(id string, n int) frozen {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-%d", id, i)
	}
	return frozen{id: id, projectID: "p1", profileID: "pr-" + id, ids: ids}
}

func TestPlanBatch(t *testing.T) {
	roomy := limits{tuples: 1000, bytes: 1 << 20, statements: 10}
	twoTuples := limits{tuples: 2, bytes: 1 << 20, statements: 10}
	noProfile := request("r2", 1)
	noProfile.profileID = ""
	tooLong := request("r2", 2)
	tooLong.ids[1] = strings.Repeat("x", 2000)
	tests := []struct {
		name string
		reqs []frozen
		lim  limits
		want plan
	}{
		{
			name: "small requests share a statement",
			reqs: []frozen{request("r1", 1), request("r2", 1), request("r3", 1)},
			lim:  roomy,
			want: plan{placed: []placement{{"r1", 0, 1, false}, {"r2", 0, 1, false}, {"r3", 0, 1, false}}, statements: 1},
		},
		{
			name: "a request that doesn't fit opens the next statement",
			reqs: []frozen{request("r1", 1), request("r2", 1), request("r3", 1)},
			lim:  twoTuples,
			want: plan{placed: []placement{{"r1", 0, 1, false}, {"r2", 0, 1, false}, {"r3", 1, 1, false}}, statements: 2},
		},
		{
			name: "a request too big for one statement gets numbers of its own",
			reqs: []frozen{request("r1", 1), request("r2", 5), request("r3", 1)},
			lim:  twoTuples,
			want: plan{placed: []placement{{"r1", 0, 1, false}, {"r2", 1, 3, false}, {"r3", 4, 1, false}}, statements: 5},
		},
		{
			name: "an identifier too long for any statement fails its request",
			reqs: []frozen{request("r1", 1), tooLong, request("r3", 1)},
			lim:  limits{tuples: 1000, bytes: 1000, statements: 10},
			want: plan{placed: []placement{{"r1", 0, 1, false}, {"r3", 0, 1, false}}, statements: 1, failed: []refusal{{"r2", errTooLong}}},
		},
		{
			// Oldest first: r4 would fit in statement 1, but waits behind r3.
			name: "the batch ends at the first request past its statements",
			reqs: []frozen{request("r1", 1), request("r2", 1), request("r3", 3), request("r4", 1)},
			lim:  limits{tuples: 2, bytes: 1 << 20, statements: 2},
			want: plan{placed: []placement{{"r1", 0, 1, false}, {"r2", 0, 1, false}}, statements: 1},
		},
		{
			name: "a first request gets every statement it needs",
			reqs: []frozen{request("r1", 12), request("r2", 1)},
			lim:  limits{tuples: 1, bytes: 1 << 20, statements: 10},
			want: plan{placed: []placement{{"r1", 0, 12, false}}, statements: 12},
		},
		{
			name: "a request without a profile",
			reqs: []frozen{request("r1", 1), noProfile},
			lim:  roomy,
			want: plan{placed: []placement{{"r1", 0, 1, false}, {"r2", 0, 1, true}}, statements: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := planBatch(tt.reqs, tt.lim)
			if !slices.Equal(got.placed, tt.want.placed) {
				t.Errorf("placed %+v, want %+v", got.placed, tt.want.placed)
			}
			if got.statements != tt.want.statements {
				t.Errorf("statements %d, want %d", got.statements, tt.want.statements)
			}
			if !slices.Equal(got.failed, tt.want.failed) {
				t.Errorf("failed %v, want %v", got.failed, tt.want.failed)
			}
		})
	}
}

// A request split over statements of its own puts each identifier in exactly one of them, and its
// profile in the first only. The split depends on nothing but the request and its numbers, so a
// pass that rebuilds one of its statements gets what the batch was planned with.
// Statement 10's marker is a digit longer than statement 9's. A request that fits a statement at
// the start of a batch but not as statement 10 waits for the next batch: failing it would leave
// its ClickHouse rows after the freeze deleted its Postgres rows.
func TestPlanLeavesARequestTheNextBatchCanHold(t *testing.T) {
	lim, idLen := digitEdge(t)
	var reqs []frozen
	for i := range lim.statements + 1 {
		reqs = append(reqs, frozen{
			id:        fmt.Sprintf("r%d", i),
			projectID: "p",
			ids:       []string{fmt.Sprintf("%03d", i) + strings.Repeat("x", idLen-3)},
		})
	}

	p := planBatch(reqs, lim)

	if len(p.failed) != 0 {
		t.Errorf("failed %v, want none: the last request fits the next batch", p.failed)
	}
	if len(p.placed) != lim.statements || p.statements != lim.statements {
		t.Errorf("placed %d requests in %d statements, want %d in %d", len(p.placed), p.statements, lim.statements, lim.statements)
	}
}

// digitEdge finds limits with 10 statements a batch, and the length of an identifier a statement
// holds as statement 0 but not as statement 10. Two such identifiers can't share a statement.
func digitEdge(t *testing.T) (limits, int) {
	t.Helper()
	for bytes := 600; bytes < 610; bytes++ {
		lim := limits{tuples: 1000, bytes: bytes, statements: 10}
		for l := 4; l < bytes; l++ {
			r := frozen{projectID: "p", ids: []string{strings.Repeat("x", l)}}
			if newFilling(0).fits(r, lim) && !newFilling(10).fits(r, lim) {
				return lim, l
			}
		}
	}
	t.Fatal("no identifier length fits statement 0 but not statement 10")
	return limits{}, 0
}

func TestStatementPairsOfASplitRequest(t *testing.T) {
	r := request("r1", 5)
	events, aliases := named(t, "events"), named(t, "profile_aliases")
	var ids []string
	for n := 1; n <= 3; n++ {
		ps := statementPairs(events, r, 1, 3, n)
		if len(ps) == 0 || len(ps) > 2 {
			t.Errorf("statement %d holds %d identifiers, want 1 or 2", n, len(ps))
		}
		for _, p := range ps {
			if p.project != "p1" {
				t.Errorf("statement %d names project %q", n, p.project)
			}
			ids = append(ids, p.id)
		}
		var want []pair
		if n == 1 {
			want = []pair{{"p1", "pr-r1"}}
		}
		if got := statementPairs(aliases, r, 1, 3, n); !slices.Equal(got, want) {
			t.Errorf("profile_aliases statement %d holds %v, want %v", n, got, want)
		}
	}
	if !slices.Equal(ids, r.ids) {
		t.Errorf("the statements hold %q, want each of %q once", ids, r.ids)
	}
	for _, n := range []int{0, 4} {
		if ps := statementPairs(events, r, 1, 3, n); len(ps) != 0 {
			t.Errorf("statement %d, outside the request's, holds %v", n, ps)
		}
	}
}

// statementOf is statement n as a pass queues it on t: what each request holding n puts there.
func statementOf(t table, reqs []frozen, p plan, n int) []pair {
	byID := map[string]frozen{}
	for _, r := range reqs {
		byID[r.id] = r
	}
	var pairs []pair
	for _, pl := range p.placed {
		pairs = append(pairs, statementPairs(t, byID[pl.id], pl.first, pl.count, n)...)
	}
	return pairs
}

// Each identifier is bound twice in a statement, in its list and in its tuple, so with long
// identifiers full of characters that escape, the bytes bind long before the tuples do.
func TestPlanCountsTheWholeStatement(t *testing.T) {
	projects := []string{"d4ukprj0vbnh0oq2ag00", "d4ukprj0vbnh0oq2ag01", "d4ukprj0vbnh0oq2ag02"}
	reqs := make([]frozen, 2000)
	for i := range reqs {
		reqs[i] = frozen{
			id:        fmt.Sprintf("r%d", i),
			projectID: projects[i%3],
			profileID: fmt.Sprintf("d4ukprof0vbnh0o%05d", i),
			ids:       []string{strings.Repeat(`'\`, 90) + fmt.Sprintf("%020d", i)}, // 200 characters, 382 bound
		}
	}
	p := planBatch(reqs, defaultLimits)
	if p.statements != defaultLimits.statements || len(p.failed) != 0 {
		t.Fatalf("planned %d statements and %d failed, want %d and none", p.statements, len(p.failed), defaultLimits.statements)
	}
	const batchID = "d4ukbat0vbnh0oq2ag00" // as long as an xid, as a pass's batch id is
	// A tuple binds its project's 22 bytes, its identifier's 382, and 6 of parentheses and commas.
	onlyTuples := 131072 / (22 + 382 + 6)
	next := 0 // the first request statement n doesn't hold
	for n := range p.statements {
		held := 0
		for _, pl := range p.placed {
			if pl.first == n {
				held++
			}
		}
		next += held
		if held < onlyTuples*4/10 || held > onlyTuples*6/10 {
			t.Errorf("statement %d holds %d requests; counting the tuples alone would fit %d", n, held, onlyTuples)
		}
		after := reqs[next]
		over := false
		for _, tb := range tables {
			pairs := statementOf(tb, reqs, p, n)
			q, args := deleteStatement(tb, batchID, n, pairs)
			if l := renderedLen(q, args); l > defaultLimits.bytes {
				t.Errorf("statement %d on %s binds to %d bytes, past %d", n, tb.name, l, defaultLimits.bytes)
			}
			q, args = deleteStatement(tb, batchID, n, append(pairs, statementPairs(tb, after, n, 1, n)...))
			if renderedLen(q, args) > defaultLimits.bytes {
				over = true
			}
		}
		if !over {
			t.Errorf("statement %d could have held %s too", n, after.id)
		}
	}
}

// lists counts, as pairs join a statement, exactly what they add to its rendering.
func TestListsMeasureTheRendering(t *testing.T) {
	batchID := strings.Repeat("b", batchIDLen)
	pairs := []pair{{"p1", "a"}, {"p1", `b'\`}, {"p2", "a"}, {"p1", "a"}, {"p2", "c\x00"}, {"p3", ""}, {"p1", `b'\`}}
	for _, tb := range tables {
		var l lists
		for i := range pairs {
			q, args := deleteStatement(tb, batchID, 7, pairs[:i+1])
			want := renderedLen(q, args)
			before := l.len()
			if got, _ := l.with(pairs[i : i+1]); emptyLen(tb, 7)+got != want {
				t.Errorf("%s, pair %d: with says %d bytes, the rendering is %d", tb.name, i, emptyLen(tb, 7)+got, want)
			}
			if l.len() != before {
				t.Errorf("%s, pair %d: with changed the lists", tb.name, i)
			}
			l.add(pairs[i : i+1])
			if got := emptyLen(tb, 7) + l.len(); got != want {
				t.Errorf("%s, pair %d: the lists say %d bytes, the rendering is %d", tb.name, i, got, want)
			}
		}
	}
}

// A request at the alias cap fits a batch even when every identifier is as long as ingest allows,
// so the cap, not the batch, is what fails a request for its aliases.
func TestARequestAtTheAliasCapFitsABatch(t *testing.T) {
	const ingestMax = 255
	r := frozen{id: "r1", projectID: strings.Repeat("p", 20), profileID: strings.Repeat("q", ingestMax)}
	r.ids = append(r.ids, strings.Repeat("e", ingestMax), r.profileID)
	for i := range maxAliases {
		r.ids = append(r.ids, fmt.Sprintf("%05d", i)+strings.Repeat("a", ingestMax-5))
	}
	if !placeable(r, defaultLimits) {
		t.Errorf("a request with %d identifiers of %d characters doesn't fit a batch", len(r.ids), ingestMax)
	}
	p := planBatch([]frozen{r}, defaultLimits)
	if len(p.placed) != 1 || p.statements > defaultLimits.statements {
		t.Errorf("planned %v in %d statements, want one request in at most %d", p.placed, p.statements, defaultLimits.statements)
	}
}
