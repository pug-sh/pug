package sharelinks_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/pug-sh/pug/internal/core/insights/insightstest"
	"github.com/pug-sh/pug/internal/core/sharelinks"
	"github.com/pug-sh/pug/internal/testutil"
)

const (
	right   = "a right password"
	wrong   = "a wrong password"
	address = "203.0.113.7"
)

func newGate(t *testing.T, secret string, rdb redis.Cmdable, now func() time.Time) *sharelinks.Gate {
	t.Helper()
	gate, err := sharelinks.NewGate([]byte(secret), rdb, now)
	if err != nil {
		t.Fatal(err)
	}
	return gate
}

// lockedLink has the password right, hashed at bcrypt's lowest cost: some tests try it many times.
func lockedLink(t *testing.T, token string) sharelinks.Link {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(right), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return sharelinks.Link{Token: token, PasswordHash: string(hash)}
}

func realRedis(t *testing.T) *redis.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	return testutil.SetupRedis(t).Client
}

func TestHashPassword(t *testing.T) {
	hash, err := sharelinks.HashPassword(right)
	if err != nil {
		t.Fatal(err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(right)); err != nil {
		t.Errorf("the hash refuses its password: %v", err)
	}
	if cost, err := bcrypt.Cost([]byte(hash)); err != nil || cost != bcrypt.DefaultCost {
		t.Errorf("cost %d (%v), want an account's %d", cost, err, bcrypt.DefaultCost)
	}
	if hash, err := sharelinks.HashPassword(""); hash != "" || err != nil {
		t.Errorf("no password became %q, %v", hash, err)
	}
	if hash, err := sharelinks.HashPassword(strings.Repeat("p", 73)); err == nil {
		t.Errorf("73 bytes became %q, though bcrypt reads only 72", hash)
	}
}

func TestViewer_OpensOnlyWhatItsTokenIsFor(t *testing.T) {
	rdb := realRedis(t)
	unlocked := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	now := unlocked
	clock := func() time.Time { return now }
	gate := newGate(t, "server secret", rdb, clock)
	link := lockedLink(t, "board")
	token, end, err := gate.Unlock(t.Context(), link, right, address)
	if err != nil {
		t.Fatal(err)
	}
	if want := unlocked.Add(7 * 24 * time.Hour); !end.Equal(want) {
		t.Fatalf("the token ends at %s, want %s", end, want)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	later := append([]byte(nil), raw...)
	later[0]++ // the first bytes are its end
	open := sharelinks.Link{Token: "board"}
	beforeAny, _, err := gate.Unlock(t.Context(), open, "", address)
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		gate  *sharelinks.Gate
		token string
		link  sharelinks.Link
		at    time.Time
		opens bool
	}{
		"its link":                                  {gate, token, link, unlocked, true},
		"its link, in its last second":              {gate, token, link, end.Add(-time.Second), true},
		"its link, at its end":                      {gate, token, link, end, false},
		"another link with the same password":       {gate, token, sharelinks.Link{Token: "other", PasswordHash: link.PasswordHash}, unlocked, false},
		"its link after the password was set again": {gate, token, lockedLink(t, "board"), unlocked, false},
		"its link once the password is gone":        {gate, token, open, unlocked, true},
		"no token, a link without a password":       {gate, "", open, unlocked, true},
		"no token, a link with one":                 {gate, "", link, unlocked, false},
		"made up":                                   {gate, strings.Repeat("A", len(token)), link, unlocked, false},
		"not even base64":                           {gate, "a token?", link, unlocked, false},
		"shorter than an end":                       {gate, token[:8], link, unlocked, false},
		"only the end":                              {gate, base64.RawURLEncoding.EncodeToString(raw[:8]), link, unlocked, false},
		"cut short":                                 {gate, base64.RawURLEncoding.EncodeToString(raw[:len(raw)-1]), link, unlocked, false},
		"with something after it":                   {gate, base64.RawURLEncoding.EncodeToString(append(slices.Clip(raw), 0)), link, unlocked, false},
		"with a later end":                          {gate, base64.RawURLEncoding.EncodeToString(later), link, unlocked, false},
		"from when the link had no password":        {gate, beforeAny, link, unlocked, false},
		"from a server with another secret":         {newGate(t, "another secret", rdb, clock), token, link, unlocked, false},
		"from another server with the same secret":  {newGate(t, "server secret", rdb, clock), token, link, unlocked, true},
	} {
		t.Run(name, func(t *testing.T) {
			now = c.at
			err := c.gate.Viewer(c.token).Open(c.link)
			if c.opens && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !c.opens && !errors.Is(err, sharelinks.ErrLocked) {
				t.Errorf("got %v, want ErrLocked", err)
			}
		})
	}

	// Whoever forgets the viewer opens nothing that has a password.
	if err := (sharelinks.Viewer{}).Open(link); !errors.Is(err, sharelinks.ErrLocked) {
		t.Errorf("no viewer: %v, want ErrLocked", err)
	}
	if err := (sharelinks.Viewer{}).Open(open); err != nil {
		t.Errorf("no viewer, no password: %v", err)
	}
}

func TestUnlock_TakesFiveWrongPasswordsFromAnAddress(t *testing.T) {
	rdb := realRedis(t)
	gate, link := newGate(t, "server secret", rdb, time.Now), lockedLink(t, "board")
	for i := range 5 {
		if _, _, err := gate.Unlock(t.Context(), link, wrong, address); !errors.Is(err, sharelinks.ErrWrongPassword) {
			t.Fatalf("wrong password %d: %v, want ErrWrongPassword", i+1, err)
		}
	}
	for _, password := range []string{wrong, right} {
		if token, _, err := gate.Unlock(t.Context(), link, password, address); !errors.Is(err, sharelinks.ErrTooManyTries) || token != "" {
			t.Errorf("%s after five wrong ones: %q, %v, want ErrTooManyTries", password, token, err)
		}
	}
	for name, try := range map[string]struct {
		link    sharelinks.Link
		address string
	}{
		"another address": {link, "203.0.113.8"},
		"another link":    {sharelinks.Link{Token: "other", PasswordHash: link.PasswordHash}, address},
		"a new password":  {lockedLink(t, "board"), address},
	} {
		if _, _, err := gate.Unlock(t.Context(), try.link, right, try.address); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUnlock_TakesFiftyWrongPasswordsForALink(t *testing.T) {
	rdb := realRedis(t)
	gate, link := newGate(t, "server secret", rdb, time.Now), lockedLink(t, "board")
	inside, _, err := gate.Unlock(t.Context(), link, right, address)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		from := fmt.Sprintf("198.51.100.%d", i/5) // five each
		if _, _, err := gate.Unlock(t.Context(), link, wrong, from); !errors.Is(err, sharelinks.ErrWrongPassword) {
			t.Fatalf("wrong password %d: %v, want ErrWrongPassword", i+1, err)
		}
	}
	if _, _, err := gate.Unlock(t.Context(), link, right, address); !errors.Is(err, sharelinks.ErrTooManyTries) {
		t.Errorf("the right password after fifty wrong ones: %v, want ErrTooManyTries", err)
	}
	if err := gate.Viewer(inside).Open(link); err != nil {
		t.Errorf("who was in already: %v", err)
	}
	if _, _, err := gate.Unlock(t.Context(), lockedLink(t, "board"), right, address); err != nil {
		t.Errorf("a new password: %v", err)
	}
}

// Without an address, everybody would share one count, so only the link's applies.
func TestUnlock_WithoutAnAddress(t *testing.T) {
	gate, link := newGate(t, "server secret", realRedis(t), time.Now), lockedLink(t, "board")
	for i := range 50 {
		if _, _, err := gate.Unlock(t.Context(), link, wrong, ""); !errors.Is(err, sharelinks.ErrWrongPassword) {
			t.Fatalf("wrong password %d: %v, want ErrWrongPassword", i+1, err)
		}
	}
	if _, _, err := gate.Unlock(t.Context(), link, right, ""); !errors.Is(err, sharelinks.ErrTooManyTries) {
		t.Errorf("after fifty wrong ones: %v, want ErrTooManyTries", err)
	}
}

// Whoever has one IPv6 address usually has all that share its first half.
func TestUnlock_TakesAnIPv6NetworkForOneAddress(t *testing.T) {
	gate, link := newGate(t, "server secret", realRedis(t), time.Now), lockedLink(t, "board")
	for i := range 5 {
		if _, _, err := gate.Unlock(t.Context(), link, wrong, fmt.Sprintf("2001:db8:1:2::%d", i)); !errors.Is(err, sharelinks.ErrWrongPassword) {
			t.Fatalf("wrong password %d: %v, want ErrWrongPassword", i+1, err)
		}
	}
	if _, _, err := gate.Unlock(t.Context(), link, right, "2001:db8:1:2:3:4:5:6"); !errors.Is(err, sharelinks.ErrTooManyTries) {
		t.Errorf("the same network: %v, want ErrTooManyTries", err)
	}
	if _, _, err := gate.Unlock(t.Context(), link, right, "2001:db8:1:3::1"); err != nil {
		t.Errorf("another network: %v", err)
	}
}

func TestUnlock_TwentyAtOnce(t *testing.T) {
	gate, link := newGate(t, "server secret", realRedis(t), time.Now), lockedLink(t, "board")
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, _, err := gate.Unlock(t.Context(), link, wrong, address)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	tried, refused := 0, 0
	for err := range errs {
		switch {
		case errors.Is(err, sharelinks.ErrWrongPassword):
			tried++
		case errors.Is(err, sharelinks.ErrTooManyTries):
			refused++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if tried != 5 || refused != 15 {
		t.Errorf("%d tried and %d were refused, want 5 and 15", tried, refused)
	}
}

func TestUnlock_ARightPasswordCostsNothing(t *testing.T) {
	gate, link := newGate(t, "server secret", realRedis(t), time.Now), lockedLink(t, "board")
	for i := range 4 {
		if _, _, err := gate.Unlock(t.Context(), link, wrong, address); !errors.Is(err, sharelinks.ErrWrongPassword) {
			t.Fatalf("wrong password %d: %v, want ErrWrongPassword", i+1, err)
		}
	}
	for i := range 60 {
		if _, _, err := gate.Unlock(t.Context(), link, right, address); err != nil {
			t.Fatalf("right password %d: %v", i+1, err)
		}
	}
	if _, _, err := gate.Unlock(t.Context(), link, wrong, address); !errors.Is(err, sharelinks.ErrWrongPassword) {
		t.Errorf("the fifth wrong password: %v, want ErrWrongPassword", err)
	}
	if _, _, err := gate.Unlock(t.Context(), link, right, address); !errors.Is(err, sharelinks.ErrTooManyTries) {
		t.Errorf("after five wrong ones: %v, want ErrTooManyTries", err)
	}
}

// The counts end by themselves, a link's a day and an address's 15 minutes after its first try, and name neither the
// link nor who tried.
func TestUnlock_WhatItKeepsInRedis(t *testing.T) {
	rdb := realRedis(t)
	gate, link := newGate(t, "server secret", rdb, time.Now), lockedLink(t, "board")
	try := func(from string) map[string]time.Duration {
		if _, _, err := gate.Unlock(t.Context(), link, wrong, from); !errors.Is(err, sharelinks.ErrWrongPassword) {
			t.Fatalf("%v, want ErrWrongPassword", err)
		}
		left := map[string]time.Duration{}
		for _, key := range rdb.Keys(t.Context(), "*").Val() {
			left[key] = rdb.TTL(t.Context(), key).Val()
			for _, secret := range []string{link.Token, link.PasswordHash, address, wrong} {
				if strings.Contains(key, secret) || strings.Contains(rdb.Get(t.Context(), key).Val(), secret) {
					t.Errorf("%s = %s holds %q", key, rdb.Get(t.Context(), key).Val(), secret)
				}
			}
		}
		return left
	}

	ofLink := try("") // without an address there is only the link's
	both := try(address)
	if len(ofLink) != 1 || len(both) != 2 {
		t.Fatalf("it keeps %v, then %v, want the link's count and then the address's too", ofLink, both)
	}
	for key, left := range both {
		want := 15 * time.Minute
		if _, ok := ofLink[key]; ok {
			want = 24 * time.Hour
		}
		if left > want || left < want-time.Minute {
			t.Errorf("%s ends in %s, want %s", key, left, want)
		}
		rdb.Expire(t.Context(), key, time.Minute)
	}
	for key, left := range try(address) {
		if left > time.Minute {
			t.Errorf("a second try moved the end of %s to %s", key, left)
		}
	}
}

func TestUnlock_WithoutRedis(t *testing.T) {
	gate, link := newGate(t, "server secret", insightstest.NoRedis(), time.Now), lockedLink(t, "board")
	for _, password := range []string{right, wrong} {
		token, _, err := gate.Unlock(t.Context(), link, password, address)
		if err == nil || errors.Is(err, sharelinks.ErrWrongPassword) || errors.Is(err, sharelinks.ErrTooManyTries) || token != "" {
			t.Errorf("%s: %q, %v, want nobody in and an error of its own", password, token, err)
		}
	}
	inside, _, err := newGate(t, "server secret", realRedis(t), time.Now).Unlock(t.Context(), link, right, address)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.Viewer(inside).Open(link); err != nil {
		t.Errorf("who was in already: %v", err)
	}
	if _, _, err := gate.Unlock(t.Context(), sharelinks.Link{Token: "board"}, right, address); err != nil {
		t.Errorf("a link without a password: %v", err)
	}
}

func TestUnlock_ABrokenHashIsNoWrongPassword(t *testing.T) {
	gate := newGate(t, "server secret", realRedis(t), time.Now)
	_, _, err := gate.Unlock(t.Context(), sharelinks.Link{Token: "board", PasswordHash: "not a hash"}, right, address)
	if err == nil || errors.Is(err, sharelinks.ErrWrongPassword) {
		t.Errorf("got %v, want an error of its own", err)
	}
}
