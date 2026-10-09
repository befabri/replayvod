package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/repository/sqliteadapter"
	"github.com/befabri/replayvod/server/internal/testdb"
	"github.com/befabri/replayvod/server/internal/twitch"
)

// newPerCodeTwitch signs in a distinct Twitch user per OAuth code: code "c1"
// becomes user "twitch-c1".
func newPerCodeTwitch(t *testing.T) *twitch.Client {
	t.Helper()
	tc := twitch.NewClient("client-id", "secret", discardLog())
	tc.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case r.URL.Host == "id.twitch.tv":
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			body = fmt.Sprintf(`{"access_token":%q,"refresh_token":"refresh","expires_in":3600,"token_type":"bearer"}`, r.PostForm.Get("code"))
		case strings.HasSuffix(r.URL.Path, "/users"):
			code := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			body = fmt.Sprintf(`{"data":[{"id":"twitch-%s","login":"user_%s","display_name":"User %s"}]}`, code, code, code)
		default:
			t.Errorf("unexpected twitch request: %s", r.URL.String())
			body = "{}"
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	return tc
}

func openOwnerSetup(t *testing.T, s *Service) string {
	t.Helper()
	raw, err := s.OpenOwnerSetup(context.Background())
	if err != nil {
		t.Fatalf("OpenOwnerSetup: %v", err)
	}
	if raw == "" {
		t.Fatal("OpenOwnerSetup returned no token for an unclaimed server")
	}
	return raw
}

// stopClock pins s to a fixed time and returns a function that moves it on.
func stopClock(s *Service) (advance func(time.Duration)) {
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	return func(d time.Duration) { now = now.Add(d) }
}

func signIn(t *testing.T, s *Service, code string) *repository.User {
	t.Helper()
	res, err := s.HandleOAuthCallback(context.Background(), code, "https://app/callback", "verifier", "")
	if err != nil {
		t.Fatalf("sign in with %s: %v", code, err)
	}
	return res.User
}

func requireInviteInvalid(t *testing.T, err error) {
	t.Helper()
	var denied *ErrLoginDenied
	if !errors.As(err, &denied) || denied.Reason != "invite_invalid" {
		t.Fatalf("err = %v, want ErrLoginDenied invite_invalid", err)
	}
}

func TestOpenOwnerSetup(t *testing.T) {
	cases := []struct {
		name          string
		ownerTwitchID string
		users         []repository.User
		wantToken     bool
	}{
		{"empty server", "", nil, true},
		{"users but no owner", "", []repository.User{{ID: "v", Login: "v", DisplayName: "V", Role: "viewer"}, {ID: "a", Login: "a", DisplayName: "A", Role: "admin"}}, true},
		{"owner exists", "", []repository.User{{ID: "o", Login: "o", DisplayName: "O", Role: "owner"}}, false},
		{"owner configured", "123", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
			for _, u := range tc.users {
				if _, err := repo.UpsertUser(ctx, &u); err != nil {
					t.Fatalf("seed user: %v", err)
				}
			}
			s := New(repo, nil, nil, Config{OwnerTwitchID: tc.ownerTwitchID}, discardLog())
			raw, err := s.OpenOwnerSetup(ctx)
			if err != nil {
				t.Fatalf("OpenOwnerSetup: %v", err)
			}
			if (raw != "") != tc.wantToken {
				t.Fatalf("OpenOwnerSetup token = %q, want token %v", raw, tc.wantToken)
			}
		})
	}
}

type ownerLookupFailureRepo struct {
	repository.Repository
	err error
}

func (r ownerLookupFailureRepo) HasUserWithRole(context.Context, string) (bool, error) {
	return false, r.err
}

func TestOpenOwnerSetup_LookupFailureOpensNothing(t *testing.T) {
	lookupErr := errors.New("db down")
	s := New(ownerLookupFailureRepo{err: lookupErr}, nil, nil, Config{}, discardLog())
	raw, err := s.OpenOwnerSetup(context.Background())
	if raw != "" || !errors.Is(err, lookupErr) {
		t.Fatalf("OpenOwnerSetup = (%q, %v), want no token and the lookup error", raw, err)
	}
}

func TestHandleOAuthCallback_FirstSignInDuringClaimWindowBecomesOwner(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newPerCodeTwitch(t), Config{}, discardLog())
	advance := stopClock(s)
	raw := openOwnerSetup(t, s)
	advance(OwnerClaimWindow - time.Nanosecond)

	if first := signIn(t, s, "c1"); first.Role != "owner" {
		t.Fatalf("first sign-in in the claim window = %q, want owner", first.Role)
	}
	if stored, err := repo.GetUser(ctx, "twitch-c1"); err != nil || stored.Role != "owner" {
		t.Fatalf("persisted first sign-in = %+v, %v; want owner", stored, err)
	}
	if ok, err := repo.IsWhitelisted(ctx, "twitch-c1"); err != nil || !ok {
		t.Fatalf("IsWhitelisted(owner) = %v, %v; want true so a later whitelist keeps the owner in", ok, err)
	}
	if second := signIn(t, s, "c2"); second.Role != "viewer" {
		t.Fatalf("second sign-in = %q, want viewer", second.Role)
	}
	// Claiming the server closes the setup link too.
	_, err := s.HandleOAuthCallback(ctx, "c3", "https://app/callback", "verifier", raw)
	requireInviteInvalid(t, err)
}

