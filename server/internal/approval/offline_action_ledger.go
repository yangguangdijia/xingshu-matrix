package approval

import (
	"errors"
	"time"
)

const (
	OfflineActionAwaitingObservation = "awaiting_observation"
	OfflineActionUnknown             = "unknown"
	OfflineActionNeedsHuman          = "needs_human"
	OfflineActionConfirmedApplied    = "confirmed_applied"
	OfflineActionConfirmedNotApplied = "confirmed_not_applied"
	maxOfflineActionObservations     = 128
)

var errOfflineActionFact = errors.New("invalid or conflicting synthetic action observation")

// OfflineActionIdentity identifies one approved synthetic operation. It is not
// an idempotency key or an authorization to perform the operation.
type OfflineActionIdentity struct {
	ID                                               string
	Intent                                           OfflineChangeIntent
	TargetRevision, ApprovalRevision, PolicyRevision string
	TicketID                                         int64
}

// OfflineActionAttempt is an already observed synthetic attempt, not a request
// to send anything. One attempt is recorded per ledger in this offline slice.
type OfflineActionAttempt struct {
	ID, ActionID string
	StartedAt    time.Time
}

// OfflineActionObservation comes from trusted synthetic evidence. A transport
// timeout or local lease expiry belongs in Unknown, never ConfirmedNotApplied.
type OfflineActionObservation struct {
	ID, AuditReceiptID          string
	Action                      OfflineActionIdentity
	AttemptID                   string
	Outcome                     string
	ObservedAt                  time.Time
	VerifierID                  int64
	Independent, AuditPersisted bool
}

// OfflineActionLedger is a value snapshot. It has no dispatch or retry entry
// point, and its transitions do not imply anything about external idempotency.
type OfflineActionLedger struct {
	identity                OfflineActionIdentity
	approvedAt              time.Time
	applicantID, reviewerID int64
	attempt                 OfflineActionAttempt
	observations            []OfflineActionObservation
}

func NewOfflineActionLedger(actionID string, approved OfflineChangeApproval) (OfflineActionLedger, error) {
	if !validOfflineChangeValue(actionID) || approved.approvedAt.IsZero() || approved.ticketID <= 0 {
		return OfflineActionLedger{}, errOfflineActionFact
	}
	return OfflineActionLedger{identity: OfflineActionIdentity{
		ID: actionID, Intent: approved.intent, TicketID: approved.ticketID,
		TargetRevision: approved.target.Revision, ApprovalRevision: approved.audit.ReceiptID, PolicyRevision: approved.rule.Revision,
	}, approvedAt: approved.approvedAt, applicantID: approved.applicantID, reviewerID: approved.reviewerID}, nil
}

func (l OfflineActionLedger) Identity() OfflineActionIdentity { return l.identity }

func (l OfflineActionLedger) Attempt() (OfflineActionAttempt, bool) {
	return l.attempt, l.attempt.ID != ""
}

func (l OfflineActionLedger) RecordAttempt(attempt OfflineActionAttempt, now time.Time) (OfflineActionLedger, error) {
	if l.identity.ID == "" || l.attempt.ID != "" ||
		!validOfflineChangeValue(attempt.ID) || attempt.ActionID != l.identity.ID || attempt.ID == l.identity.ID ||
		!attempt.StartedAt.After(l.approvedAt) || attempt.StartedAt.After(now) {
		return l, errOfflineActionFact
	}
	l.attempt = attempt
	return l, nil
}

func (l OfflineActionLedger) Reconcile(o OfflineActionObservation, now time.Time) (OfflineActionLedger, error) {
	if l.attempt.ID == "" || o.Action != l.identity || o.AttemptID != l.attempt.ID || len(l.observations) >= maxOfflineActionObservations ||
		!validOfflineChangeValue(o.ID) || !validOfflineChangeValue(o.AuditReceiptID) || o.AuditReceiptID == l.identity.ApprovalRevision || !o.AuditPersisted ||
		o.ObservedAt.Before(l.attempt.StartedAt) || o.ObservedAt.After(now) {
		return l, errOfflineActionFact
	}
	status := l.Status()
	if status == OfflineActionConfirmedApplied || status == OfflineActionConfirmedNotApplied {
		return l, errOfflineActionFact
	}
	switch o.Outcome {
	case OfflineActionConfirmedApplied, OfflineActionConfirmedNotApplied:
		if !o.Independent || o.VerifierID <= 0 || o.VerifierID == l.applicantID || o.VerifierID == l.reviewerID {
			return l, errOfflineActionFact
		}
	case OfflineActionUnknown, OfflineActionNeedsHuman:
		if status == OfflineActionNeedsHuman && o.Outcome == OfflineActionUnknown {
			return l, errOfflineActionFact
		}
	default:
		return l, errOfflineActionFact
	}
	if len(l.observations) > 0 && !o.ObservedAt.After(l.observations[len(l.observations)-1].ObservedAt) {
		return l, errOfflineActionFact
	}
	for _, prior := range l.observations {
		if prior.ID == o.ID || prior.AuditReceiptID == o.AuditReceiptID {
			return l, errOfflineActionFact
		}
	}
	l.observations = append(append([]OfflineActionObservation(nil), l.observations...), o)
	return l, nil
}

func (l OfflineActionLedger) Status() string {
	if len(l.observations) > 0 {
		return l.observations[len(l.observations)-1].Outcome
	}
	return OfflineActionAwaitingObservation
}
