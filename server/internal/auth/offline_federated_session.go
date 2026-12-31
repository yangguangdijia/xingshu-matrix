package auth

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// OfflineFederatedIdentity is a synthetic result already verified by a trusted
// fixture provider. This package cannot produce it from a token or UserInfo.
// Issuer and Subject are the exact provider identity, not a local username.
type OfflineFederatedIdentity struct {
	Issuer, Subject, ProviderSessionID string
	VerifiedAt, ExpiresAt              time.Time
}

type OfflineSessionBinding struct {
	Tenant                             string
	UserID                             int64
	LocalSessionID                     string
	Issuer, Subject, ProviderSessionID string
}

// OfflineSessionSnapshot is a trusted, point-in-time fixture, not a request
// body. LastActivityAt must represent local activity, not just refresh-token
// rotation. The fixture must check both logout sources before declaring it current.
type OfflineSessionSnapshot struct {
	Binding                          OfflineSessionBinding
	ObservedAt, CreatedAt, ExpiresAt time.Time
	LastActivityAt                   time.Time
	LocalRevokedAt, ProviderLogoutAt *time.Time
	LocalAccountActive               bool
	LogoutStateKnown                 bool
}

type OfflineSessionDecision string

const (
	OfflineSessionUnavailable OfflineSessionDecision = "unavailable"
	OfflineSessionRevoked     OfflineSessionDecision = "local_revoked"
	OfflineSessionLoggedOut   OfflineSessionDecision = "provider_logged_out"
	OfflineSessionExpired     OfflineSessionDecision = "expired"
	OfflineSessionIdle        OfflineSessionDecision = "idle_expired"
	OfflineSessionCurrent     OfflineSessionDecision = "current"
)

// EvaluateOfflineFederatedSession reports whether a synthetic session is
// current at the exact snapshot time. It does not issue, renew, or revoke one.
func EvaluateOfflineFederatedSession(now time.Time, expected OfflineSessionBinding, identity OfflineFederatedIdentity, snapshot OfflineSessionSnapshot, idleTimeout time.Duration) OfflineSessionDecision {
	if !validOfflineSessionBinding(expected) || !validOfflineAuthTime(now) || !snapshot.ObservedAt.Equal(now) || expected != snapshot.Binding ||
		identity.Issuer != expected.Issuer || identity.Subject != expected.Subject || identity.ProviderSessionID != expected.ProviderSessionID ||
		!validOfflineAuthTime(identity.VerifiedAt) || identity.VerifiedAt.After(now) || !validOfflineAuthTime(identity.ExpiresAt) || !identity.ExpiresAt.After(identity.VerifiedAt) ||
		!validOfflineAuthTime(snapshot.CreatedAt) || snapshot.CreatedAt.After(now) || !validOfflineAuthTime(snapshot.ExpiresAt) || !snapshot.ExpiresAt.After(snapshot.CreatedAt) ||
		!validOfflineAuthTime(snapshot.LastActivityAt) || snapshot.LastActivityAt.Before(snapshot.CreatedAt) || snapshot.LastActivityAt.After(now) ||
		!validOfflineLogout(snapshot.LocalRevokedAt, now) || !validOfflineLogout(snapshot.ProviderLogoutAt, now) ||
		!snapshot.LocalAccountActive || !snapshot.LogoutStateKnown || idleTimeout <= 0 || idleTimeout > 24*time.Hour {
		return OfflineSessionUnavailable
	}
	switch {
	case snapshot.LocalRevokedAt != nil:
		return OfflineSessionRevoked
	case snapshot.ProviderLogoutAt != nil:
		return OfflineSessionLoggedOut
	case !snapshot.ExpiresAt.After(now) || !identity.ExpiresAt.After(now):
		return OfflineSessionExpired
	case now.Sub(snapshot.LastActivityAt) >= idleTimeout:
		return OfflineSessionIdle
	default:
		return OfflineSessionCurrent
	}
}

func validOfflineSessionBinding(b OfflineSessionBinding) bool {
	return b.UserID > 0 && validOfflineAuthID(b.Tenant) && validOfflineAuthID(b.LocalSessionID) &&
		validOfflineAuthID(b.Issuer) && validOfflineAuthID(b.Subject) && validOfflineAuthID(b.ProviderSessionID)
}

func validOfflineAuthID(v string) bool {
	return len(v) > 0 && len(v) <= 256 && v != "*" && utf8.ValidString(v) && strings.IndexFunc(v, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) == -1
}

func validOfflineAuthTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999
}

func validOfflineLogout(at *time.Time, now time.Time) bool {
	return at == nil || validOfflineAuthTime(*at) && !at.After(now)
}
