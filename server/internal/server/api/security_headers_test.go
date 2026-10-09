package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/befabri/replayvod/server/internal/config"
	"github.com/befabri/replayvod/server/internal/eventbus"
	"github.com/befabri/replayvod/server/internal/repository/contracttest"
	"github.com/befabri/replayvod/server/internal/repository/sqliteadapter"
	schedulesvc "github.com/befabri/replayvod/server/internal/service/schedule"
	"github.com/befabri/replayvod/server/internal/session"
	"github.com/befabri/replayvod/server/internal/storage"
	"github.com/befabri/replayvod/server/internal/testdb"
)

func TestEveryResponseCarriesSecurityHeaders(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessionMgr, err := session.NewManager(repo, "security-headers-session-secret-0123456789", false, log)
	if err != nil {
		t.Fatalf("session.NewManager: %v", err)
	}
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("local storage: %v", err)
	}
	dashboardDir := t.TempDir()
	writeDashboardTestFile(t, filepath.Join(dashboardDir, "index.html"), "dashboard shell")
	writeDashboardTestFile(t, filepath.Join(dashboardDir, "assets", "app.js"), "console.log('dashboard')")
	cfg := &config.Config{
		App: config.AppConfig{Health: config.HealthConfig{Enabled: true}},
		Env: config.Environment{
			ScratchDir:   t.TempDir(),
			HMACSecret:   routerWebhookSecret,
			CallbackURL:  "http://localhost:8080/api/v1/auth/twitch/callback",
			FrontendURL:  "http://localhost:3000",
			DashboardDir: dashboardDir,
		},
		ServerMode: config.ServerModeConfig{Source: config.ServerModeConfigSourceUnset},
	}
	bus := eventbus.New()
	eventProcessor := schedulesvc.NewEventProcessor(repo, nil, nil, nil, bus, log)
	recordings := NewRecordingServices(cfg, repo, store, bus, log)
	if _, err := recordings.StorageHealth.Attach(ctx); err != nil {
		t.Fatalf("attach storage: %v", err)
	}
	router, closeTRPC := SetupRouter(cfg, repo, sessionMgr, nil, store, nil, nil, bus, eventProcessor, nil, nil, log, recordings)
	t.Cleanup(func() {
		if err := closeTRPC(); err != nil {
			t.Errorf("close tRPC router: %v", err)
		}
	})
	contracttest.SeedUserChannel(t, ctx, repo, "security-headers-seed-user", corsChannel)
	viewer := mintSessionCookie(t, repo, sessionMgr, "security-headers-viewer", "viewer")
	admin := mintSessionCookie(t, repo, sessionMgr, "security-headers-admin", "admin")
	media := fmt.Sprintf("/api/v1/videos/%d/parts/1/stream", (&corsHarness{repo: repo, store: store}).seedRecording(t, "security-headers", 1, 1))

	for _, tc := range []struct {
		name, method, path string
		cookie             *http.Cookie
		want               int
	}{
		{"dashboard", http.MethodGet, "/", nil, http.StatusOK},
		{"dashboard route", http.MethodGet, "/dashboard/videos", nil, http.StatusOK},
		{"static asset", http.MethodGet, "/assets/app.js", nil, http.StatusOK},
		{"health", http.MethodGet, "/api/v1/health", nil, http.StatusOK},
		{"tRPC", http.MethodGet, "/trpc/system.listInvites", admin, http.StatusOK},
		{"tRPC unauthorized", http.MethodGet, "/trpc/system.listInvites", nil, http.StatusUnauthorized},
		{"media", http.MethodGet, media, viewer, http.StatusOK},
		{"media probe", http.MethodHead, media, viewer, http.StatusOK},
		{"unknown API", http.MethodGet, "/api/v1/missing", nil, http.StatusNotFound},
		{"API method", http.MethodPost, "/api/v1/health", nil, http.StatusMethodNotAllowed},
		{"dashboard method", http.MethodDelete, "/", nil, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.cookie != nil {
				req.AddCookie(tc.cookie)
			}
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("%s %s = %d, want %d: %s", tc.method, tc.path, rr.Code, tc.want, rr.Body.String())
			}
			for name, want := range map[string]string{
				"Content-Security-Policy": "frame-ancestors 'none'",
				"X-Frame-Options":         "DENY",
				"X-Content-Type-Options":  "nosniff",
				"Referrer-Policy":         "same-origin",
			} {
				if got := rr.Header().Values(name); len(got) != 1 || got[0] != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}
