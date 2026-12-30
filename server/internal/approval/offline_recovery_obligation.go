package approval

import (
	"errors"
	"time"
)

const (
	OfflineRecoveryPending          = "pending"
	OfflineRecoveryUnknown          = "unknown"
	OfflineRecoveryFailed           = "failed"
	OfflineRecoveryVerified         = "verified"
	OfflineRecoveryVerifiedLate     = "verified_late"
	OfflineRecoveryOverdue          = "overdue"
	OfflineRecoveryAuditUnavailable = "audit_unavailable"
	maxOfflineRecoveryObservations  = 128
)

var errOfflineRecoveryFact = errors.New("invalid or conflicting synthetic recovery observation")

// OfflineRecoveryRegistration is a trusted simulation record. The owner is
// accountable for follow-up; this value does not grant recovery permissions.
type OfflineRecoveryRegistration struct {
	ID, AuditReceiptID  string
	Action              OfflineActionIdentity
	OwnerID             int64
	RegisteredAt, DueAt time.Time
	AuditPersisted      bool
}

type OfflineRecoveryObservation struct {
	ID, AuditReceiptID, RegistrationID string
	Action                             OfflineActionIdentity
	Outcome                            string
	ObservedAt                         time.Time
	VerifierID                         int64
	Independent, AuditPersisted        bool
}

// OfflineRecoveryObligation is independent of the production write switch and
// the original attempt's outcome. It tracks evidence, not recovery operations.
type OfflineRecoveryObligation struct {
	registration            OfflineRecoveryRegistration
	applicantID, reviewerID int64
	observations            []OfflineRecoveryObservation
}

type OfflineRecoveryView struct {
	RegistrationID      string
	OwnerID             int64
	DueAt               time.Time
	Status, LastOutcome string
	Overdue             bool
}

func NewOfflineRecoveryObligation(l OfflineActionLedger, r OfflineRecoveryRegistration, now time.Time) (OfflineRecoveryObligation, error) {
	if l.identity.ID == "" || r.Action != l.identity || !validOfflineChangeValue(r.ID) ||
		!validOfflineChangeValue(r.AuditReceiptID) || r.AuditReceiptID == l.identity.ApprovalRevision ||
		!r.AuditPersisted || r.OwnerID <= 0 || r.RegisteredAt.Before(l.approvedAt) ||
		r.RegisteredAt.After(now) || !r.RegisteredAt.Before(r.DueAt) {
		return OfflineRecoveryObligation{}, errOfflineRecoveryFact
	}
	return OfflineRecoveryObligation{registration: r, applicantID: l.applicantID, reviewerID: l.reviewerID}, nil
}

func (o OfflineRecoveryObligation) Observe(e OfflineRecoveryObservation, now time.Time) (OfflineRecoveryObligation, error) {
	r := o.registration
	if r.ID == "" || e.RegistrationID != r.ID || e.Action != r.Action ||
		len(o.observations) >= maxOfflineRecoveryObservations ||
		!validOfflineChangeValue(e.ID) || !validOfflineChangeValue(e.AuditReceiptID) ||
		e.AuditReceiptID == r.AuditReceiptID || e.AuditReceiptID == r.Action.ApprovalRevision || !e.AuditPersisted ||
		!e.ObservedAt.After(r.RegisteredAt) || e.ObservedAt.After(now) {
		return o, errOfflineRecoveryFact
	}
	if prior, ok := o.latest(); ok && (!e.ObservedAt.After(prior.ObservedAt) || prior.Outcome == OfflineRecoveryVerified) {
		return o, errOfflineRecoveryFact
	}
	switch e.Outcome {
	case OfflineRecoveryUnknown, OfflineRecoveryFailed:
	case OfflineRecoveryVerified:
		if !e.Independent || e.VerifierID <= 0 || e.VerifierID == r.OwnerID || e.VerifierID == o.applicantID || e.VerifierID == o.reviewerID {
			return o, errOfflineRecoveryFact
		}
	default:
		return o, errOfflineRecoveryFact
	}
	for _, prior := range o.observations {
		if prior.ID == e.ID || prior.AuditReceiptID == e.AuditReceiptID {
			return o, errOfflineRecoveryFact
		}
	}
	o.observations = append(append([]OfflineRecoveryObservation(nil), o.observations...), e)
	return o, nil
}

// View retains the last audited outcome separately from live tracking status.
// A late verification or unavailable audit must not look like timely recovery.
func (o OfflineRecoveryObligation) View(now time.Time, auditAvailable bool) (OfflineRecoveryView, error) {
	r := o.registration
	last, hasLast := o.latest()
	if r.ID == "" || now.Before(r.RegisteredAt) || (hasLast && now.Before(last.ObservedAt)) {
		return OfflineRecoveryView{}, errOfflineRecoveryFact
	}
	return offlineRecoveryView(r.ID, r.OwnerID, r.DueAt, last.Outcome, last.ObservedAt, now, auditAvailable), nil
}

func offlineRecoveryView(id string, ownerID int64, dueAt time.Time, outcome string, observedAt, now time.Time, auditAvailable bool) OfflineRecoveryView {
	view := OfflineRecoveryView{RegistrationID: id, OwnerID: ownerID, DueAt: dueAt,
		Status: OfflineRecoveryPending, Overdue: !now.Before(dueAt)}
	if outcome != "" {
		view.Status, view.LastOutcome = outcome, outcome
		if outcome == OfflineRecoveryVerified {
			view.Overdue = !observedAt.Before(dueAt)
			if view.Overdue {
				view.Status = OfflineRecoveryVerifiedLate
			}
		}
	}
	if !auditAvailable {
		view.Status = OfflineRecoveryAuditUnavailable
	} else if outcome == "" && view.Overdue {
		view.Status = OfflineRecoveryOverdue
	}
	return view
}

func (o OfflineRecoveryObligation) latest() (OfflineRecoveryObservation, bool) {
	if len(o.observations) == 0 {
		return OfflineRecoveryObservation{}, false
	}
	return o.observations[len(o.observations)-1], true
}
