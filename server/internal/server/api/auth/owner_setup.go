package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"

	"github.com/befabri/replayvod/server/internal/invite"
	"github.com/befabri/replayvod/server/internal/repository"
	"github.com/befabri/replayvod/server/internal/server/api/middleware"
)

// OpenOwnerSetup returns a single-use invitation token that makes its redeemer
// owner, or "" when an owner already exists or OwnerTwitchID is set, since that
// account claims an unowned server by signing in. The token lives only in
// memory, so each start replaces it until ownership is claimed.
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
	s.setupMu.Unlock()
	return raw, nil
}

// claimOwnership redeems the owner setup token. It reports false when raw is
// not that token, leaving it to ordinary invite redemption.
func (s *Service) claimOwnership(ctx context.Context, raw string, profile *repository.User) (*repository.User, bool, error) {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.setupHash == "" || subtle.ConstantTimeCompare([]byte(invite.HashToken(raw)), []byte(s.setupHash)) != 1 {
		return nil, false, nil
	}
	var user *repository.User
	err := s.repo.WithTx(ctx, func(tx repository.Repository) error {
		// Write first so SQLite takes its write lock before the owner check
		// reads.
		if err := tx.AddToWhitelist(ctx, profile.ID); err != nil {
			return fmt.Errorf("whitelist owner: %w", err)
		}
		claimed, err := tx.HasUserWithRole(ctx, middleware.RoleOwner)
		if err != nil {
			return err
		}
		if claimed {
			return &ErrLoginDenied{Reason: "invite_invalid"}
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
	var denied *ErrLoginDenied
	if err == nil || errors.As(err, &denied) {
		s.setupHash = ""
	}
	if err != nil {
		return nil, true, fmt.Errorf("claim ownership: %w", err)
	}
	s.log.Info("ownership claimed", "twitch_id", user.ID, "login", user.Login)
	return user, true, nil
}
