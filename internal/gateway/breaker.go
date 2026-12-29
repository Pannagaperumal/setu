package gateway

import (
	"sync"
	"time"
)

const (
	breakAfter = 5 // failures in a row
	breakFor   = 15 * time.Second
)

// breaker stops sending requests to a provider that keeps failing. After a pause it lets one
// request through as a test.
// shortcut: each gateway process has its own state, share it if many processes make too many test requests.
type breaker struct {
	mu       sync.Mutex
	failures int
	until    time.Time
}

func (b *breaker) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures < breakAfter {
		return true
	}
	if now.Before(b.until) {
		return false
	}
	b.until = now.Add(breakFor) // only this request until it reports back
	return true
}

func (b *breaker) report(ok bool, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ok {
		b.failures = 0
		return
	}
	b.failures++
	b.until = now.Add(breakFor)
}

func (b *breaker) open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures >= breakAfter
}
