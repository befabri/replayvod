package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/server/api/subscriptions"
)

// sseResponse records an in-process SSE response. trpcgo counts a stream
// against its cap before the first flush, so connected marks admission.
type sseResponse struct {
	header    http.Header
	status    int
	connected chan struct{}
	once      sync.Once
}

func (s *sseResponse) Header() http.Header         { return s.header }
func (s *sseResponse) WriteHeader(status int)      { s.status = status }
func (s *sseResponse) Write(p []byte) (int, error) { return len(p), nil }
func (s *sseResponse) Flush()                      { s.once.Do(func() { close(s.connected) }) }

type sseRequest struct {
	resp   *sseResponse
	cancel context.CancelFunc
	done   chan struct{}
}

func openSSE(t *testing.T, h *permissionHarness, cookie *http.Cookie) *sseRequest {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/trpc/stream.live", nil)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Accept", "text/event-stream")
	req.AddCookie(cookie)
	s := &sseRequest{resp: &sseResponse{header: make(http.Header), connected: make(chan struct{})}, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		h.router.ServeHTTP(s.resp, req)
	}()
	t.Cleanup(func() { cancel(); <-s.done })
	return s
}

// outcome reports whether the stream was admitted, waiting until it is or
// until the request returns.
func (s *sseRequest) outcome(t *testing.T) bool {
	t.Helper()
	select {
	case <-s.resp.connected:
		return true
	case <-s.done:
		return false
	case <-time.After(5 * time.Second):
		t.Fatal("SSE request neither streamed nor returned")
		return false
	}
}

// holdSSE opens n streams as cookie's user, failing unless each streams.
func holdSSE(t *testing.T, h *permissionHarness, cookie *http.Cookie, n int) []*sseRequest {
	t.Helper()
	held := make([]*sseRequest, 0, n)
	for range n {
		s := openSSE(t, h, cookie)
		if !s.outcome(t) {
			t.Fatalf("stream %d refused below the cap: status %d", len(held)+1, s.resp.status)
		}
		held = append(held, s)
	}
	return held
}

func TestSSESubscriptionsAreCappedPerUser(t *testing.T) {
	h := newPermissionHarness(t)
	held := holdSSE(t, h, h.viewer, subscriptions.MaxConnectionsPerUser)
	if over := openSSE(t, h, h.viewer); over.outcome(t) || over.resp.status != http.StatusTooManyRequests {
		t.Fatalf("stream past the user cap: status %d, want 429", over.resp.status)
	}
	holdSSE(t, h, h.admin, 1)
	held[0].cancel()
	<-held[0].done
	holdSSE(t, h, h.viewer, 1)
}

func TestSSESubscriptionsAreCappedServerWide(t *testing.T) {
	h := newPermissionHarness(t)
	var held []*sseRequest
	for i := range subscriptions.MaxConnections / subscriptions.MaxConnectionsPerUser {
		cookie := mintSessionCookie(t, h.repo, h.sessions, fmt.Sprintf("sse-viewer-%d", i), "viewer")
		held = append(held, holdSSE(t, h, cookie, subscriptions.MaxConnectionsPerUser)...)
	}
	if over := openSSE(t, h, h.viewer); over.outcome(t) || over.resp.status != http.StatusServiceUnavailable {
		t.Fatalf("stream past the server cap: status %d, want 503", over.resp.status)
	}
	held[0].cancel()
	<-held[0].done
	holdSSE(t, h, h.viewer, 1)
}
