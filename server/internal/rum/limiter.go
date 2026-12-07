package rum

import (
	"sync"
	"time"
)

const maxUsers = 10_000

const (
	InstallationRequestLimit = 10_000
	InstallationByteLimit    = 64 << 20
)

type bucket struct {
	started time.Time
	count   int
}

// Limiter keeps at most maxUsers recent identities; it never retains identity
// data beyond the short rate-limit window.
type Limiter struct {
	mu          sync.Mutex
	users       map[string]bucket
	windowStart time.Time
	requests    int
	bytes       int
}

func NewLimiter() *Limiter { return &Limiter{users: make(map[string]bucket)} }

func (l *Limiter) Allow(user string, now time.Time) bool {
	if user == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, b := range l.users {
		if now.Sub(b.started) >= time.Minute || now.Before(b.started) {
			delete(l.users, id)
		}
	}
	b, ok := l.users[user]
	if !ok {
		if len(l.users) >= maxUsers {
			return false
		}
		l.users[user] = bucket{started: now, count: 1}
		return true
	}
	if b.count >= 60 {
		return false
	}
	b.count++
	l.users[user] = b
	return true
}

// AllowInstallation bounds aggregate ingress even when requests arrive from
// many authenticated users. The fixed window needs no per-user state.
func (l *Limiter) AllowInstallation(size int, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= time.Minute || now.Before(l.windowStart) {
		l.windowStart = now
		l.requests = 0
		l.bytes = 0
	}
	if size < 0 || l.requests >= InstallationRequestLimit || size > InstallationByteLimit-l.bytes {
		return false
	}
	l.requests++
	l.bytes += size
	return true
}
