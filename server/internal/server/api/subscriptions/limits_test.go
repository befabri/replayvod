package subscriptions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/connlimit"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
	"github.com/befabri/trpcgo"
	"github.com/coder/websocket"
)

// limitedServer authenticates each request as the user named in X-User, as
// the session middleware does in front of the real route. served receives
// after each request's handler returns, by which point its slot is released.
func limitedServer(t *testing.T, maxTotal, maxPerUser int) (*httptest.Server, *Handler, <-chan struct{}) {
	t.Helper()
	router := trpcgo.NewRouter()
	trpcgo.MustVoidSubscribe(router, "feed", func(ctx context.Context) (<-chan string, error) {
		ch := make(chan string)
		go func() { <-ctx.Done(); close(ch) }()
		return ch, nil
	})
	handler := NewHandler(router, nil)
	handler.limits = connlimit.New(maxTotal, maxPerUser)
	served := make(chan struct{}, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { served <- struct{}{} }()
		user := &repository.User{ID: r.Header.Get("X-User")}
		handler.ServeHTTP(w, r.WithContext(middleware.WithUser(r.Context(), user)))
	}))
	t.Cleanup(func() { _ = handler.Close(); server.Close(); _ = router.Close() })
	return server, handler, served
}

func dialAs(t *testing.T, server *httptest.Server, user string) (*websocket.Conn, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"X-User": {user}},
	})
	if resp == nil {
		t.Fatalf("dial as %s: %v", user, err)
	}
	if conn != nil {
		t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, resp.StatusCode
}

func mustDial(t *testing.T, server *httptest.Server, user string) *websocket.Conn {
	t.Helper()
	conn, status := dialAs(t, server, user)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("dial as %s: status %d, want 101", user, status)
	}
	return conn
}

func refused(t *testing.T, server *httptest.Server, served <-chan struct{}, user string, want int) {
	t.Helper()
	if _, status := dialAs(t, server, user); status != want {
		t.Fatalf("dial as %s: status %d, want %d without upgrading", user, status, want)
	}
	awaitServed(t, served)
}

func awaitServed(t *testing.T, served <-chan struct{}) {
	t.Helper()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return")
	}
}

func TestConnectionLimitsRefuseBeforeUpgrade(t *testing.T) {
	server, handler, served := limitedServer(t, 3, 2)
	mustDial(t, server, "alice")
	mustDial(t, server, "alice")
	refused(t, server, served, "alice", http.StatusTooManyRequests)
	mustDial(t, server, "bob")
	for range 10 {
		refused(t, server, served, "carol", http.StatusServiceUnavailable)
	}
	handler.mu.Lock()
	tracked := len(handler.connections)
	handler.mu.Unlock()
	if tracked != 3 {
		t.Fatalf("tracking %d connections, want 3", tracked)
	}
}

func TestConnectionSlotsAreReleasedOnEveryClosePath(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(context.Context, *websocket.Conn) error
	}{
		{"client vanishes", func(_ context.Context, conn *websocket.Conn) error { return conn.CloseNow() }},
		{"normal close", func(_ context.Context, conn *websocket.Conn) error {
			return conn.Close(websocket.StatusNormalClosure, "")
		}},
		{"protocol violation", func(ctx context.Context, conn *websocket.Conn) error {
			return conn.Write(ctx, websocket.MessageBinary, []byte("{}"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _, served := limitedServer(t, 1, 1)
			conn := mustDial(t, server, "alice")
			send(t, conn, `{"id":1,"method":"subscription","params":{"path":"feed"}}`)
			if msg := receive(t, conn); msg["result"].(map[string]any)["type"] != "started" {
				t.Fatalf("subscription did not start: %v", msg)
			}
			refused(t, server, served, "alice", http.StatusTooManyRequests)
			if err := tc.end(t.Context(), conn); err != nil {
				t.Fatal(err)
			}
			awaitServed(t, served)
			mustDial(t, server, "alice")
		})
	}
	t.Run("failed upgrade", func(t *testing.T) {
		server, _, served := limitedServer(t, 1, 1)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-User", "alice")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("plain GET upgraded: %d", resp.StatusCode)
		}
		awaitServed(t, served)
		mustDial(t, server, "alice")
	})
}
