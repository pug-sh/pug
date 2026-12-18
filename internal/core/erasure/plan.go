package erasure

import (
	"math"
	"strings"
)

// frozen is a request whose identifiers are frozen, ready for a batch.
type frozen struct {
	id, projectID string
	profileID     string // empty when the request has no profile
	ids           []string
}

// limits bound a batch.
type limits struct {
	tuples     int // tuples in a statement
	bytes      int // a statement's text once its values are bound
	statements int // statements in a batch, unless its first request alone needs more
}

// defaultLimits keep a statement to 1,000 tuples and 128 KiB, inside ClickHouse's 256 KiB
// max_query_size, and a batch to 10 statements, which bounds how many deletes one pass adds to a
// table.
var defaultLimits = limits{tuples: 1000, bytes: 128 << 10, statements: 10}

// batchIDLen is the length of a batch id, an xid. A statement is measured as if its batch id were
// that long.
const batchIDLen = 20

// placement is where a batch put a request: in the count statements from first, the same numbers
// on every table.
type placement struct {
	id           string
	first, count int
	noProfile    bool // the request has no profile, so it has nothing on profile_aliases
}

// plan is a batch before it is created.
type plan struct {
	placed     []placement // in the order of the requests
	statements int         // the numbers the batch uses, 0 to statements-1
	failed     []refusal   // requests no batch takes, in the order of the requests
}

// refusal is a request a batch fails, and why.
type refusal struct {
	id    string
	cause error
}

// planBatch numbers the statements of a batch for reqs, taken in order, oldest first. Requests
// share a statement while it stays within lim.tuples tuples and lim.bytes of text on every table.
// A request too big for a statement of its own gets consecutive statements of its own, and the
// next request starts a new one. The batch ends before the first request that would take it past
// lim.statements, unless no request is placed yet: that one gets every statement it needs. It
// also ends before a request it can no longer hold that a batch can hold from statement 0, whose
// marker is shorter, so the next batch starts with it. A request no batch takes goes in failed,
// with why: one with no identifiers, which a pass would read as done on every table, and one
// with an identifier too long for any statement.
func planBatch(reqs []frozen, lim limits) plan {
	var p plan
	var cur *filling // the statement requests can still join; nil when there is none
	for _, r := range reqs {
		if len(r.ids) == 0 {
			p.failed = append(p.failed, refusal{r.id, errNoIdentifiers})
			continue
		}
		noProfile := r.profileID == ""
		if cur != nil && cur.fits(r, lim) {
			cur.add(r)
			p.placed = append(p.placed, placement{id: r.id, first: cur.n, count: 1, noProfile: noProfile})
			continue
		}
		n := p.statements
		if f := newFilling(n); f.fits(r, lim) {
			if n >= lim.statements && len(p.placed) > 0 {
				break
			}
			f.add(r)
			cur = f
			p.placed = append(p.placed, placement{id: r.id, first: n, count: 1, noProfile: noProfile})
			p.statements = n + 1
			continue
		}
		count, ok := split(r, n, lim)
		if !ok {
			if len(p.placed) > 0 && placeable(r, lim) {
				break
			}
			p.failed = append(p.failed, refusal{r.id, errTooLong})
			continue
		}
		if n+count > lim.statements && len(p.placed) > 0 {
			break
		}
		cur = nil
		p.placed = append(p.placed, placement{id: r.id, first: n, count: count, noProfile: noProfile})
		p.statements = n + count
	}
	return p
}

// placeable reports whether a batch can hold r from its statement 0, in one statement or in
// statements of its own. The freeze fails a request that isn't before deleting anything, and the
// planner fails only a request that isn't: a batch that can't hold one further on ends before it.
func placeable(r frozen, lim limits) bool {
	if newFilling(0).fits(r, lim) {
		return true
	}
	_, ok := split(r, 0, lim)
	return ok
}

// statementPairs is what request r puts in statement n on t, when its identifiers take the count
// statements from first. On profile_aliases it is r's profile, in the first of them only. On the
// other tables it is r's identifiers, divided evenly over the count statements in their frozen
// order. It depends on nothing else, so a pass that rebuilds a statement gets the pairs the batch
// was planned with.
func statementPairs(t table, r frozen, first, count, n int) []pair {
	k := n - first
	if k < 0 || k >= count {
		return nil
	}
	if t.byProfile {
		return profilePairs(r, k)
	}
	return identifierPairs(r, k, count)
}

// identifierPairs is part k of r's identifiers divided evenly into count parts.
func identifierPairs(r frozen, k, count int) []pair {
	ids := r.ids[k*len(r.ids)/count : (k+1)*len(r.ids)/count]
	ps := make([]pair, len(ids))
	for i, id := range ids {
		ps[i] = pair{r.projectID, id}
	}
	return ps
}

// profilePairs is r's profile, in part 0 of r's statements only.
func profilePairs(r frozen, k int) []pair {
	if k > 0 || r.profileID == "" {
		return nil
	}
	return []pair{{r.projectID, r.profileID}}
}

