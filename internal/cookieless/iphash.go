package cookieless

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
)

// ipHashDomain separates HashIP's input from DistinctID's, so neither hash can be
// derived from the other for the same request.
const ipHashDomain = "recordings-ip"

// HashIP keys session replay's per-IP flood brake: base64url-unpadded(HMAC-SHA256(
// salt_day, "recordings-ip" || 0x00 || project || 0x00 || ip)[:16]). Like a cookieless
// id it stops being linkable to the IP once the day's salt expires, and the IP is
// a hash input only, never stored or returned.
func (r *Resolver) HashIP(ctx context.Context, day Day, projectID, ip string) (string, error) {
	salt, err := r.saltForDay(ctx, day)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(ipHashDomain))
	mac.Write([]byte{0})
	mac.Write([]byte(projectID))
	mac.Write([]byte{0})
	mac.Write([]byte(ip))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16]), nil
}
