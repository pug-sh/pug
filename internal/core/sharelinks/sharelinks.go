// Package sharelinks guards a link that anyone can open, such as a shared dashboard's: its password, the token that a
// browser goes on with after the right one, and how many wrong ones it takes.
package sharelinks

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
)

// viewerFor is how long a browser stays in after the right password.
const viewerFor = 7 * 24 * time.Hour

// How many wrong passwords a link takes: from one address, and from all of them, since an address is easily changed.
const (
	addressTries  = 5
	addressWindow = 15 * time.Minute
	linkTries     = 50
	linkWindow    = 24 * time.Hour
)

var (
	ErrLocked        = errors.New("sharelinks: the link needs its password")
	ErrWrongPassword = errors.New("sharelinks: wrong password")
	ErrTooManyTries  = errors.New("sharelinks: too many wrong passwords")
)

// Link is a shared link: the secret in its address, and its password's hash, empty for a link without a password.
type Link struct {
	Token        string
	PasswordHash string
}

// NewToken returns the secret for a new link's address: 32 random bytes in hex. A link without a password has no other
// one, so it never comes from a generator whose next value can be guessed, such as xid.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// HashPassword makes a link's password, of 72 bytes at most, into what is stored of it: nothing for an empty one.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("sharelinks: hash password: %w", err)
	}
	return string(hash), nil
}

// Gate lets people into links that have a password.
type Gate struct {
	key []byte
	rdb redis.Cmdable
	now func() time.Time
}

// NewGate makes a gate whose key comes from the server's secret but is good for this alone: nothing else the server
// signs opens a link, and what opens a link passes for nothing else.
func NewGate(secret []byte, rdb redis.Cmdable, now func() time.Time) (*Gate, error) {
	key, err := hkdf.Key(sha256.New, secret, nil, "pug shared links", sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("sharelinks: derive the key: %w", err)
	}
	return &Gate{key: key, rdb: rdb, now: now}, nil
}

// mac signs parts, the first of which says what for.
func (g *Gate) mac(parts ...string) string {
	h := hmac.New(sha256.New, g.key)
	for _, part := range parts {
		h.Write([]byte(strconv.Itoa(len(part)) + ":" + part))
	}
	return string(h.Sum(nil))
}

// Viewer is somebody who opens a link, with the token they say Unlock gave them. The zero Viewer has none.
type Viewer struct {
	gate  *Gate
	token string
}

// Viewer takes any token, a made-up one too: Open decides.
func (g *Gate) Viewer(token string) Viewer { return Viewer{gate: g, token: token} }

// Open returns ErrLocked for a link with a password, unless the viewer's token is from Unlock, for this link and its
// password of today, and hasn't ended.
func (v Viewer) Open(link Link) error {
	if link.PasswordHash == "" {
		return nil
	}
	token, err := base64.RawURLEncoding.DecodeString(v.token)
	if err != nil || len(token) < 8 {
		return ErrLocked
	}
	end, signed := token[:8], token[8:]
	if !hmac.Equal(signed, []byte(v.gate.viewerMAC(link, end))) {
		return ErrLocked
	}
	if v.gate.now().Unix() >= int64(binary.BigEndian.Uint64(end)) {
		return ErrLocked
	}
	return nil
}

func (g *Gate) viewerMAC(link Link, end []byte) string {
	return g.mac("viewer", string(end), link.Token, link.PasswordHash)
}

// Unlock checks a link's password and returns the token that opens the link from then on, and when it ends. clientIP is
// who asks, empty when nobody knows. A link without a password takes any.
func (g *Gate) Unlock(ctx context.Context, link Link, password, clientIP string) (token string, end time.Time, err error) {
	if link.PasswordHash != "" {
		if err := g.check(ctx, link, password, clientIP); err != nil {
			return "", time.Time{}, err
		}
	}
	end = g.now().Add(viewerFor).Truncate(time.Second)
	signed := binary.BigEndian.AppendUint64(nil, uint64(end.Unix()))
	signed = append(signed, g.viewerMAC(link, signed)...)
	return base64.RawURLEncoding.EncodeToString(signed), end, nil
}

// check takes a try before it looks at the password, or many at once would all get theirs in, and gives it back when
// the password is right.
func (g *Gate) check(ctx context.Context, link Link, password, clientIP string) error {
	keys := []string{"sharelink:tries:" + g.countID("link", link)}
	if clientIP != "" {
		keys = append(keys, "sharelink:tries:"+g.countID("address", link, network(clientIP)))
	}
	taken, err := takeTry.Run(ctx, g.rdb, keys,
		linkTries, int64(linkWindow/time.Second), addressTries, int64(addressWindow/time.Second)).Bool()
	if err != nil {
		return g.failed(ctx, "failed to count a try at a shared link's password", err)
	}
	if !taken {
		return ErrTooManyTries
	}
	err = bcrypt.CompareHashAndPassword([]byte(link.PasswordHash), []byte(password))
	if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		return ErrWrongPassword
	}
	if err != nil {
		return g.failed(ctx, "failed to compare a shared link's password", err)
	}
	if err := giveTryBack.Run(ctx, g.rdb, keys).Err(); err != nil {
		// Whoever knows the password still gets in, one try poorer.
		slog.WarnContext(ctx, "failed to give back a try at a shared link's password", slogx.Error(err))
	}
	return nil
}

func (g *Gate) failed(ctx context.Context, message string, err error) error {
	slog.ErrorContext(ctx, message, slogx.Error(err))
	telemetry.RecordError(ctx, err)
	return fmt.Errorf("sharelinks: %w", err)
}

// countID names a count in Redis without saying whose link or address it is. It changes with the password, so a new one
// starts at none.
func (g *Gate) countID(what string, link Link, more ...string) string {
	parts := append([]string{what, link.Token, link.PasswordHash}, more...)
	return base64.RawURLEncoding.EncodeToString([]byte(g.mac(parts...)))
}

// network is what one person can change their address within: for IPv6 its first half, which a provider gives to one
// home or server.
func network(clientIP string) string {
	addr, err := netip.ParseAddr(clientIP)
	if err != nil || !addr.Is6() {
		return clientIP
	}
	return netip.PrefixFrom(addr, 64).Masked().String()
}

// takeTry adds a try to every count, or to none and returns false if one is full. Each count ends its window after its
// first try. ARGV: for each key, how many it takes and its window in seconds.
var takeTry = redis.NewScript(`
for i, key in ipairs(KEYS) do
  if tonumber(redis.call('GET', key) or 0) >= tonumber(ARGV[2 * i - 1]) then return 0 end
end
for i, key in ipairs(KEYS) do
  if redis.call('INCR', key) == 1 then redis.call('EXPIRE', key, ARGV[2 * i]) end
end
return 1
`)

// giveTryBack takes a try off every count that hasn't ended.
var giveTryBack = redis.NewScript(`
for _, key in ipairs(KEYS) do
  if tonumber(redis.call('GET', key) or 0) > 0 then redis.call('DECR', key) end
end
return 1
`)
