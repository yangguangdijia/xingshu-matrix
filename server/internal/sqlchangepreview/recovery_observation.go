package sqlchangepreview

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	RecoveryDrillUnknown      = "unknown"
	RecoveryDrillFailed       = "failed"
	RecoveryDrillVerified     = "verified"
	RecoveryDrillPending      = "pending"
	RecoveryDrillOverdue      = "overdue"
	RecoveryDrillVerifiedLate = "verified_late"
	maxRecoveryObservations   = 64
)

// CustomerRecoveryObservation holds already-reported simulation facts. An
// unknown result remains reviewable; it is not evidence of either outcome.
type CustomerRecoveryObservation struct {
	Scope                                                                            RecoveryRecordScope
	RecordID, SnapshotID, SnapshotRevision, IsolationEvidenceID, ReceiptID           uuid.UUID
	State                                                                            string
	ObservedAt, RestoreStartedAt, VerifiedAt, LossReferenceAt, ObservedRecoveryPoint time.Time
	IntegrityChecked, IntegrityPassed                                                bool
}

// CustomerCleanupObservation is a supplied attestation, not a cleanup request.
type CustomerCleanupObservation struct {
	Scope                                    RecoveryRecordScope
	RecordID, IsolationEvidenceID, ReceiptID uuid.UUID
	State                                    string
	ObservedAt                               time.Time
}

type CustomerRecoveryReport struct {
	RecordID                                            uuid.UUID
	RecoveryState, CleanupState, LastCleanupObservation string
	CleanupOwnerID                                      int64
	CleanupDueAt                                        time.Time
	CleanupOverdue                                      bool
	ObservedRTO, ObservedRPO                            *time.Duration
	Verified                                            bool
}

func (r CustomerRecoveryRecord) RecordObservation(ctx context.Context, access RecoveryRecordAccess, o CustomerRecoveryObservation, now time.Time) (CustomerRecoveryRecord, error) {
	b, i := r.registration.Backup, r.registration.Isolation
	if !r.canRead(ctx, access) || access.Reader.Subject == r.registrarID || o.Scope != b.Scope ||
		o.RecordID != r.registration.ID || o.SnapshotID != b.SnapshotID || o.SnapshotRevision != b.Revision || o.IsolationEvidenceID != i.EvidenceID ||
		len(r.observations) >= maxRecoveryObservations || !r.acceptsRecoveryReceipt(o.ReceiptID, o.ObservedAt, now) ||
		(len(r.cleanup) > 0 && r.cleanup[len(r.cleanup)-1].State == RecoveryDrillVerified &&
			(!o.RestoreStartedAt.Before(r.cleanup[len(r.cleanup)-1].ObservedAt) || o.VerifiedAt.After(r.cleanup[len(r.cleanup)-1].ObservedAt))) ||
		!recoveryRecordTime(o.RestoreStartedAt) || o.RestoreStartedAt.Before(r.registeredAt) || o.RestoreStartedAt.After(o.ObservedAt) ||
		!o.RestoreStartedAt.Before(i.ValidUntil) {
		return r, ErrRecoveryRecordUnavailable
	}
	if len(r.observations) > 0 {
		previous := r.observations[len(r.observations)-1]
		if previous.State != RecoveryDrillUnknown || !previous.RestoreStartedAt.Equal(o.RestoreStartedAt) {
			return r, ErrRecoveryRecordUnavailable
		}
	}
	switch o.State {
	case RecoveryDrillUnknown, RecoveryDrillFailed:
		if o.IntegrityPassed || (o.State == RecoveryDrillUnknown && o.IntegrityChecked) || !o.VerifiedAt.IsZero() ||
			!o.LossReferenceAt.IsZero() || !o.ObservedRecoveryPoint.IsZero() {
			return r, ErrRecoveryRecordUnavailable
		}
	case RecoveryDrillVerified:
		if !o.IntegrityChecked || !o.IntegrityPassed || !recoveryRecordTime(o.VerifiedAt) || o.VerifiedAt.Before(o.RestoreStartedAt) ||
			o.VerifiedAt.After(o.ObservedAt) || !o.VerifiedAt.Before(i.ValidUntil) || !recoveryRecordTime(o.LossReferenceAt) ||
			o.LossReferenceAt.After(o.RestoreStartedAt) || !o.ObservedRecoveryPoint.Equal(b.RecoveryPoint) ||
			!boundedRecoveryDuration(o.RestoreStartedAt, o.VerifiedAt) || !boundedRecoveryDuration(o.ObservedRecoveryPoint, o.LossReferenceAt) {
			return r, ErrRecoveryRecordUnavailable
		}
	default:
		return r, ErrRecoveryRecordUnavailable
	}
	r.observations = append(slices.Clone(r.observations), o)
	return r, nil
}

