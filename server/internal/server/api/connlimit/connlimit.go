// Package connlimit bounds long-lived connections per client and in total.
// A per-client limit alone does not bound the server, because anyone with a
// Twitch account can become a viewer while the whitelist is off.
package connlimit

import (
	"errors"
	"net/http"
	"sync"
)

// Errors returned by Acquire.
var (
	ErrClientFull = errors.New("connlimit: client connection limit reached")
	ErrServerFull = errors.New("connlimit: server connection limit reached")
)

// Limiter counts held connections per client key and in total.
type Limiter struct {
	maxTotal  int
	maxPerKey int

	mu     sync.Mutex
	total  int
	perKey map[string]int
}

// New returns a Limiter that admits maxTotal connections in all and maxPerKey
// for each client key.
func New(maxTotal, maxPerKey int) *Limiter {
	return &Limiter{maxTotal: maxTotal, maxPerKey: maxPerKey, perKey: make(map[string]int)}
}

// Acquire reserves a connection for key. A client at its own limit gets
// ErrClientFull even when the server is also full. Call release once the
// connection's work has ended; later calls do nothing.
func (l *Limiter) Acquire(key string) (release func(), err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.perKey[key] >= l.maxPerKey {
		return nil, ErrClientFull
	}
	if l.total >= l.maxTotal {
		return nil, ErrServerFull
	}
	l.perKey[key]++
	l.total++
	var once sync.Once
	return func() { once.Do(func() { l.release(key) }) }, nil
}

func (l *Limiter) release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	l.perKey[key]--
	if l.perKey[key] == 0 {
		delete(l.perKey, key)
	}
}

// Status returns 429 for ErrClientFull, since the client can free its own
// connections, and 503 for a full server.
func Status(err error) int {
	if errors.Is(err, ErrClientFull) {
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}
