package approval

import (
	"errors"
	"time"
)

const (
	OfflineChangeAuditApproval    = "approval"
	OfflineChangeAuditPreDispatch = "pre_dispatch"
	maxOfflineChangeApprovalAge   = 15 * time.Minute
)

var errOfflineChangeExpired = errors.New("offline production change approval missing, stale or expired")

// OfflineChangeRecheck reports a simulation result, not a dispatch permit.
// A successful result only describes the supplied synthetic instant.
type OfflineChangeRecheck struct {
	AdvisoryWouldBlock bool
}

// RecheckOfflineChangeBeforeDispatch evaluates freshly resolved synthetic
// facts against a Matrix approval. It deliberately has no dispatch callback,
// side effect, retry state, or input for external approval to authorize a write.
func RecheckOfflineChangeBeforeDispatch(approved OfflineChangeApproval, ticket Ticket, intent OfflineChangeIntent, facts OfflineChangeFacts, now time.Time) (OfflineChangeRecheck, error) {
	if approved.approvedAt.IsZero() || !now.After(approved.approvedAt) || !now.Before(approved.approvedAt.Add(maxOfflineChangeApprovalAge)) {
		return OfflineChangeRecheck{}, errOfflineChangeExpired
	}
	if ticket.ID != approved.ticketID || ticket.Type != approved.ticketType || ticket.Status != StatusApproved ||
		ticket.ApplicantID != approved.applicantID || ticket.ApproverID == nil || *ticket.ApproverID != approved.reviewerID ||
		ticket.DecidedAt == nil || !ticket.DecidedAt.Equal(approved.approvedAt) || !ticket.CreatedAt.Equal(approved.ticketCreatedAt) ||
		!ticket.UpdatedAt.Equal(*ticket.DecidedAt) || ticket.ExecutedAt != nil || intent != approved.intent {
		return OfflineChangeRecheck{}, errOfflineChangeIdentity
	}
	current, err := captureOfflineChangeFacts(ticket, intent, facts, now, OfflineChangeAuditPreDispatch, facts.Applicant.Principal)
	if err != nil {
		return OfflineChangeRecheck{}, err
	}
	if current.reviewerID != approved.reviewerID || current.applicantRevision != approved.applicantRevision ||
		current.reviewerRevision != approved.reviewerRevision || current.target != approved.target {
		return OfflineChangeRecheck{}, errOfflineChangeIdentity
	}
	if current.policy.Name != approved.policy.Name || current.policy.ApproverPermission != approved.policy.ApproverPermission ||
		!current.policy.UpdatedAt.Equal(approved.policy.UpdatedAt) || current.rule != approved.rule {
		return OfflineChangeRecheck{}, errOfflineChangePolicy
	}
	if current.window.ID != approved.window.ID || current.window.Revision != approved.window.Revision ||
		!current.window.OpensAt.Equal(approved.window.OpensAt) || !current.window.ClosesAt.Equal(approved.window.ClosesAt) {
		return OfflineChangeRecheck{}, errOfflineChangeWindow
	}
	if current.registration.ID != approved.registration.ID || current.registration.Revision != approved.registration.Revision ||
		!current.registration.ValidUntil.Equal(approved.registration.ValidUntil) {
		return OfflineChangeRecheck{}, errOfflineChangeRegistration
	}
	if current.audit.PolicyRevision != approved.audit.PolicyRevision || current.audit.ReceiptID == approved.audit.ReceiptID ||
		current.audit.ApprovalReceiptID != approved.audit.ReceiptID {
		return OfflineChangeRecheck{}, errOfflineChangeAudit
	}
	return OfflineChangeRecheck{AdvisoryWouldBlock: current.rule.AdvisoryWouldBlock}, nil
}
