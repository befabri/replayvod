// Package auth authenticates Twitch users and manages local sessions and access.
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/befabri/replayvod/server/internal/ptr"
	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
	"github.com/befabri/replayvod/server/internal/session"
	"github.com/befabri/replayvod/server/internal/twitch"
)

// ErrSessionNotOwned covers missing and other users' sessions, preventing ownership enumeration.
var ErrSessionNotOwned = errors.New("auth: session not owned by user")

// ErrLoginDenied rejects an OAuth login; Reason is safe for the redirect query string.
type ErrLoginDenied struct {
	Reason string
}

func (e *ErrLoginDenied) Error() string { return "auth: login denied: " + e.Reason }

type Config struct {
	WhitelistEnabled bool
	// OwnerTwitchID makes a new account with this ID owner, and an existing
	// one owner while the server has none. When it is empty, ownership is
	// claimed as OpenOwnerSetup describes.
	OwnerTwitchID string
}

type Service struct {
	repo       repository.Repository
	sessionMgr *session.Manager
	twitch     *twitch.Client
	cfg        Config
	log        *slog.Logger

	now        func() time.Time
	setupMu    sync.Mutex
	setupHash  string
	claimUntil time.Time
}

func New(repo repository.Repository, sm *session.Manager, tc *twitch.Client, cfg Config, log *slog.Logger) *Service {
	return &Service{
		repo:       repo,
		sessionMgr: sm,
		twitch:     tc,
		cfg:        cfg,
		log:        log.With("domain", "auth"),
		now:        time.Now,
	}
}

// DeleteSession deletes a session without checking ownership; callers must already hold it.
func (s *Service) DeleteSession(ctx context.Context, hashedID string) error {
	return s.sessionMgr.DeleteByHash(ctx, hashedID)
}

// ListSessionsForUser returns the user's active sessions.
func (s *Service) ListSessionsForUser(ctx context.Context, userID string) ([]repository.SessionInfo, error) {
	return s.repo.ListUserSessions(ctx, userID)
}

// RevokeUserSession deletes a user's session or returns ErrSessionNotOwned.
func (s *Service) RevokeUserSession(ctx context.Context, userID, hashedID string) error {
	rows, err := s.repo.ListUserSessions(ctx, userID)
	if err != nil {
		return fmt.Errorf("list user sessions: %w", err)
	}
	for _, row := range rows {
		if row.HashedID == hashedID {
			return s.sessionMgr.DeleteByHash(ctx, hashedID)
		}
	}
	return ErrSessionNotOwned
}

type LoginResult struct {
	User   *repository.User
	Tokens *session.TwitchTokens
}

// HandleOAuthCallback authenticates a Twitch user and returns their account and
// tokens. An empty inviteToken uses ordinary whitelist checks; a valid invite
// grants access and may promote the user, while an invalid invite returns
// ErrLoginDenied. Twitch requires redirectURI to match the authorization
// request exactly.
func (s *Service) HandleOAuthCallback(ctx context.Context, code, redirectURI, codeVerifier, inviteToken string) (*LoginResult, error) {
	tokenResp, err := s.twitch.ExchangeCode(ctx, code, redirectURI, codeVerifier)
	if err != nil {
		return nil, fmt.Errorf("exchange code: %w", err)
	}

	users, err := s.twitch.GetUsers(twitch.WithUserToken(ctx, tokenResp.AccessToken), nil)
	if err != nil {
		return nil, fmt.Errorf("fetch twitch user: %w", err)
	}
	if len(users) == 0 {
		return nil, errors.New("twitch returned no user data")
	}
	tu := users[0]

	if s.cfg.WhitelistEnabled && inviteToken == "" {
		ok, err := s.repo.IsWhitelisted(ctx, tu.ID)
		if err != nil {
			return nil, fmt.Errorf("whitelist check: %w", err)
		}
		if !ok {
			s.log.Info("user not whitelisted", "twitch_id", tu.ID, "login", tu.Login)
			return nil, &ErrLoginDenied{Reason: "not_whitelisted"}
		}
	}

	profile := &repository.User{
		ID:              tu.ID,
		Login:           tu.Login,
		DisplayName:     tu.DisplayName,
		Email:           ptr.StringOrNil(tu.Email),
		ProfileImageURL: ptr.StringOrNil(tu.ProfileImageURL),
	}
	var upserted *repository.User
	if inviteToken != "" {
		upserted, err = s.redeemInvite(ctx, inviteToken, profile)
	} else {
		upserted, err = s.signIn(ctx, profile)
	}
	if err != nil {
		return nil, err
	}

	s.log.Info("user authenticated", "twitch_id", upserted.ID, "login", upserted.Login, "role", upserted.Role)

	return &LoginResult{
		User: upserted,
		Tokens: &session.TwitchTokens{
			AccessToken:  tokenResp.AccessToken,
			RefreshToken: tokenResp.RefreshToken,
			ExpiresAt:    time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second),
		},
	}, nil
}

