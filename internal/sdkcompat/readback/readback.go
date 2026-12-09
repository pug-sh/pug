// Package readback reads what a replay wrote straight from the stores of the server under test,
// and holds it to what the SDK sent. It reads ClickHouse itself rather than the read API, so a
// value the read API reshapes on the way out still reads as it was stored.
package readback

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/pug-sh/pug/internal/crawler"
	"github.com/pug-sh/pug/internal/sdkcompat/expect"
)

// Stores is where the server under test keeps one project's events and profiles.
type Stores struct {
	CH        driver.Conn
	ProjectID string
}

// pollEvery is how often Check reads the stores again.
const pollEvery = 500 * time.Millisecond

// Settled reports whether the stores show what the exchanges up to upTo wrote: each event they
// accepted, each profile with the traits they set, and each profile they erased gone, with the
// events it had before the erasure. It reads the stores once.
func Settled(ctx context.Context, s Stores, o expect.Outcome, upTo int) (bool, error) {
	w := wantsFor(o, upTo)
	if err := w.read(ctx, s); err != nil {
		return false, err
	}
	return w.settled(), nil
}

// Check holds the stores to what the whole capture wrote. It reads them every half second until
// they show it or limit passes, and returns what they never showed: an event or a profile not
// stored, or stored otherwise than sent, and one an erasure took still stored. What no read
// reached is not reported item by item: why the reads failed is.
func Check(ctx context.Context, s Stores, o expect.Outcome, shift, limit time.Duration) []string {
	w := wantsFor(o, math.MaxInt)
	readCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// storeErr is why the last read failed, unless the limit cut that read short; lastErr is why
	// it failed, whatever the reason.
	var storeErr, lastErr error
	for {
		lastErr = w.read(readCtx, s)
		if lastErr == nil || readCtx.Err() == nil {
			storeErr = lastErr
		}
		if w.settled() || !sleep(readCtx, pollEvery) {
			break
		}
	}
	if !w.settled() && ctx.Err() != nil {
		return []string{"the read-back stopped before the stores settled: " + context.Cause(ctx).Error()}
	}
	problems, unread := w.problems(shift, duration(limit))
	switch {
	case storeErr != nil:
		problems = append(problems, "reading the stores: "+storeErr.Error())
	case unread > 0 && lastErr != nil:
		problems = append(problems, "reading the stores: "+lastErr.Error())
	}
	return problems
}

// wants is what the stores should show once some exchanges are applied, and what the reads so
// far found of it.
type wants struct {
	events   []*eventWant
	profiles []*profileWant
}

// eventWant is an accepted event the stores should keep, or one an erasure should have taken.
type eventWant struct {
	ev       expect.Event
	id       string
	erasedBy int    // the exchange whose erasure takes it; -1 for one the stores keep
	erased   string // the external ID that erasure named
	read     bool   // a read has looked for it
	row      *EventRow
}

func (e *eventWant) settled() bool { return e.read && (e.row != nil) == (e.erasedBy < 0) }

// profileWant is a profile the stores should hold with the traits its identifies set, or one an
// erasure should have taken.
type profileWant struct {
	identify   expect.Identify // the profile's identifies merged, a later trait winning
	where      string
	erased     bool
	read       bool // a read has looked for it
	found      bool
	mismatches []string // CompareProfile's, at the last read
}

func (p *profileWant) settled() bool {
	if p.erased {
		return p.read && !p.found
	}
	return p.read && p.found && len(p.mismatches) == 0
}

func (w *wants) settled() bool {
	for _, e := range w.events {
		if !e.settled() {
			return false
		}
	}
	for _, p := range w.profiles {
		if !p.settled() {
			return false
		}
	}
	return true
}