// split is how many statements of its own r takes from n: the fewest, its identifiers divided
// evenly over them, that keep each within lim. ok is false when an identifier is too long for a
// statement on its own.
func split(r frozen, n int, lim limits) (count int, ok bool) {
	batchID := strings.Repeat("x", batchIDLen)
	ids := len(r.ids)
	count = max(2, (ids+lim.tuples-1)/lim.tuples)
	for count <= ids {
		over := 0.0 // the most a statement's text passes lim.bytes by, as a ratio
		for k := range count {
			for _, t := range tables {
				ps := statementPairs(t, r, n, count, n+k)
				if len(ps) == 0 {
					continue
				}
				q, args := deleteStatement(t, batchID, n+k, ps)
				if l := renderedLen(q, args); l > lim.bytes {
					over = max(over, float64(l)/float64(lim.bytes))
				}
			}
		}
		if over == 0 {
			return count, true
		}
		if count == ids {
			break // one identifier a statement, and one is still too long
		}
		count = min(ids, max(count+1, int(math.Ceil(float64(count)*over))))
	}
	return 0, false
}

// emptyLen is the length of statement n on t with nothing in its lists, its batch id as long as
// an xid.
func emptyLen(t table, n int) int {
	q, args := deleteStatement(t, strings.Repeat("x", batchIDLen), n, nil)
	return renderedLen(q, args)
}

// filling is the statement requests can still join, and what it holds so far.
type filling struct {
	n         int
	byKey     lists // what it holds on the tables keyed by identifier
	byProfile lists // what it holds on profile_aliases
	empty     []int // each table's emptyLen
}

func newFilling(n int) *filling {
	f := &filling{n: n, empty: make([]int, len(tables))}
	for i, t := range tables {
		f.empty[i] = emptyLen(t, n)
	}
	return f
}

// fits reports whether r can join f and keep it within lim on every table.
func (f *filling) fits(r frozen, lim limits) bool {
	keyLen, keyTuples := f.byKey.with(identifierPairs(r, 0, 1))
	profileLen, profileTuples := f.byProfile.with(profilePairs(r, 0))
	if keyTuples > lim.tuples || profileTuples > lim.tuples {
		return false
	}
	for i, t := range tables {
		l := keyLen
		if t.byProfile {
			if profileTuples == 0 {
				continue // nothing on profile_aliases, so no statement there
			}
			l = profileLen
		}
		if f.empty[i]+l > lim.bytes {
			return false
		}
	}
	return true
}

func (f *filling) add(r frozen) {
	f.byKey.add(identifierPairs(r, 0, 1))
	f.byProfile.add(profilePairs(r, 0))
}

// lists follows what where binds for a statement as pairs join it: each distinct project, key
// value and tuple, and the lengths of their literals. It measures the statement without rendering
// it, which would take time in the square of its size.
type lists struct {
	projects, keys               map[string]bool
	tuples                       map[pair]bool
	projectLen, keyLen, tupleLen int // the literals' lengths, summed; a tuple's are its two
}

// join adds p, unless the lists hold it already.
func (l *lists) join(p pair) {
	if l.projects == nil {
		l.projects, l.keys, l.tuples = map[string]bool{}, map[string]bool{}, map[pair]bool{}
	}
	if !l.projects[p.project] {
		l.projects[p.project] = true
		l.projectLen += literalLen(p.project)
	}
	if !l.keys[p.id] {
		l.keys[p.id] = true
		l.keyLen += literalLen(p.id)
	}
	if !l.tuples[p] {
		l.tuples[p] = true
		l.tupleLen += literalLen(p.project) + literalLen(p.id)
	}
}

func (l *lists) add(ps []pair) {
	for _, p := range ps {
		l.join(p)
	}
}

// len is what the lists add to their statement's text with them empty.
func (l *lists) len() int {
	return measure(l.projectLen, len(l.projects), l.keyLen, len(l.keys), l.tupleLen, len(l.tuples))
}

// with is what len and the number of tuples would be with ps joined. l doesn't change.
func (l *lists) with(ps []pair) (length, tuples int) {
	var d lists // ps, each once
	d.add(ps)
	nProjects, nKeys, nTuples := len(l.projects), len(l.keys), len(l.tuples)
	projectLen, keyLen, tupleLen := l.projectLen, l.keyLen, l.tupleLen
	for p := range d.projects {
		if !l.projects[p] {
			nProjects++
			projectLen += literalLen(p)
		}
	}
	for k := range d.keys {
		if !l.keys[k] {
			nKeys++
			keyLen += literalLen(k)
		}
	}
	for t := range d.tuples {
		if !l.tuples[t] {
			nTuples++
			tupleLen += literalLen(t.project) + literalLen(t.id)
		}
	}
	return measure(projectLen, nProjects, keyLen, nKeys, tupleLen, nTuples), nTuples
}

// measure is what three lists add to a statement's text: their literals, each tuple's
// parentheses and comma, and ", " between the items of each list.
func measure(projectLen, projects, keyLen, keys, tupleLen, tuples int) int {
	return joined(projectLen, projects) + joined(keyLen, keys) + joined(tupleLen+4*tuples, tuples)
}

// joined is the length of n items, size in all, separated by ", ".
func joined(size, n int) int {
	if n == 0 {
		return 0
	}
	return size + 2*(n-1)
}