// signIn claims a server that has no owner during its claim window and
// otherwise refreshes the account.
func (s *Service) signIn(ctx context.Context, profile *repository.User) (*repository.User, error) {
	if user, ok, err := s.claimFirstSignIn(ctx, profile); ok {
		return user, err
	}
	return s.upsertOAuthUser(ctx, s.repo, profile)
}

// upsertOAuthUser refreshes the profile without overwriting concurrent role
// changes.
func (s *Service) upsertOAuthUser(ctx context.Context, repo repository.Repository, profile *repository.User) (*repository.User, error) {
	u := *profile
	existing, err := repo.GetUser(ctx, u.ID)
	switch {
	case err == nil:
		u.Role = existing.Role
	case errors.Is(err, repository.ErrNotFound):
		u.Role = s.resolveRole(u.ID)
	default:
		return nil, fmt.Errorf("lookup user: %w", err)
	}
	// Twitch just vouched that this login is ours, so an account still
	// holding it was renamed and must not block the sign-in.
	if err := repo.ReleaseUserLogin(ctx, u.Login, u.ID); err != nil {
		return nil, fmt.Errorf("release login: %w", err)
	}
	upserted, err := repo.UpsertUser(ctx, &u)
	if err != nil {
		return nil, fmt.Errorf("upsert user: %w", err)
	}
	if err := s.claimConfiguredOwnership(ctx, repo, upserted); err != nil {
		return nil, err
	}
	return upserted, nil
}

// claimConfiguredOwnership makes the account OwnerTwitchID names owner while
// the server has none, so an operator who signed in before setting the ID is
// not locked out. A server that already has an owner keeps its roles.
func (s *Service) claimConfiguredOwnership(ctx context.Context, repo repository.Repository, u *repository.User) error {
	if s.cfg.OwnerTwitchID == "" || u.ID != s.cfg.OwnerTwitchID || u.Role == middleware.RoleOwner {
		return nil
	}
	claimed, err := repo.HasUserWithRole(ctx, middleware.RoleOwner)
	if err != nil {
		return fmt.Errorf("check for an owner: %w", err)
	}
	if claimed {
		return nil
	}
	if err := repo.UpdateUserRole(ctx, u.ID, middleware.RoleOwner); err != nil {
		return fmt.Errorf("grant configured owner role: %w", err)
	}
	u.Role = middleware.RoleOwner
	s.log.Info("configured owner claimed the server", "twitch_id", u.ID, "login", u.Login)
	return nil
}

// resolveRole never makes a new user owner unless OwnerTwitchID names them.
// Claiming a server without one goes through OpenOwnerSetup.
func (s *Service) resolveRole(twitchID string) string {
	if s.cfg.OwnerTwitchID != "" && twitchID == s.cfg.OwnerTwitchID {
		return middleware.RoleOwner
	}
	return middleware.RoleViewer
}
