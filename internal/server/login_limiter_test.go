package server

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func loginAllowed(ip string) bool {
	loginRateLimiter.mu.Lock()
	defer loginRateLimiter.mu.Unlock()
	b := loginRateLimiter.attempts[ip]
	if b == nil {
		return true
	}
	cutoff := time.Now().Add(-loginWindow)
	n := b.inFlight
	for _, t := range b.failures {
		if t.After(cutoff) {
			n++
		}
	}
	return n < maxLoginAttempts
}

func clearLoginAttempts(ip string) {
	loginRateLimiter.mu.Lock()
	defer loginRateLimiter.mu.Unlock()
	if b := loginRateLimiter.attempts[ip]; b != nil {
		b.failures = nil
		if b.inFlight == 0 {
			delete(loginRateLimiter.attempts, ip)
		}
	}
}

// With the default trusted-proxy set (every private address), a LAN peer
// can forge a fresh X-Forwarded-For per attempt. The limiter must ALSO cap
// total guesses per socket peer (at the higher aggregate budget), so
// rotating the attributed source cannot mint unlimited guess budgets:
// after maxLoginPeerAttempts failures from one peer — each under a
// different forged source — the next attempt is refused no matter what
// source it claims, while a single client's 5 failures (the per-source
// cap) do not lock out other clients behind the same proxy.
func TestLoginLimiterPeerBucketDefeatsSourceRotation(t *testing.T) {
	const peer = "limiter-peer-rotation-test"
	clearLoginAttempts(peer)
	defer clearLoginAttempts(peer)
	for i := 0; i < maxLoginPeerAttempts; i++ {
		src := fmt.Sprintf("forged-source-%d", i)
		clearLoginAttempts(src)
		defer clearLoginAttempts(src)
		finish, ok := reserveLogin(loginKey{src, maxLoginAttempts}, loginKey{peer, maxLoginPeerAttempts})
		if !ok {
			t.Fatalf("attempt %d refused early, want admission", i)
		}
		finish(true, false) // failed guess
	}
	// A brand-new forged source from the same peer is still refused…
	if _, ok := reserveLogin(loginKey{"forged-source-new", maxLoginAttempts}, loginKey{peer, maxLoginPeerAttempts}); ok {
		t.Fatal("peer with spent aggregate budget was admitted under a fresh forged source")
	}
	// …while the same forged source from a DIFFERENT peer is its own bucket
	// (the source key still separates clients).
	other := "limiter-peer-other-test"
	clearLoginAttempts(other)
	defer clearLoginAttempts(other)
	finish, ok := reserveLogin(loginKey{"forged-source-0", maxLoginAttempts}, loginKey{other, maxLoginPeerAttempts})
	if !ok {
		t.Fatal("a different peer was refused by another peer's spend — buckets must be per-key")
	}
	finish(false, false)
}

// Success clears BOTH buckets it was reserved under (a real user behind a
// proxy who fat-fingers once, then signs in, is not locked into either).
func TestLoginLimiterSuccessClearsBothBuckets(t *testing.T) {
	const peer = "limiter-success-peer"
	const src = "limiter-success-src"
	clearLoginAttempts(peer)
	clearLoginAttempts(src)
	defer clearLoginAttempts(peer)
	defer clearLoginAttempts(src)
	keys := func() []loginKey {
		return []loginKey{{src, maxLoginAttempts}, {peer, maxLoginPeerAttempts}}
	}
	for i := 0; i < maxLoginAttempts-1; i++ {
		finish, ok := reserveLogin(keys()...)
		if !ok {
			t.Fatalf("attempt %d refused early", i)
		}
		finish(true, false)
	}
	finish, ok := reserveLogin(keys()...)
	if !ok {
		t.Fatal("the last budgeted attempt was refused")
	}
	finish(false, true)
	// Both buckets cleared: a fresh failure round starts from zero.
	finish, ok = reserveLogin(keys()...)
	if !ok {
		t.Fatal("attempt after a success was refused — success must clear the failures")
	}
	finish(false, false)
}

func TestLoginLimiterBoundsConcurrentAndExpiredSources(t *testing.T) {
	const ip = "limiter-concurrent-test"
	clearLoginAttempts(ip)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	var releasesMu sync.Mutex
	var releases []func(bool, bool)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			finish, ok := reserveLogin(loginKey{ip, maxLoginAttempts})
			if ok {
				admitted.Add(1)
				releasesMu.Lock()
				releases = append(releases, finish)
				releasesMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if got := admitted.Load(); got != maxLoginAttempts {
		t.Fatalf("admitted %d, want %d", got, maxLoginAttempts)
	}
	for _, finish := range releases {
		finish(true, false)
	}
	if _, ok := reserveLogin(loginKey{ip, maxLoginAttempts}); ok {
		t.Fatal("failed guesses must exhaust the limit")
	}
	clearLoginAttempts(ip)

	loginRateLimiter.mu.Lock()
	for i := 0; i < maxLoginSources; i++ {
		loginRateLimiter.attempts[fmt.Sprintf("expired-test-%d", i)] = &loginBucket{failures: []time.Time{time.Now().Add(-2 * loginWindow)}}
	}
	loginRateLimiter.mu.Unlock()
	finish, ok := reserveLogin(loginKey{"new-source-test", maxLoginAttempts})
	if !ok {
		t.Fatal("expired sources blocked a new source")
	}
	finish(false, false)
	loginRateLimiter.mu.Lock()
	n := len(loginRateLimiter.attempts)
	loginRateLimiter.mu.Unlock()
	if n >= maxLoginSources {
		t.Fatalf("expired sources not swept: %d", n)
	}
}
