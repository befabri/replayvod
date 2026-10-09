package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/config"
	"github.com/befabri/replayvod/server/internal/eventbus"
	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/repository/sqliteadapter"
	schedulesvc "github.com/befabri/replayvod/server/internal/service/schedule"
	"github.com/befabri/replayvod/server/internal/session"
	"github.com/befabri/replayvod/server/internal/testdb"
	"github.com/befabri/replayvod/server/internal/twitch"
)

// webhookMismatchIPs records the ip attribute of webhook signature failures.
type webhookMismatchIPs struct {
	mu  sync.Mutex
	ips []string
}

func (h *webhookMismatchIPs) Enabled(context.Context, slog.Level) bool { return true }

func (h *webhookMismatchIPs) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "webhook signature mismatch" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "ip" {
			h.mu.Lock()
			h.ips = append(h.ips, a.Value.String())
			h.mu.Unlock()
		}
		return true
	})
	return nil
}

func (h *webhookMismatchIPs) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *webhookMismatchIPs) WithGroup(string) slog.Handler      { return h }

func (h *webhookMismatchIPs) last() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ips) == 0 {
		return ""
	}
	return h.ips[len(h.ips)-1]
}

func TestRouterRecordsClientAddressFromTrustedProxies(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	mismatches := &webhookMismatchIPs{}
	log := slog.New(mismatches)
	sessionMgr, err := session.NewManager(repo, "client-address-test-session-secret-0123456789", false, log)
	if err != nil {
		t.Fatalf("session.NewManager: %v", err)
	}
	cfg := &config.Config{
		Env: config.Environment{
			HMACSecret:           routerWebhookSecret,
			CallbackURL:          "http://localhost:8080/api/v1/auth/twitch/callback",
			FrontendURL:          "http://localhost:3000",
			TrustedProxyPrefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
		},
		ServerMode: config.ServerModeConfig{Source: config.ServerModeConfigSourceUnset},
	}
	bus := eventbus.New()
	eventProcessor := schedulesvc.NewEventProcessor(repo, nil, nil, nil, bus, log)
	router, closeTRPC := SetupRouter(cfg, repo, sessionMgr, nil, nil, nil, nil, bus, eventProcessor, nil, nil, log, testRecordingServices(t, cfg, repo, bus, log))
	t.Cleanup(func() {
		if err := closeTRPC(); err != nil {
			t.Errorf("close tRPC router: %v", err)
		}
	})
	const userID = "client-address-user"
	if _, err := repo.UpsertUser(ctx, &repository.User{ID: userID, Login: userID, DisplayName: userID, Role: "viewer"}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	// Sign-in needs Twitch, so a test route stands in for the OAuth callback
	// behind the production middleware.
	router.Post("/test/session", func(w http.ResponseWriter, r *http.Request) {
		if err := sessionMgr.Create(r.Context(), w, userID, &session.TwitchTokens{}, r); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	for _, tc := range []struct {
		name, peer, forwarded, want string
	}{
		{"trusted proxy", "10.0.0.2:5555", "198.51.100.1, 203.0.113.9", "203.0.113.9"},
		{"untrusted peer", "198.51.100.7:5555", "203.0.113.9", "198.51.100.7"},
	} {
		t.Run(tc.name+"/session", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/test/session", nil)
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			var raw string
			for _, c := range rr.Result().Cookies() {
				if c.Name == session.CookieName {
					raw = c.Value
				}
			}
			if rr.Code != http.StatusOK || raw == "" {
				t.Fatalf("status = %d, session cookie %q: %s", rr.Code, raw, rr.Body.String())
			}
			sess, err := repo.GetSession(ctx, session.HashSessionID(raw))
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			var got string
			if sess.IPAddress != nil {
				got = *sess.IPAddress
			}
			if got != tc.want {
				t.Fatalf("session IP = %q, want %q", got, tc.want)
			}
		})
		t.Run(tc.name+"/webhook", func(t *testing.T) {
			body := routerNotificationBody("client-address-broadcaster", "client-address-sub", "client-address-event")
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/callback", strings.NewReader(body))
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			req.Header.Set(twitch.EventSubHeaderMessageID, "client-address-message")
			req.Header.Set(twitch.EventSubHeaderMessageTimestamp, time.Now().UTC().Format(time.RFC3339Nano))
			req.Header.Set(twitch.EventSubHeaderMessageSignature, "sha256=00")
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", rr.Code)
			}
			if got := mismatches.last(); got != tc.want {
				t.Fatalf("logged ip = %q, want %q", got, tc.want)
			}
		})
	}
}
