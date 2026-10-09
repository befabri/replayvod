package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/befabri/replayvod/server/internal/config"
	"github.com/befabri/replayvod/server/internal/eventbus"
	"github.com/befabri/replayvod/server/internal/repository/sqliteadapter"
	"github.com/befabri/replayvod/server/internal/server/api/auth"
	"github.com/befabri/replayvod/server/internal/session"
	"github.com/befabri/replayvod/server/internal/testdb"
	"github.com/befabri/replayvod/server/internal/twitch"
)

// ownerSetupLog records what startup announced about claiming the server: the
// claim window of each "No owner yet" line and the url of each setup link.
type ownerSetupLog struct {
	windows, urls []string
}

type ownerSetupLogHandler struct {
	slog.Handler
	mu     *sync.Mutex
	logged *ownerSetupLog
}

func (ownerSetupLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h ownerSetupLogHandler) Handle(ctx context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case strings.HasPrefix(r.Message, "No owner yet") && a.Key == "window":
			h.logged.windows = append(h.logged.windows, a.Value.String())
		case strings.HasPrefix(r.Message, "Owner setup link") && a.Key == "url":
			h.logged.urls = append(h.logged.urls, a.Value.String())
		}
		return true
	})
	return h.Handler.Handle(ctx, r)
}

func (h ownerSetupLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return ownerSetupLogHandler{Handler: h.Handler.WithAttrs(attrs), mu: h.mu, logged: h.logged}
}

func setupRouterForOwnerSetup(t *testing.T, ownerTwitchID string, whitelist bool) (http.Handler, *sqliteadapter.SQLiteAdapter, *ownerSetupLog) {
	t.Helper()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	logged := &ownerSetupLog{}
	log := slog.New(ownerSetupLogHandler{Handler: slog.DiscardHandler, mu: &sync.Mutex{}, logged: logged})
	cfg := &config.Config{Env: config.Environment{
		Host:             "localhost",
		CallbackURL:      "http://localhost/api/v1/auth/twitch/callback",
		FrontendURL:      "http://localhost:3000",
		WhitelistEnabled: whitelist,
		OwnerTwitchID:    ownerTwitchID,
	}}
	mgr, err := session.NewManager(repo, "owner-setup-session-secret-0123456789", false, log)
	if err != nil {
		t.Fatal(err)
	}
	tc := twitch.NewClient("client", "secret", log)
	tc.SetHTTPClient(&http.Client{Transport: apiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"data":[]}`
		switch {
		case req.URL.Host == "id.twitch.tv":
			body = `{"access_token":"user-token","refresh_token":"refresh-token","expires_in":3600,"token_type":"bearer"}`
		case strings.HasSuffix(req.URL.Path, "/users"):
			body = `{"data":[{"id":"12345","login":"stranger","display_name":"Stranger"}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	bus := eventbus.New()
	router, closeRouter := SetupRouter(cfg, repo, mgr, tc, nil, nil, nil, bus, nil, nil, nil, log, testRecordingServices(t, cfg, repo, bus, log))
	t.Cleanup(func() { _ = closeRouter() })
	return router, repo, logged
}

// signInThrough starts OAuth from the dashboard invite link and completes the
// callback with the cookies the start step set.
func signInThrough(t *testing.T, router http.Handler, link string) *httptest.ResponseRecorder {
	t.Helper()
	token := strings.TrimPrefix(link, "http://localhost:3000/invite/")
	return oauthSignIn(t, router, "/api/v1/auth/twitch?invite="+url.QueryEscape(token))
}

// oauthSignIn starts OAuth at startPath and completes the callback with the
// cookies the start step set.
func oauthSignIn(t *testing.T, router http.Handler, startPath string) *httptest.ResponseRecorder {
	t.Helper()
	start := httptest.NewRecorder()
	router.ServeHTTP(start, httptest.NewRequest(http.MethodGet, startPath, nil))
	if start.Code != http.StatusTemporaryRedirect {
		t.Fatalf("OAuth start = %d: %s", start.Code, start.Body.String())
	}
	authorize, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/twitch/callback?code=code&state="+url.QueryEscape(authorize.Query().Get("state")), nil)
	for _, c := range start.Result().Cookies() {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func TestSetupRouterLogsOwnerSetupLinkThatClaimsTheServer(t *testing.T) {
	router, repo, logged := setupRouterForOwnerSetup(t, "", true)
	links := logged.urls
	if len(links) != 1 || !strings.HasPrefix(links[0], "http://localhost:3000/invite/") {
		t.Fatalf("owner setup links = %q, want one dashboard invite link", links)
	}

	rr := signInThrough(t, router, links[0])
	if rr.Code != http.StatusTemporaryRedirect || rr.Header().Get("Location") != "http://localhost:3000/dashboard" {
		t.Fatalf("claim = %d to %q: %s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
	}
	user, err := repo.GetUser(t.Context(), "12345")
	if err != nil || user.Role != "owner" {
		t.Fatalf("claimed user = %+v, %v; want owner", user, err)
	}

	again := signInThrough(t, router, links[0])
	if again.Header().Get("Location") != "http://localhost:3000/login?error=invite_invalid" {
		t.Fatalf("reused setup link = %d to %q, want invite_invalid", again.Code, again.Header().Get("Location"))
	}
}

func TestSetupRouterLogsNoOwnerSetupWhenOwnerConfigured(t *testing.T) {
	_, _, logged := setupRouterForOwnerSetup(t, "67890", false)
	if len(logged.urls) != 0 || len(logged.windows) != 0 {
		t.Fatalf("owner setup log = %+v, want nothing when OWNER_TWITCH_ID is set", logged)
	}
}

func TestSetupRouterFirstSignInDuringTheClaimWindowClaimsTheServer(t *testing.T) {
	router, repo, logged := setupRouterForOwnerSetup(t, "", false)
	if len(logged.windows) != 1 || logged.windows[0] != auth.OwnerClaimWindow.String() {
		t.Fatalf("claim windows logged = %q, want one of %s", logged.windows, auth.OwnerClaimWindow)
	}

	rr := oauthSignIn(t, router, "/api/v1/auth/twitch")
	if rr.Code != http.StatusTemporaryRedirect || rr.Header().Get("Location") != "http://localhost:3000/dashboard" {
		t.Fatalf("first sign-in = %d to %q: %s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
	}
	if user, err := repo.GetUser(t.Context(), "12345"); err != nil || user.Role != "owner" {
		t.Fatalf("first sign-in = %+v, %v; want owner", user, err)
	}
}