func (r CustomerRecoveryRecord) RecordCleanup(ctx context.Context, access RecoveryRecordAccess, o CustomerCleanupObservation, now time.Time) (CustomerRecoveryRecord, error) {
	a := r.registration
	if !r.canRead(ctx, access) || o.Scope != a.Backup.Scope || o.RecordID != a.ID || o.IsolationEvidenceID != a.Isolation.EvidenceID ||
		len(r.cleanup) >= maxRecoveryObservations || !r.acceptsRecoveryReceipt(o.ReceiptID, o.ObservedAt, now) ||
		(len(r.cleanup) > 0 && r.cleanup[len(r.cleanup)-1].State == RecoveryDrillVerified) {
		return r, ErrRecoveryRecordUnavailable
	}
	switch o.State {
	case RecoveryDrillUnknown, RecoveryDrillFailed:
		if access.Reader.Subject != a.CleanupOwnerID {
			return r, ErrRecoveryRecordUnavailable
		}
	case RecoveryDrillVerified:
		if access.Reader.Subject == a.CleanupOwnerID || access.Reader.Subject == r.registrarID {
			return r, ErrRecoveryRecordUnavailable
		}
	default:
		return r, ErrRecoveryRecordUnavailable
	}
	r.cleanup = append(slices.Clone(r.cleanup), o)
	return r, nil
}

func (r CustomerRecoveryRecord) Report(ctx context.Context, access RecoveryRecordAccess, now time.Time) (CustomerRecoveryReport, error) {
	if !r.canRead(ctx, access) || !recoveryRecordTime(now) || now.Before(r.lastRecoveryRecordAt()) {
		return CustomerRecoveryReport{}, ErrRecoveryRecordUnavailable
	}
	a := r.registration
	v := CustomerRecoveryReport{RecordID: a.ID, RecoveryState: RecoveryDrillUnknown, CleanupState: RecoveryDrillPending,
		CleanupOwnerID: a.CleanupOwnerID, CleanupDueAt: a.CleanupDueAt, CleanupOverdue: !now.Before(a.CleanupDueAt)}
	if len(r.observations) > 0 {
		o := r.observations[len(r.observations)-1]
		v.RecoveryState = o.State
		if o.State == RecoveryDrillVerified {
			rto, rpo := o.VerifiedAt.Sub(o.RestoreStartedAt), o.LossReferenceAt.Sub(o.ObservedRecoveryPoint)
			v.ObservedRTO, v.ObservedRPO = &rto, &rpo
		}
	}
	if len(r.cleanup) > 0 {
		o := r.cleanup[len(r.cleanup)-1]
		v.CleanupState, v.LastCleanupObservation = o.State, o.State
		if o.State == RecoveryDrillVerified {
			v.CleanupOverdue = !o.ObservedAt.Before(a.CleanupDueAt)
			if v.CleanupOverdue {
				v.CleanupState = RecoveryDrillVerifiedLate
			}
		}
	} else if v.CleanupOverdue {
		v.CleanupState = RecoveryDrillOverdue
	}
	v.Verified = v.RecoveryState == RecoveryDrillVerified && v.CleanupState == RecoveryDrillVerified
	if ctx.Err() != nil {
		return CustomerRecoveryReport{}, ErrRecoveryRecordUnavailable
	}
	return v, nil
}

func (r CustomerRecoveryRecord) acceptsRecoveryReceipt(id uuid.UUID, at, now time.Time) bool {
	return id != uuid.Nil && id != r.registration.Isolation.EvidenceID && recoveryRecordTime(at) && recoveryRecordTime(now) &&
		at.After(r.lastRecoveryRecordAt()) && !at.After(now) &&
		!slices.ContainsFunc(r.observations, func(o CustomerRecoveryObservation) bool { return o.ReceiptID == id }) &&
		!slices.ContainsFunc(r.cleanup, func(o CustomerCleanupObservation) bool { return o.ReceiptID == id })
}

func (r CustomerRecoveryRecord) lastRecoveryRecordAt() time.Time {
	at := r.registeredAt
	if len(r.observations) > 0 {
		at = r.observations[len(r.observations)-1].ObservedAt
	}
	if n := len(r.cleanup); n > 0 && r.cleanup[n-1].ObservedAt.After(at) {
		at = r.cleanup[n-1].ObservedAt
	}
	return at
}

func boundedRecoveryDuration(from, to time.Time) bool {
	return !to.Before(from) && from.Add(to.Sub(from)).Equal(to)
}