// wantsFor is what the stores should show once the exchanges up to upTo are applied. As the
// hosted check does, it skips an event whose distinct ID an erasure took, and the identifies of
// an erased profile. An erasure takes the events of the external ID it names that came before
// it, found by the distinct ID they are stored under, so those must be gone. The events of an
// anonymous ID an identify merged into the profile it finds through profile_aliases, which
// another worker writes and may not have yet: those, and events sent after the erasure, are
// waited for neither way.
func wantsFor(o expect.Outcome, upTo int) *wants {
	cut := through(o, upTo)
	skipped := cut.ErasedIDs()
	// The exchange of each erased external ID's first erasure, unless an erasure before it already
	// took the ID as an alias, which may have taken its events or not.
	removed := map[string]int{}
	seen := map[string]bool{}
	for _, e := range cut.Erased {
		if seen[e.ExternalID] {
			continue
		}
		seen[e.ExternalID] = true
		if !through(o, e.Exchange-1).ErasedIDs()[e.ExternalID] {
			removed[e.ExternalID] = e.Exchange
		}
	}

	w := &wants{}
	for _, ev := range cut.Accepted {
		e := &eventWant{ev: ev, id: str(ev.Msg, "event_id"), erasedBy: -1}
		if d := str(ev.Msg, "distinct_id"); skipped[d] {
			// The server stores a crawler's request under a crawler- ID, whatever it named.
			by, ok := removed[d]
			if !ok || ev.Exchange >= by || str(ev.Msg, "kind") == crawler.EventKind {
				continue
			}
			e.erasedBy, e.erased = by, d
		}
		w.events = append(w.events, e)
	}

	erased := map[string]bool{}
	for _, e := range cut.Erased {
		erased[e.ExternalID] = true
	}
	byID := map[string]*profileWant{}
	exchanges := map[string][]string{}
	for _, id := range cut.Identified {
		if erased[id.ExternalID] {
			continue
		}
		p := byID[id.ExternalID]
		if p == nil {
			p = &profileWant{identify: expect.Identify{Exchange: id.Exchange, ExternalID: id.ExternalID,
				Traits: &structpb.Struct{Fields: map[string]*structpb.Value{}}}}
			byID[id.ExternalID] = p
			w.profiles = append(w.profiles, p)
		}
		maps.Copy(p.identify.Traits.Fields, id.Traits.GetFields())
		if n := strconv.Itoa(id.Exchange); !slices.Contains(exchanges[id.ExternalID], n) {
			exchanges[id.ExternalID] = append(exchanges[id.ExternalID], n)
		}
	}
	for _, p := range w.profiles {
		ex := exchanges[p.identify.ExternalID]
		label := "exchange"
		if len(ex) > 1 {
			label = "exchanges"
		}
		p.where = fmt.Sprintf("profile %q (identified by %s %s)", p.identify.ExternalID, label, strings.Join(ex, ", "))
	}
	for _, e := range cut.Erased {
		if erased[e.ExternalID] {
			delete(erased, e.ExternalID) // once each, at its first erasure
			w.profiles = append(w.profiles, &profileWant{identify: expect.Identify{Exchange: e.Exchange, ExternalID: e.ExternalID},
				erased: true, where: fmt.Sprintf("profile %q, which exchange %d erased", e.ExternalID, e.Exchange)})
		}
	}
	return w
}

// through is what the exchanges up to upTo produced of o.
func through(o expect.Outcome, upTo int) expect.Outcome {
	return expect.Outcome{
		Accepted:   slices.DeleteFunc(slices.Clone(o.Accepted), func(e expect.Event) bool { return e.Exchange > upTo }),
		Identified: slices.DeleteFunc(slices.Clone(o.Identified), func(id expect.Identify) bool { return id.Exchange > upTo }),
		Erased:     slices.DeleteFunc(slices.Clone(o.Erased), func(e expect.Erasure) bool { return e.Exchange > upTo }),
	}
}

// read reads what has not settled, and records what it found. What an erasure should have taken
// is read every time, settled or not: the worker may insert an accepted event after its erasure
// ran, so only the last read can say it is gone. Events and profiles are read apart, and a read
// that fails records nothing, so what it would have read stays as it was.
func (w *wants) read(ctx context.Context, s Stores) error {
	var events []*eventWant
	var ids []string
	for _, e := range w.events {
		if !e.settled() || e.erasedBy >= 0 {
			events, ids = append(events, e), append(ids, e.id)
		}
	}
	rows, eventsErr := ReadEvents(ctx, s, ids)
	if eventsErr == nil {
		for _, e := range events {
			e.read, e.row = true, nil
			if r, ok := rows[e.id]; ok {
				e.row = &r
			}
		}
	}

	var profiles []*profileWant
	var externalIDs []string
	for _, p := range w.profiles {
		if !p.settled() || p.erased {
			profiles, externalIDs = append(profiles, p), append(externalIDs, p.identify.ExternalID)
		}
	}
	stored, profilesErr := ReadProfiles(ctx, s, externalIDs)
	if profilesErr == nil {
		for _, p := range profiles {
			props, ok := stored[p.identify.ExternalID]
			p.read, p.found, p.mismatches = true, ok, nil
			if ok && !p.erased {
				p.mismatches = CompareProfile(p.identify, props)
			}
		}
	}
	return cmp.Or(eventsErr, profilesErr)
}

// problems is what the stores, as last read, don't show, each waited for until after; and how
// many items no read reached.
func (w *wants) problems(shift time.Duration, after string) (problems []string, unread int) {
	for _, e := range w.events {
		where := fmt.Sprintf("exchange %d, event %d (%s)", e.ev.Exchange, e.ev.Index, e.id)
		switch {
		case !e.read:
			unread++
		case e.erasedBy >= 0:
			if e.row != nil {
				problems = append(problems, fmt.Sprintf("%s: still stored after %s, though exchange %d erased %q", where, after, e.erasedBy, e.erased))
			}
		case e.row == nil:
			problems = append(problems, where+": not stored after "+after)
		default:
			for _, p := range CompareEvent(e.ev, *e.row, shift) {
				problems = append(problems, where+": "+p)
			}
		}
	}
	for _, p := range w.profiles {
		switch {
		case !p.read:
			unread++
		case p.erased:
			if p.found {
				problems = append(problems, p.where+": still stored after "+after)
			}
		case !p.found:
			problems = append(problems, p.where+": not stored after "+after)
		default:
			for _, m := range p.mismatches {
				problems = append(problems, p.where+": "+m)
			}
		}
	}
	return problems, unread
}

// duration writes d as a person would: "1m", not "1m0s".
func duration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// sleep waits d, and reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
