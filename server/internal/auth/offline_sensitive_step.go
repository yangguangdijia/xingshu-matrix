package auth

import (
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const offlineStepUpLifetime = 5 * time.Minute

// OfflineSensitiveStep identifies one operation on a versioned resource within
// an exact scope. ScopeID is a trusted opaque partition ID, not a wildcard.
type OfflineSensitiveStep struct {
	Tenant, Environment, ScopeID   string
	Operation, ResourceID, Version string
}

// OfflineStepAuthority is a trusted policy result at ObservedAt for the exact
// session and step. Allowed represents ordinary authorization, independently
// of this second factor. PolicyVersion must change when the rule changes.
type OfflineStepAuthority struct {
	Step           OfflineSensitiveStep
	Binding        OfflineSessionBinding
	ObservedAt     time.Time
	Allowed        bool
	PolicyVersion  string
	CurrentRoles   []string
	RequiredRole   string
	RequiredFactor string
}

// OfflineStepVerification is an already-verified local MFA fixture result. It
// must never be populated from an untrusted claim, request or recovery code.
type OfflineStepVerification struct {
	Step          OfflineSensitiveStep
	Binding       OfflineSessionBinding
	PolicyVersion string
	Factor        string
	VerifiedAt    time.Time
}

type OfflineStepDecision string

const (
	OfflineStepDenied               OfflineStepDecision = "denied"
	OfflineStepSessionUnavailable   OfflineStepDecision = "session_unavailable"
	OfflineStepVerificationRequired OfflineStepDecision = "verification_required"
	OfflineStepFactorUnavailable    OfflineStepDecision = "factor_unavailable"
	OfflineStepVerified             OfflineStepDecision = "verified"
)

// EvaluateOfflineSensitiveStep checks an already-authorized synthetic step.
// It never grants an operation, verifies a factor, or executes any action.
func EvaluateOfflineSensitiveStep(now time.Time, expected OfflineSessionBinding, identity OfflineFederatedIdentity, session OfflineSessionSnapshot, idleTimeout time.Duration, step OfflineSensitiveStep, authority OfflineStepAuthority, verification *OfflineStepVerification) OfflineStepDecision {
	if EvaluateOfflineFederatedSession(now, expected, identity, session, idleTimeout) != OfflineSessionCurrent {
		return OfflineStepSessionUnavailable
	}
	if !validOfflineSensitiveStep(step) || step.Tenant != expected.Tenant || authority.Step != step || authority.Binding != expected ||
		!authority.ObservedAt.Equal(now) || !authority.Allowed || !validOfflineAuthID(authority.PolicyVersion) || !validOfflineRole(authority.RequiredRole) ||
		len(authority.CurrentRoles) > 128 || !slices.Contains(authority.CurrentRoles, authority.RequiredRole) {
		return OfflineStepDenied
	}
	switch authority.RequiredFactor {
	case "webauthn":
		return OfflineStepFactorUnavailable
	case "totp":
	default:
		return OfflineStepDenied
	}
	if verification == nil || verification.Step != step || verification.Binding != expected || verification.PolicyVersion != authority.PolicyVersion ||
		verification.Factor != authority.RequiredFactor || !validOfflineAuthTime(verification.VerifiedAt) || verification.VerifiedAt.Before(session.CreatedAt) ||
		verification.VerifiedAt.After(now) || now.Sub(verification.VerifiedAt) >= offlineStepUpLifetime {
		return OfflineStepVerificationRequired
	}
	return OfflineStepVerified
}

func validOfflineSensitiveStep(s OfflineSensitiveStep) bool {
	switch s.Operation {
	case "bastion.connect", "production.change", "secret.read", "recording.read", "audit.export":
	default:
		return false
	}
	return validOfflineAuthID(s.Tenant) && validOfflineAuthID(s.Environment) && validOfflineAuthID(s.ScopeID) &&
		validOfflineAuthID(s.ResourceID) && validOfflineAuthID(s.Version)
}

func validOfflineRole(role string) bool {
	return validOfflineAuthID(role) && rbac.ValidCode(role+":read")
}
