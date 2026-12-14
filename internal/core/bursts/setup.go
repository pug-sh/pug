package bursts

import (
	"crypto/sha256"
	"encoding/hex"
)

// Setup is what a burst's new visitors share: the site they landed on and the
// device they reported.
type Setup struct{ Hostname, Browser, BrowserVersion, OS, OSVersion, ScreenSize, TimeZone string }

// Key names the setup across passes, so a later pass finds its note: the
// lowercase hex sha256 of the seven fields in declaration order, each followed
// by one zero byte, so moving characters from one field to the next changes it.
func (s Setup) Key() string {
	h := sha256.New()
	for _, field := range []string{s.Hostname, s.Browser, s.BrowserVersion, s.OS, s.OSVersion, s.ScreenSize, s.TimeZone} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
