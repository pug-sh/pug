package bursts

import (
	"regexp"
	"strings"

	"github.com/pug-sh/pug/internal/attribution"
	"github.com/pug-sh/pug/internal/tzx"
)

// A note stores a setup's fields, and no erasure reaches a note, since it
// names no visitor. But a client can send its own $browser, $os or any other
// setup field, so each field is stored only when it has the shape of device
// metadata, and a field that doesn't is left out of the note's details and
// text. The setup's key and the reads still use the fields as reported, so
// this decides only what a note stores and shows, never how visitors group.
var (
	// nameShape is a browser or OS name, such as "Chrome Mobile WebView" or
	// "Mac OS X".
	nameShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 .-]{0,39}$`)
	// versionShape is a browser or OS version, such as "17.4.1" or "10_15_7".
	versionShape = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	// screenShape is a screen size, such as "1920x1080".
	screenShape = regexp.MustCompile(`^[0-9]{1,5}x[0-9]{1,5}$`)
)

func storedName(v string) *string    { return stored(v, nameShape.MatchString) }
func storedVersion(v string) *string { return stored(v, versionShape.MatchString) }
func storedScreen(v string) *string  { return stored(v, screenShape.MatchString) }

// storedTimeZone keeps a zone name the server's tz database knows. "Local"
// names the server's own zone, not one a visitor reported.
func storedTimeZone(v string) *string {
	return stored(v, func(v string) bool { return v != "Local" && tzx.Validate(v) == nil })
}

// storedHostname keeps a DNS name, with an optional trailing dot and an
// optional port.
func storedHostname(v string) *string { return stored(v, attribution.ValidHostname) }

// stored drops any NUL from v, which Postgres stores in neither text nor
// jsonb, and keeps it when it is left with fits' shape. A field the visitors
// didn't report, or one that doesn't fit, is left out.
func stored(v string, fits func(string) bool) *string {
	v = strings.ReplaceAll(v, "\x00", "")
	if v == "" || !fits(v) {
		return nil
	}
	return &v
}
