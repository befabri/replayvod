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
	"github.com/befabri/replayvod/server/internal/session"
	"github.com/befabri/replayvod/server/internal/testdb"
	"github.com/befabri/replayvod/server/internal/twitch"
)

// ownerSetupLinks records the url attribute of every owner setup log line.
type ownerSetupLinks struct {
	slog.Handler
	mu   *sync.Mutex
	urls *[]string
}

func (ownerSetupLinks) Enabled(context.Context, slog.Level) bool { return true }

func (h ownerSetupLinks) Handle(ctx context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, "Owner setup link") {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "url" {
				h.mu.Lock()
				*h.urls = append(*h.urls, a.Value.String())
				h.mu.Unlock()
			}
			return true
		})
	}
	return h.Handler.Handle(ctx, r)
}

func (h ownerSetupLinks) WithAttrs(attrs []slog.Attr) slog.Handler {
	return ownerSetupLinks{Handler: h.Handler.WithAttrs(attrs), mu: h.mu, urls: h.urls}
}

func setupRouterForOwnerSetup(t *testing.T, ownerTwitchID string) (http.Handler, *sqliteadapter.SQLiteAdapter, []string) {
	t.Helper()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	var urls []string
	log := slog.New(ownerSetupLinks{Handler: slog.DiscardHandler, mu: &sync.Mutex{}, urls: &urls})
	cfg := &config.Config{Env: config.Environment{
		Host:             "localhost",
		CallbackURL:      "http://localhost/api/v1/auth/twitch/callback",
		FrontendURL:      "http://localhost:3000",
		WhitelistEnabled: true,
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
	return router, repo, urls
}

// signInThrough starts OAuth from the dashboard invite link and completes the
// callback with the cookies the start step set.
func signInThrough(t *testing.T, router http.Handler, link string) *httptest.ResponseRecorder {
	t.Helper()
	token := strings.TrimPrefix(link, "http://localhost:3000/invite/")
	start := httptest.NewRecorder()
	router.ServeHTTP(start, httptest.NewRequest(http.MethodGet, "/api/v1/auth/twitch?invite="+url.QueryEscape(token), nil))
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
	router, repo, links := setupRouterForOwnerSetup(t, "")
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

func TestSetupRouterLogsNoOwnerSetupLinkWhenOwnerConfigured(t *testing.T) {
	_, _, links := setupRouterForOwnerSetup(t, "67890")
	if len(links) != 0 {
		t.Fatalf("owner setup links = %q, want none when OWNER_TWITCH_ID is set", links)
	}
}
