package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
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

func openSSE(t *testing.T, h *permissionHarness) *sseRequest {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/trpc/stream.live", nil)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Accept", "text/event-stream")
	req.AddCookie(h.viewer)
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

func TestSSESubscriptionsAreCappedServerWide(t *testing.T) {
	h := newPermissionHarness(t)
	held := make([]*sseRequest, 0, maxSSEConnections)
	for range maxSSEConnections {
		s := openSSE(t, h)
		if !s.outcome(t) {
			t.Fatalf("stream %d refused below the cap: status %d", len(held)+1, s.resp.status)
		}
		held = append(held, s)
	}
	if over := openSSE(t, h); over.outcome(t) || over.resp.status != http.StatusTooManyRequests {
		t.Fatalf("stream past the cap: status %d, want 429", over.resp.status)
	}
	held[0].cancel()
	<-held[0].done
	if s := openSSE(t, h); !s.outcome(t) || s.resp.status != http.StatusOK {
		t.Fatalf("closed stream did not free its slot: status %d", s.resp.status)
	}
}