func TestHandleOAuthCallback_FirstSignInAfterClaimWindowIsViewer(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	advance := stopClock(s)
	raw := openOwnerSetup(t, s)
	advance(OwnerClaimWindow)

	if late := signIn(t, s, "code"); late.Role != "viewer" {
		t.Fatalf("sign-in once the claim window closed = %q, want viewer", late.Role)
	}
	// The setup link outlasts the window.
	res, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", raw)
	if err != nil || res.User.Role != "owner" {
		t.Fatalf("setup link after the window = %+v, %v; want owner", res, err)
	}
}

func TestHandleOAuthCallback_FirstSignInIsViewerWithoutAClaimWindow(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ownerTwitchID string
		seedOwner     bool
		openSetup     bool
	}{
		{name: "OWNER_TWITCH_ID set", ownerTwitchID: "123", openSetup: true},
		{name: "server already owned", seedOwner: true, openSetup: true},
		{name: "setup never opened"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
			if tc.seedOwner {
				if _, err := repo.UpsertUser(ctx, &repository.User{ID: "owner-1", Login: "owner", DisplayName: "Owner", Role: "owner"}); err != nil {
					t.Fatalf("seed owner: %v", err)
				}
			}
			s := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{OwnerTwitchID: tc.ownerTwitchID}, discardLog())
			if tc.openSetup {
				if raw, err := s.OpenOwnerSetup(ctx); err != nil || raw != "" {
					t.Fatalf("OpenOwnerSetup = %q, %v; want nothing opened", raw, err)
				}
			}
			if user := signIn(t, s, "code"); user.Role != "viewer" {
				t.Fatalf("first sign-in = %q, want viewer", user.Role)
			}
		})
	}
}

func TestHandleOAuthCallback_ClaimWindowKeepsTheWhitelist(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newPerCodeTwitch(t), Config{WhitelistEnabled: true}, discardLog())
	openOwnerSetup(t, s)

	_, err := s.HandleOAuthCallback(ctx, "c1", "https://app/callback", "verifier", "")
	var denied *ErrLoginDenied
	if !errors.As(err, &denied) || denied.Reason != "not_whitelisted" {
		t.Fatalf("unlisted sign-in in the claim window err = %v, want not_whitelisted", err)
	}
	if err := repo.AddToWhitelist(ctx, "twitch-c2"); err != nil {
		t.Fatal(err)
	}
	if user := signIn(t, s, "c2"); user.Role != "owner" {
		t.Fatalf("whitelisted first sign-in = %q, want owner", user.Role)
	}
}

func TestHandleOAuthCallback_OwnerAppearingDuringClaimWindowLeavesAnOrdinarySignIn(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	raw := openOwnerSetup(t, s)
	if _, err := repo.UpsertUser(ctx, &repository.User{ID: "owner-1", Login: "owner", DisplayName: "Owner", Role: "owner"}); err != nil {
		t.Fatalf("seed owner: %v", err)
	}

	if user := signIn(t, s, "code"); user.Role != "viewer" {
		t.Fatalf("sign-in once an owner exists = %q, want viewer", user.Role)
	}
	if ok, err := repo.IsWhitelisted(ctx, "twitch-1"); err != nil || ok {
		t.Fatalf("abandoned claim left the user whitelisted: %v, %v", ok, err)
	}
	_, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", raw)
	requireInviteInvalid(t, err)
}

func TestHandleOAuthCallback_ConcurrentFirstSignInsGrantOneOwner(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newPerCodeTwitch(t), Config{}, discardLog())
	openOwnerSetup(t, s)

	const signIns = 8
	errs := make([]error, signIns)
	var wg sync.WaitGroup
	for i := range signIns {
		wg.Go(func() {
			_, errs[i] = s.HandleOAuthCallback(ctx, fmt.Sprintf("c%d", i), "https://app/callback", "verifier", "")
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("sign-in %d: %v", i, err)
		}
	}
	users, err := repo.ListUsers(ctx)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	owners := 0
	for _, u := range users {
		if u.Role == "owner" {
			owners++
		}
	}
	if owners != 1 || len(users) != signIns {
		t.Fatalf("owners = %d, users = %d; want exactly one owner among %d accounts", owners, len(users), signIns)
	}
}

