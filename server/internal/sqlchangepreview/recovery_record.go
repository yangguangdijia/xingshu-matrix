package sqlchangepreview

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const CustomerDatabaseBackup = "customer_database"

var ErrRecoveryRecordUnavailable = errors.New("offline customer recovery record or scope unavailable")

type RecoveryRecordScope struct {
	Tenant     int64
	Project    approval.OfflineCalendarScope
	DatabaseID uuid.UUID
	Engine     Engine
}

// RecoveryRecordAccess is a trusted, current synthetic fixture projection.
// It attests exact database access separately from platform RBAC.
type RecoveryRecordAccess struct {
	Reader        Reader
	Principal     *rbac.Principal
	Scope         RecoveryRecordScope
	SyntheticOnly bool
}

// CustomerBackupMetadata contains only opaque references and times, never
// credentials, paths, connection parameters or actual backup contents.
type CustomerBackupMetadata struct {
	Scope                     RecoveryRecordScope
	AssetKind                 string
	SnapshotID, Revision      uuid.UUID
	CapturedAt, RecoveryPoint time.Time
}

// RecoveryIsolationEvidence records supplied simulation conditions. It does
// not select a host, allocate a database or authorize a restore.
type RecoveryIsolationEvidence struct {
	Scope                                    RecoveryRecordScope
	SnapshotID, SnapshotRevision, EvidenceID uuid.UUID
	VerifiedAt, ValidUntil                   time.Time
	Isolated, NoProductionAccess             bool
}

type CustomerRecoveryRegistration struct {
	ID             uuid.UUID
	Backup         CustomerBackupMetadata
	Isolation      RecoveryIsolationEvidence
	CleanupOwnerID int64
	CleanupDueAt   time.Time
}

type CustomerRecoveryRecord struct {
	registration CustomerRecoveryRegistration
	registeredAt time.Time
	registrarID  int64
	observations []CustomerRecoveryObservation
	cleanup      []CustomerCleanupObservation
}

func RegisterCustomerRecovery(ctx context.Context, access, cleanupOwner RecoveryRecordAccess, req CustomerRecoveryRegistration, now time.Time) (CustomerRecoveryRecord, error) {
	b, i := req.Backup, req.Isolation
	if !mayReadRecoveryRecord(ctx, access, b.Scope) || !mayResolveRecoveryRecord(cleanupOwner, b.Scope) ||
		req.CleanupOwnerID <= 0 || req.CleanupOwnerID != cleanupOwner.Reader.Subject || req.ID == uuid.Nil ||
		b.AssetKind != CustomerDatabaseBackup || b.SnapshotID == uuid.Nil || b.Revision == uuid.Nil ||
		!recoveryRecordTime(b.RecoveryPoint) || !recoveryRecordTime(b.CapturedAt) || b.RecoveryPoint.After(b.CapturedAt) ||
		i.Scope != b.Scope || i.SnapshotID != b.SnapshotID || i.SnapshotRevision != b.Revision || i.EvidenceID == uuid.Nil ||
		!i.Isolated || !i.NoProductionAccess || !recoveryRecordTime(i.VerifiedAt) || i.VerifiedAt.Before(b.CapturedAt) ||
		!recoveryRecordTime(now) || i.VerifiedAt.After(now) || !recoveryRecordTime(i.ValidUntil) || !now.Before(i.ValidUntil) ||
		!recoveryRecordTime(req.CleanupDueAt) || !req.CleanupDueAt.After(now) || ctx.Err() != nil {
		return CustomerRecoveryRecord{}, ErrRecoveryRecordUnavailable
	}
	return CustomerRecoveryRecord{registration: req, registeredAt: now.UTC(), registrarID: access.Reader.Subject}, nil
}

func (r CustomerRecoveryRecord) Registration(ctx context.Context, access RecoveryRecordAccess) (CustomerRecoveryRegistration, error) {
	if !r.canRead(ctx, access) {
		return CustomerRecoveryRegistration{}, ErrRecoveryRecordUnavailable
	}
	return r.registration, nil
}

func (r CustomerRecoveryRecord) canRead(ctx context.Context, access RecoveryRecordAccess) bool {
	return r.registration.ID != uuid.Nil && mayReadRecoveryRecord(ctx, access, r.registration.Backup.Scope)
}

func mayReadRecoveryRecord(ctx context.Context, a RecoveryRecordAccess, scope RecoveryRecordScope) bool {
	return ctx.Err() == nil && mayResolveRecoveryRecord(a, scope) && mayPreview(rbac.FromContext(ctx), a.Reader, scope.Project)
}

func mayResolveRecoveryRecord(a RecoveryRecordAccess, scope RecoveryRecordScope) bool {
	return a.SyntheticOnly && a.Scope == scope && scope.Tenant > 0 && scope.Tenant == a.Reader.Tenant && a.Reader.Subject > 0 &&
		scope.DatabaseID != uuid.Nil && (scope.Engine == MySQL || scope.Engine == PostgreSQL) && mayPreview(a.Principal, a.Reader, scope.Project)
}

func recoveryRecordTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999
}
