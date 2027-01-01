package auth

import (
	"context"
	"errors"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// CheckPrincipalLive re-reads the session or API token that produced p,
// bypassing the principal cache, so that a logout, expiry or revocation is seen
// at once. It does not reload roles or data scopes.
func (s *Service) CheckPrincipalLive(ctx context.Context, p *rbac.Principal) error {
	if p == nil || p.UserID <= 0 {
		return errSessionInvalid
	}
	now := s.now()
	if p.ViaToken() {
		if s.identity == nil {
			return errTokenInvalid
		}
		tokens, err := s.identity.store.ListAPITokens(ctx, p.UserID)
		if err != nil {
			return err
		}
		for i := range tokens {
			if tokens[i].ID != p.TokenID {
				continue
			}
			tokens[i].derive(now)
			if tokens[i].Status != "active" {
				return errTokenInvalid
			}
			return nil
		}
		return errTokenInvalid
	}
	if p.SessionID == "" {
		return errSessionInvalid
	}
	sess, err := s.repo.SessionByID(ctx, p.SessionID)
	if errors.Is(err, httpx.ErrNotFound) {
		return errSessionInvalid
	}
	if err != nil {
		return err
	}
	if sess.RevokedAt != nil || !sess.ExpiresAt.After(now) || sess.UserID != p.UserID {
		return errSessionInvalid
	}
	return nil
}