func TestHandleOAuthCallback_OwnerSetupClaimsServerOnce(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newPerCodeTwitch(t), Config{WhitelistEnabled: true}, discardLog())
	raw := openOwnerSetup(t, s)

	res, err := s.HandleOAuthCallback(ctx, "c1", "https://app/callback", "verifier", raw)
	if err != nil {
		t.Fatalf("claim with setup link: %v", err)
	}
	if res.User.ID != "twitch-c1" || res.User.Role != "owner" {
		t.Fatalf("claimed user = %+v, want twitch-c1 as owner", res.User)
	}
	stored, err := repo.GetUser(ctx, "twitch-c1")
	if err != nil || stored.Role != "owner" {
		t.Fatalf("persisted owner = %+v, %v; want owner", stored, err)
	}
	if ok, err := repo.IsWhitelisted(ctx, "twitch-c1"); err != nil || !ok {
		t.Fatalf("IsWhitelisted(owner) = %v, %v; want true", ok, err)
	}
	if _, err := s.HandleOAuthCallback(ctx, "c1", "https://app/callback", "verifier", ""); err != nil {
		t.Fatalf("owner's ordinary sign-in must pass the whitelist: %v", err)
	}

	_, err = s.HandleOAuthCallback(ctx, "c2", "https://app/callback", "verifier", raw)
	requireInviteInvalid(t, err)
	if _, err := repo.GetUser(ctx, "twitch-c2"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("reused setup link created a user, GetUser err = %v", err)
	}
}

func TestHandleOAuthCallback_OwnerSetupPromotesExistingViewer(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	advance := stopClock(s)
	raw := openOwnerSetup(t, s)
	advance(OwnerClaimWindow)
	if _, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", ""); err != nil {
		t.Fatalf("sign in before claiming: %v", err)
	}

	res, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", raw)
	if err != nil {
		t.Fatalf("claim with setup link: %v", err)
	}
	if res.User.Role != "owner" {
		t.Fatalf("role after claim = %q, want owner", res.User.Role)
	}
	stored, err := repo.GetUser(ctx, "twitch-1")
	if err != nil || stored.Role != "owner" {
		t.Fatalf("persisted role = %+v, %v; want owner", stored, err)
	}
}

func TestHandleOAuthCallback_OwnerSetupRefusedOnceOwnerExists(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	raw := openOwnerSetup(t, s)
	if _, err := repo.UpsertUser(ctx, &repository.User{ID: "owner-1", Login: "owner", DisplayName: "Owner", Role: "owner"}); err != nil {
		t.Fatalf("seed owner: %v", err)
	}

	_, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", raw)
	requireInviteInvalid(t, err)
	if _, err := repo.GetUser(ctx, "twitch-1"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("refused claim persisted a user, GetUser err = %v", err)
	}
	if ok, err := repo.IsWhitelisted(ctx, "twitch-1"); err != nil || ok {
		t.Fatalf("refused claim whitelisted the user: %v, %v", ok, err)
	}
}

func TestHandleOAuthCallback_OwnerSetupDoesNotSurviveRestart(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	raw := openOwnerSetup(t, New(repo, nil, nil, Config{}, discardLog()))
	restarted := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	openOwnerSetup(t, restarted)

	_, err := restarted.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", raw)
	requireInviteInvalid(t, err)
}

func TestHandleOAuthCallback_ConcurrentOwnerSetupClaimsGrantOneOwner(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(repo, nil, newPerCodeTwitch(t), Config{}, discardLog())
	raw := openOwnerSetup(t, s)

	const claimants = 8
	errs := make([]error, claimants)
	var wg sync.WaitGroup
	for i := range claimants {
		wg.Go(func() {
			_, errs[i] = s.HandleOAuthCallback(ctx, fmt.Sprintf("c%d", i), "https://app/callback", "verifier", raw)
		})
	}
	wg.Wait()

	claimed := 0
	for i, err := range errs {
		if err == nil {
			claimed++
			continue
		}
		var denied *ErrLoginDenied
		if !errors.As(err, &denied) || denied.Reason != "invite_invalid" {
			t.Errorf("claimant %d err = %v, want success or invite_invalid", i, err)
		}
	}
	users, err := repo.ListUsers(ctx)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	owners := 0
	for _, u := range users {
		if u.Role == "owner" {
			owners++
		}
	}
	if claimed != 1 || owners != 1 || len(users) != 1 {
		t.Fatalf("claims = %d, owners = %d, users = %d; want exactly one claimed owner", claimed, owners, len(users))
	}
}

// whitelistFailureRepo fails AddToWhitelist inside transactions while failures
// is above zero.
type whitelistFailureRepo struct {
	repository.Repository
	failures *int
}

