// Package tzx centralizes IANA timezone validation, normalization, and location
// loading shared across project creation (where a reporting zone is captured and
// stored) and the insights/dashboards query paths (where it aligns time-bucket
// boundaries and preset windows to the project's calendar).
//
// "" and "UTC" are UTC: the insights SQL names 'UTC' for them, as it names any
// other zone, so their buckets never follow the ClickHouse server's zone. Writes
// store UTC as StoredUTC. IsUTC still tells "" and "UTC" apart from StoredUTC,
// because with the 30-minute rollup off only those two read the daily rollup.
package tzx

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"time"
)

// nameRe restricts a zone name to the IANA charset. It is the injection guard for
// embedding a stored value directly in a ClickHouse toTimeZone() literal: a string
// matching this pattern cannot contain a quote or SQL metacharacter. It is
// deliberately simpler than full IANA grammar but admits every real zone name
// (e.g. "Asia/Kolkata", "America/Argentina/Buenos_Aires", "Etc/GMT+5").
var nameRe = regexp.MustCompile(`^[A-Za-z0-9_+/-]+$`)

// maxNameLen caps the stored/validated length, matching the proto string.max_len
// and the projects.reporting_timezone column width.
const maxNameLen = 64

// StoredUTC is how a write stores UTC: a named zone, so reads bucket it in SQL that names it.
const StoredUTC = "Etc/UTC"

// IsUTC reports whether name is empty or the literal "UTC", never StoredUTC: the
// zones the daily rollup serves while the 30-minute rollup is off.
func IsUTC(name string) bool {
	return name == "" || name == "UTC"
}

// ValidChars reports whether name is non-empty and matches the injection-safe IANA
// charset. It does not check that the zone actually exists.
func ValidChars(name string) bool {
	return len(name) <= maxNameLen && nameRe.MatchString(name)
}

// Normalize maps "" and "UTC" to StoredUTC and otherwise returns name unchanged. It
// does not validate; pair with Validate when the input is untrusted.
func Normalize(name string) string {
	if IsUTC(name) {
		return StoredUTC
	}
	return name
}

// Validate accepts ""/"UTC" (UTC) and otherwise requires the injection-safe charset
// and a loadable location. ClickHouse carries its own tz database, so a name accepted
// here but unknown there would surface as a query error at execution rather than here.
// It is Load with the resolved location discarded: the two share one validation ladder.
func Validate(name string) error {
	_, err := Load(name)
	return err
}

// Coerce returns the normalized name when it validates, otherwise StoredUTC. Use at
// lenient capture points (project creation, signup) where a malformed client value
// must never fail the operation. The fallback to UTC must not be fully silent: a
// rejected value is a real client bug (the proto already guards the charset, so what
// reaches here and fails is a charset-valid name no tz database knows), so we log it
// at warn level. It is client input, so no telemetry.RecordError (per telemetry.md).
func Coerce(ctx context.Context, name string) string {
	if err := Validate(name); err != nil {
		slog.WarnContext(ctx, "coercing invalid reporting timezone to UTC",
			slog.String("reporting_timezone", name))
		return StoredUTC
	}
	return Normalize(name)
}

// Load resolves name to a *time.Location for window alignment. ""/"UTC" yield
// time.UTC; any other value must validate. A malformed/unknown zone is an error.
func Load(name string) (*time.Location, error) {
	if IsUTC(name) {
		return time.UTC, nil
	}
	if !ValidChars(name) {
		return nil, fmt.Errorf("invalid timezone %q", name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", name, err)
	}
	return loc, nil
}

// DayStart returns when the day y-m-d starts in loc: its first instant, which
// isn't midnight when the clocks skip that, and is the first one when they show
// it twice. A day out of its month's range normalizes, as time.Date's does.
func DayStart(loc *time.Location, y int, m time.Month, d int) time.Time {
	y, m, d = time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Date()
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if t.Day() != d {
		// Go placed the skipped midnight on the day before: the day starts where
		// the skip ends.
		_, t = t.ZoneBounds()
	}
	if change, _ := t.ZoneBounds(); !change.IsZero() {
		// Of two midnights, Go picks the second east of UTC. The first is midnight
		// by the offset before the change, if that comes before the change.
		_, offset := t.Zone()
		_, before := change.Add(-time.Nanosecond).Zone()
		if first := t.Add(time.Duration(offset-before) * time.Second); first.Before(change) {
			t = first
		}
	}
	return t
}

// SinceMonday returns how many days ago the week of t began, by the calendar of t's zone: 0 on a Monday, 6 on a Sunday.
func SinceMonday(t time.Time) int { return (int(t.Weekday()) + 6) % 7 }

// OffsetsAligned reports whether every UTC offset loc takes over [from, to) is a
// whole multiple of step, and every change of offset in the window falls on a
// step-sized UTC grid. When both hold, and step divides an hour, every local hour
// and midnight in the window falls on that grid too, so buckets of that grid can
// be regrouped into the zone's hours, days, weeks and months. A change off the
// grid, such as America/St_Johns' at 00:01 local until 2011, would split a bucket
// between two local days.
func OffsetsAligned(loc *time.Location, step time.Duration, from, to time.Time) bool {
	for t := from.In(loc); t.Before(to); {
		if _, offset := t.Zone(); time.Duration(offset)*time.Second%step != 0 {
			return false
		}
		_, end := t.ZoneBounds()
		if end.IsZero() {
			return true
		}
		// Go 1.27.4, among other releases, ends a zone past its last listed
		// transition on 31 December of a leap year, at or before t itself. Walking
		// on from there would never finish.
		if !end.After(t) {
			return false
		}
		if end.Before(to) && !end.Equal(end.Truncate(step)) {
			return false
		}
		t = end
	}
	return true
}
