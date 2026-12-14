package server

import (
	"sync"
	"time"
)

const (
	// loginFailureLimit is the number of consecutive wrong passwords one source
	// may try before its next request is refused.
	loginFailureLimit = 10
	loginBaseBackoff  = time.Second
	loginMaxBackoff   = 5 * time.Minute
)

type loginEntry struct {
	failures     int
	blockedUntil time.Time
	lastSeen     time.Time
}

// loginLimiter tracks wrong operator passwords per source address. One source
// being brute-forced must not lock the operator out from another address.
type loginLimiter struct {
	mu      sync.Mutex
	entries map[string]*loginEntry
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{entries: map[string]*loginEntry{}}
}

// blocked reports how long the source has to wait before it may try again.
func (l *loginLimiter) blocked(source string, now time.Time) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.entries[source]
	if entry == nil || entry.failures < loginFailureLimit {
		return 0, false
	}
	if !now.Before(entry.blockedUntil) {
		return 0, false
	}
	return entry.blockedUntil.Sub(now), true
}

func (l *loginLimiter) fail(source string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) >= 1024 {
		for key, item := range l.entries {
			if now.Sub(item.lastSeen) > time.Hour {
				delete(l.entries, key)
			}
		}
	}
	entry := l.entries[source]
	if entry == nil {
		entry = &loginEntry{}
		l.entries[source] = entry
	}
	entry.failures++
	entry.lastSeen = now
	if entry.failures >= loginFailureLimit {
		shift := entry.failures - loginFailureLimit
		if shift > 20 {
			shift = 20
		}
		wait := loginBaseBackoff << shift
		if wait > loginMaxBackoff || wait <= 0 {
			wait = loginMaxBackoff
		}
		entry.blockedUntil = now.Add(wait)
	}
}

func (l *loginLimiter) succeed(source string) {
	l.mu.Lock()
	delete(l.entries, source)
	l.mu.Unlock()
}