func (r whitelistFailureRepo) AddToWhitelist(ctx context.Context, id string) error {
	if *r.failures > 0 {
		*r.failures--
		return errors.New("whitelist unavailable")
	}
	return r.Repository.AddToWhitelist(ctx, id)
}

func (r whitelistFailureRepo) WithTx(ctx context.Context, fn func(repository.Repository) error) error {
	return r.Repository.WithTx(ctx, func(tx repository.Repository) error {
		return fn(whitelistFailureRepo{Repository: tx, failures: r.failures})
	})
}

func TestHandleOAuthCallback_FailedOwnerClaimCanRetry(t *testing.T) {
	for _, viaLink := range []bool{true, false} {
		name := "first sign-in"
		if viaLink {
			name = "setup link"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
			failures := 1
			s := New(whitelistFailureRepo{Repository: repo, failures: &failures}, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
			raw := openOwnerSetup(t, s)
			token := ""
			if viaLink {
				token = raw
			}

			_, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", token)
			var denied *ErrLoginDenied
			if err == nil || errors.As(err, &denied) {
				t.Fatalf("claim on failed write err = %v, want a storage error", err)
			}
			if _, err := repo.GetUser(ctx, "twitch-1"); !errors.Is(err, repository.ErrNotFound) {
				t.Fatalf("failed claim persisted a user, GetUser err = %v", err)
			}

			res, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", token)
			if err != nil {
				t.Fatalf("retry claim: %v", err)
			}
			if res.User.Role != "owner" {
				t.Fatalf("retried claim role = %q, want owner", res.User.Role)
			}
		})
	}
}

// noUserListingRepo fails ListUsers, which owner checks must not need.
type noUserListingRepo struct {
	repository.Repository
}

func (noUserListingRepo) ListUsers(context.Context) ([]repository.User, error) {
	return nil, errors.New("owner checks must not load every account")
}

func (r noUserListingRepo) WithTx(ctx context.Context, fn func(repository.Repository) error) error {
	return r.Repository.WithTx(ctx, func(tx repository.Repository) error {
		return fn(noUserListingRepo{tx})
	})
}

func TestOwnerSetupChecksForAnOwnerWithoutListingUsers(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	s := New(noUserListingRepo{repo}, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	raw := openOwnerSetup(t, s)

	res, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", raw)
	if err != nil {
		t.Fatalf("claim with setup link: %v", err)
	}
	if res.User.Role != "owner" {
		t.Fatalf("claimed role = %q, want owner", res.User.Role)
	}
}

// An operator who signs in after the claim window and only then sets
// OWNER_TWITCH_ID to their own ID has a viewer account, and no setup opens
// once the ID is set.
func TestHandleOAuthCallback_ConfiguredOwnerClaimsUnownedServerFromExistingAccount(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	unconfigured := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{}, discardLog())
	advance := stopClock(unconfigured)
	openOwnerSetup(t, unconfigured)
	advance(OwnerClaimWindow)
	if res, err := unconfigured.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", ""); err != nil || res.User.Role != "viewer" {
		t.Fatalf("sign-in before configuring the owner = %+v, %v; want viewer", res, err)
	}

	restarted := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{OwnerTwitchID: "twitch-1"}, discardLog())
	if raw, err := restarted.OpenOwnerSetup(ctx); err != nil || raw != "" {
		t.Fatalf("OpenOwnerSetup with OWNER_TWITCH_ID set = %q, %v; want no link", raw, err)
	}
	res, err := restarted.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", "")
	if err != nil {
		t.Fatalf("configured owner sign-in: %v", err)
	}
	if res.User.Role != "owner" {
		t.Fatalf("configured owner role = %q, want owner", res.User.Role)
	}
	if stored, err := repo.GetUser(ctx, "twitch-1"); err != nil || stored.Role != "owner" {
		t.Fatalf("persisted configured owner = %+v, %v; want owner", stored, err)
	}
}

func TestHandleOAuthCallback_ConfiguredOwnerKeepsRoleOnClaimedServer(t *testing.T) {
	ctx := context.Background()
	repo := sqliteadapter.New(testdb.NewSQLiteDB(t))
	for _, u := range []repository.User{
		{ID: "owner-1", Login: "owner", DisplayName: "Owner", Role: "owner"},
		{ID: "twitch-1", Login: "streamer", DisplayName: "Streamer", Role: "viewer"},
	} {
		if _, err := repo.UpsertUser(ctx, &u); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	s := New(repo, nil, newStubbedTwitch(t, stubUserJSON), Config{OwnerTwitchID: "twitch-1"}, discardLog())

	res, err := s.HandleOAuthCallback(ctx, "code", "https://app/callback", "verifier", "")
	if err != nil {
		t.Fatalf("HandleOAuthCallback: %v", err)
	}
	if res.User.Role != "viewer" {
		t.Fatalf("configured account role on a claimed server = %q, want viewer kept", res.User.Role)
	}
}
