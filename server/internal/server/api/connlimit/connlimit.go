// Package connlimit bounds long-lived connections per client and in total.
// A per-client limit alone does not bound the server, because anyone with a
// Twitch account can become a viewer while the whitelist is off.
package connlimit

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"

	"github.com/befabri/replayvod/server/internal/server/api/middleware"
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

// Admit acquires a slot for key, or answers the request with Refuse and
// reports false.
func (l *Limiter) Admit(w http.ResponseWriter, key string) (release func(), ok bool) {
	release, err := l.Acquire(key)
	if err != nil {
		Refuse(w, err)
		return nil, false
	}
	return release, true
}

// UserKey keys a limit by the session user, so all of a user's sessions share
// one allowance. Requests without a session share the empty key.
func UserKey(ctx context.Context) string {
	if user := middleware.GetUser(ctx); user != nil {
		return "user:" + user.ID
	}
	return ""
}

// AddressKey keys a limit by the client address, for requests without a
// session. Behind a proxy it names the requester only when TRUSTED_PROXIES
// covers that proxy; otherwise every request shares the proxy's address.
func AddressKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return "addr:" + host
}

// Refused reports whether err is a refusal from Acquire.
func Refused(err error) bool {
	return errors.Is(err, ErrClientFull) || errors.Is(err, ErrServerFull)
}

// Status returns 429 for ErrClientFull, since the client can free its own
// connections, and 503 for a full server.
func Status(err error) int {
	if errors.Is(err, ErrClientFull) {
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}

// Refuse answers a request that Acquire turned away.
func Refuse(w http.ResponseWriter, err error) {
	status := Status(err)
	http.Error(w, http.StatusText(status), status)
}
