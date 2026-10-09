package subscriptions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
)

// identifyFromHeader binds the user named in X-User, standing in for the
// session lookup in front of the real tRPC route.
func identifyFromHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get("X-User"); id != "" {
			r = r.WithContext(middleware.WithUser(r.Context(), &repository.User{ID: id}))
		}
		next.ServeHTTP(w, r)
	})
}

// heldStreams stands in for the tRPC handler: every request it receives holds
// its slot until the client disconnects.
type heldStreams struct {
	entered chan string
}

func (s heldStreams) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	s.entered <- r.URL.RequestURI()
	<-r.Context().Done()
}

type sseHarness struct {
	t       *testing.T
	h       http.Handler
	streams heldStreams
}

func newSSEHarness(t *testing.T, handler *Handler) *sseHarness {
	streams := heldStreams{entered: make(chan string, 64)}
	return &sseHarness{t: t, h: handler.LimitSSE("/trpc", identifyFromHeader)(streams), streams: streams}
}

// serve sends a request as user and reports the status the limiter answered
// with, or 0 once the request reached the tRPC handler. reached requests stay
// open until disconnect is called.
func (s *sseHarness) serve(user, target string) (status int, disconnect func()) {
	s.t.Helper()
	ctx, cancel := context.WithCancel(s.t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if user != "" {
		req.Header.Set("X-User", user)
	}
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.h.ServeHTTP(rec, req)
	}()
	disconnect = func() { cancel(); <-done }
	s.t.Cleanup(disconnect)
	select {
	case <-s.streams.entered:
		return 0, disconnect
	case <-done:
		return rec.Code, disconnect
	case <-time.After(5 * time.Second):
		s.t.Fatalf("GET %s as %q neither reached the handler nor returned", target, user)
		return 0, disconnect
	}
}

func (s *sseHarness) hold(user, target string) (disconnect func()) {
	s.t.Helper()
	status, disconnect := s.serve(user, target)
	if status != 0 {
		s.t.Fatalf("GET %s as %q: status %d, want it streamed", target, user, status)
	}
	return disconnect
}

func TestSSESubscriptionsCountAgainstTheUserAllowance(t *testing.T) {
	_, handler, _ := limitedServer(t, 4, 2)
	s := newSSEHarness(t, handler)
	first := s.hold("alice", "/trpc/feed")
	s.hold("alice", "/trpc/feed")
	if status, _ := s.serve("alice", "/trpc/feed"); status != http.StatusTooManyRequests {
		t.Fatalf("SSE subscription past the user allowance: status %d, want 429", status)
	}
	s.hold("bob", "/trpc/feed")
	s.hold("bob", "/trpc/feed")
	if status, _ := s.serve("carol", "/trpc/feed"); status != http.StatusServiceUnavailable {
		t.Fatalf("SSE subscription past the server allowance: status %d, want 503", status)
	}
	first()
	s.hold("alice", "/trpc/feed")
}

func TestSSEAllowanceIsSharedWithWebSockets(t *testing.T) {
	server, handler, _ := limitedServer(t, 4, 2)
	s := newSSEHarness(t, handler)
	mustDial(t, server, "alice")
	s.hold("alice", "/trpc/feed")
	if status, _ := s.serve("alice", "/trpc/feed"); status != http.StatusTooManyRequests {
		t.Fatalf("SSE subscription after a WebSocket filled the allowance: status %d, want 429", status)
	}
	if _, status := dialAs(t, server, "alice"); status != http.StatusTooManyRequests {
		t.Fatalf("WebSocket after SSE filled the allowance: status %d, want 429", status)
	}
}

func TestSSELimitCountsOnlyStreamingSubscriptions(t *testing.T) {
	_, handler, _ := limitedServer(t, 4, 1)
	s := newSSEHarness(t, handler)
	s.hold("alice", "/trpc/feed")
	for _, target := range []string{
		// trpcgo streams only unbatched subscriptions and rejects batched ones.
		"/trpc/feed?batch=1",
		"/trpc/unknown",
		"/other/feed",
	} {
		s.hold("alice", target)
	}
	// The procedure rejects a caller without a session before streaming.
	for range 4 {
		s.hold("", "/trpc/feed")
	}
	s.hold("bob", "/trpc/feed")
}
