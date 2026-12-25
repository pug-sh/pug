package bursts

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Setup is what a burst's new visitors share: the site they landed on and the
// device they reported.
type Setup struct{ Hostname, Browser, BrowserVersion, OS, OSVersion, ScreenSize, TimeZone string }

// Key names the setup across passes, so a later pass finds its note: the
// lowercase hex sha256 of the seven fields in declaration order, each written
// as its length in decimal, a colon and its bytes. The length says where each
// field ends, so no two setups hash the same bytes, even when a client sends
// a NUL in a field.
func (s Setup) Key() string {
	h := sha256.New()
	for _, field := range []string{s.Hostname, s.Browser, s.BrowserVersion, s.OS, s.OSVersion, s.ScreenSize, s.TimeZone} {
		h.Write([]byte(strconv.Itoa(len(field)) + ":" + field))
	}
	return hex.EncodeToString(h.Sum(nil))
}
