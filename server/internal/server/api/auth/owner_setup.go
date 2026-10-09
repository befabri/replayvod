package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"github.com/befabri/replayvod/server/internal/invite"
	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
)

// OwnerClaimWindow is how long after startup the first sign-in claims a server
// that has no owner, when OwnerTwitchID is empty.
const OwnerClaimWindow = 10 * time.Minute

// errOwnerExists rolls back a claim that found an owner already in place.
var errOwnerExists = errors.New("auth: server already has an owner")

// OpenOwnerSetup opens a server without an owner to be claimed when
// OwnerTwitchID is empty. The first sign-in within OwnerClaimWindow claims it,
// and so does the returned single-use invitation token at any time. It returns
// "" when an owner exists or OwnerTwitchID is set, since that account claims
// the server by signing in. Both live only in memory, so every start reopens
// them until ownership is claimed.
func (s *Service) OpenOwnerSetup(ctx context.Context) (string, error) {
	if s.cfg.OwnerTwitchID != "" {
		return "", nil
	}
	claimed, err := s.repo.HasUserWithRole(ctx, middleware.RoleOwner)
	if err != nil || claimed {
		return "", err
	}
	raw, err := invite.GenerateToken()
	if err != nil {
		return "", err
	}
	s.setupMu.Lock()
	s.setupHash = invite.HashToken(raw)
	s.claimUntil = s.now().Add(OwnerClaimWindow)
	s.setupMu.Unlock()
	return raw, nil
}

// claimFirstSignIn makes profile owner when it signs in while the claim window
// is open. It reports false when the window is closed or an owner exists,
// leaving an ordinary sign-in.
func (s *Service) claimFirstSignIn(ctx context.Context, profile *repository.User) (*repository.User, bool, error) {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.claimUntil.IsZero() || !s.now().Before(s.claimUntil) {
		return nil, false, nil
	}
	user, err := s.claimLocked(ctx, profile)
	if errors.Is(err, errOwnerExists) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("claim ownership: %w", err)
	}
	return user, true, nil
}

// claimOwnership redeems the owner setup token. It reports false when raw is
// not that token, leaving it to ordinary invite redemption.
func (s *Service) claimOwnership(ctx context.Context, raw string, profile *repository.User) (*repository.User, bool, error) {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.setupHash == "" || subtle.ConstantTimeCompare([]byte(invite.HashToken(raw)), []byte(s.setupHash)) != 1 {
		return nil, false, nil
	}
	user, err := s.claimLocked(ctx, profile)
	if errors.Is(err, errOwnerExists) {
		err = &ErrLoginDenied{Reason: "invite_invalid"}
	}
	if err != nil {
		return nil, true, fmt.Errorf("claim ownership: %w", err)
	}
	return user, true, nil
}

// claimLocked makes profile owner unless the server already has one, then
// closes setup either way. A failed claim leaves setup open to retry. The
// caller holds setupMu, so claims never race each other.
func (s *Service) claimLocked(ctx context.Context, profile *repository.User) (*repository.User, error) {
	var user *repository.User
	err := s.repo.WithTx(ctx, func(tx repository.Repository) error {
		// Write first so SQLite takes its write lock before the owner check
		// reads. The owner stays whitelisted if the whitelist is turned on later.
		if err := tx.AddToWhitelist(ctx, profile.ID); err != nil {
			return fmt.Errorf("whitelist owner: %w", err)
		}
		claimed, err := tx.HasUserWithRole(ctx, middleware.RoleOwner)
		if err != nil {
			return err
		}
		if claimed {
			return errOwnerExists
		}
		user, err = s.upsertOAuthUser(ctx, tx, profile)
		if err != nil {
			return err
		}
		if user.Role != middleware.RoleOwner {
			if err := tx.UpdateUserRole(ctx, user.ID, middleware.RoleOwner); err != nil {
				return fmt.Errorf("grant owner role: %w", err)
			}
			user.Role = middleware.RoleOwner
		}
		return nil
	})
	if err == nil || errors.Is(err, errOwnerExists) {
		s.setupHash = ""
		s.claimUntil = time.Time{}
	}
	if err != nil {
		return nil, err
	}
	s.log.Info("ownership claimed", "twitch_id", user.ID, "login", user.Login)
	return user, nil
}
