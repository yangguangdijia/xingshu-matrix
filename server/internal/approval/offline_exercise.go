package approval

import (
	"errors"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const OfflineExerciseOrigin = "synthetic_exercise"

var errOfflineExercise = errors.New("synthetic exercise facts or authorized scope unavailable")

// OfflineExerciseScope identifies only the authorized recording partition.
// A logical service reference is not a target or address.
type OfflineExerciseScope struct {
	Tenant, Environment, Namespace, Service string
	ClusterID                               int64
}

type OfflineExerciseRegistration struct {
	ID, ScenarioRef, Revision string
	Scope                     OfflineExerciseScope
	ExpiresAt                 time.Time
}

// OfflineExerciseAccess comes from a trusted synthetic fixture after resolving
// the principal, session, exact service scope, and grant expiry independently.
type OfflineExerciseAccess struct {
	Principal  *rbac.Principal
	Scope      OfflineExerciseScope
	ValidUntil time.Time
}

type OfflineExercisePreflight struct {
	AuditReceiptID    string
	RecoveryRecordID  string
	RecoveryOwnerID   int64
	RecoveryDueAt     time.Time
	AuditAcknowledged bool
}

// OfflineExercise only holds records. Passing preflight is not a grant to
// perform any action, and there is no operation or execution payload.
type OfflineExercise struct {
	registration              OfflineExerciseRegistration
	creatorID, reviewerID     int64
	registeredAt, preflightAt time.Time
	preflight                 OfflineExercisePreflight
	preflightUntil            time.Time
	stopped                   bool
	recovery                  OfflineExerciseEvent
	recoveryCount             int
	events                    []OfflineExerciseEvent
}

func RegisterOfflineExercise(r OfflineExerciseRegistration, access OfflineExerciseAccess, now time.Time) (OfflineExercise, error) {
	if !validOfflineChangeValue(r.ID) || !validOfflineChangeValue(r.ScenarioRef) || !validOfflineChangeValue(r.Revision) ||
		!offlineExerciseAccess(access, r.Scope, "oncall:manage", now) ||
		!now.Before(r.ExpiresAt) || r.ExpiresAt.After(access.ValidUntil) {
		return OfflineExercise{}, errOfflineExercise
	}
	return OfflineExercise{registration: r, creatorID: access.Principal.UserID, registeredAt: now.UTC()}, nil
}

func (e OfflineExercise) RecordPreflight(reviewer, recoveryOwner OfflineExerciseAccess, f OfflineExercisePreflight, now time.Time) (OfflineExercise, error) {
	r := e.registration
	if r.ID == "" || !e.preflightAt.IsZero() || !now.After(e.registeredAt) || !now.Before(r.ExpiresAt) ||
		!offlineExerciseAccess(reviewer, r.Scope, "oncall:manage", now) || !offlineExerciseAccess(recoveryOwner, r.Scope, "oncall:read", now) ||
		reviewer.Principal.UserID == e.creatorID || recoveryOwner.Principal.UserID != f.RecoveryOwnerID ||
		f.RecoveryOwnerID == e.creatorID || f.RecoveryOwnerID == reviewer.Principal.UserID ||
		!validOfflineChangeValue(f.AuditReceiptID) || !validOfflineChangeValue(f.RecoveryRecordID) || !f.AuditAcknowledged ||
		!f.RecoveryDueAt.After(now) || f.RecoveryDueAt.After(recoveryOwner.ValidUntil) {
		return e, errOfflineExercise
	}
	e.preflight, e.preflightAt, e.reviewerID = f, now.UTC(), reviewer.Principal.UserID
	e.preflightUntil = r.ExpiresAt
	if reviewer.ValidUntil.Before(e.preflightUntil) {
		e.preflightUntil = reviewer.ValidUntil
	}
	return e, nil
}

func offlineExerciseAccess(a OfflineExerciseAccess, scope OfflineExerciseScope, permission string, now time.Time) bool {
	p := a.Principal
	if now.IsZero() || !now.Before(a.ValidUntil) || a.Scope != scope || p == nil || p.Scopes == nil || p.UserID <= 0 ||
		p.ViaToken() || p.ServiceAccount || p.AuthMethod != "session" || p.MustChangePassword ||
		!validOfflineChangeValue(scope.Tenant) || !validOfflineChangeValue(scope.Environment) || !validOfflineChangeValue(scope.Service) ||
		scope.ClusterID <= 0 || !p.CanEnv(scope.Environment) {
		return false
	}
	if scope.Namespace == "" {
		return p.CanClusterWideIn(permission, scope.ClusterID)
	}
	return rbac.ValidNamespace(scope.Namespace) && p.CanIn(permission, scope.ClusterID, scope.Namespace)
}
