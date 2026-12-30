package approval

import (
	"errors"
	"strings"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const offlineClusterChangeTicketType = "cluster.change"

// OfflineChangeIntent identifies a synthetic operation, not an execution
// payload. The operation revision binds the intended parameters as a unit.
type OfflineChangeIntent struct {
	Environment, Namespace, TargetID, Operation, OperationRevision string
	ClusterID                                                      int64
}

// OfflineChangeFacts contains separately resolved synthetic facts. It must
// not be assembled from a user's request, a ticket payload, or external approval.
type OfflineChangeFacts struct {
	ObservedAt          time.Time
	Enabled             bool
	Applicant, Reviewer OfflineChangeSubject
	Target              OfflineChangeTarget
	Policy              *rbac.EnvPolicy
	Rule                OfflineChangeRule
	Window              OfflineChangeWindow
	Registration        OfflineChangeRegistration
	Audit               OfflineChangeAudit
}

type OfflineChangeSubject struct {
	Principal *rbac.Principal
	// Revision must change with identity, effective permissions or resolved scope.
	Revision string
}

type OfflineChangeTarget struct {
	Environment, Namespace, ID, Revision string
	ClusterID                            int64
}

type OfflineChangeRule struct {
	Revision, Operation, RequiredPermission, Mode string
	HardChecksPassed                              bool
	AdvisoryWouldBlock                            bool
}

type OfflineChangeWindow struct {
	ID, Revision, Environment string
	OpensAt, ClosesAt         time.Time
	FreezeStateKnown, Frozen  bool
}

type OfflineChangeRegistration struct {
	ID, Revision string
	TicketID     int64
	Intent       OfflineChangeIntent
	ValidUntil   time.Time
}

// OfflineChangeAudit is a simulated acknowledgement from a trusted audit
// fixture. A queued or failed entry is not an acknowledgement.
type OfflineChangeAudit struct {
	ReceiptID, ApprovalReceiptID, PolicyRevision, Phase, RegistrationID string
	TicketID, ActorID                                                   int64
	RecordedAt                                                          time.Time
	Persisted                                                           bool
}

// OfflineChangeApproval is a value snapshot, not an authorization token. It
// has no methods that submit, approve, or execute an existing ticket.
type OfflineChangeApproval struct {
	intent                              OfflineChangeIntent
	ticketID, applicantID, reviewerID   int64
	ticketType                          string
	ticketCreatedAt, approvedAt         time.Time
	applicantRevision, reviewerRevision string
	target                              OfflineChangeTarget
	policy                              rbac.EnvPolicy
	rule                                OfflineChangeRule
	window                              OfflineChangeWindow
	registration                        OfflineChangeRegistration
	audit                               OfflineChangeAudit
}

var (
	errOfflineChangeIdentity     = errors.New("offline production change identity or scope unavailable")
	errOfflineChangePolicy       = errors.New("offline production change policy unavailable or blocked")
	errOfflineChangeWindow       = errors.New("offline production change window unavailable or blocked")
	errOfflineChangeRegistration = errors.New("offline production change registration unavailable or expired")
	errOfflineChangeAudit        = errors.New("offline production change audit acknowledgement unavailable")
)

// CaptureOfflineChangeApproval evaluates an explicit Matrix review at the
// pending-ticket boundary without persisting a decision or invoking a handler.
func CaptureOfflineChangeApproval(ticket Ticket, intent OfflineChangeIntent, facts OfflineChangeFacts, now time.Time) (OfflineChangeApproval, error) {
	if ticket.Status != StatusPending || ticket.ApproverID != nil || ticket.DecidedAt != nil || ticket.ExecutedAt != nil {
		return OfflineChangeApproval{}, errOfflineChangeIdentity
	}
	if facts.Audit.ApprovalReceiptID != "" {
		return OfflineChangeApproval{}, errOfflineChangeAudit
	}
	snapshot, err := captureOfflineChangeFacts(ticket, intent, facts, now, OfflineChangeAuditApproval, facts.Reviewer.Principal)
	if err != nil {
		return OfflineChangeApproval{}, err
	}
	if err := CheckDecide(facts.Reviewer.Principal, &ticket, snapshot.policy.ApproverPermission); err != nil {
		return OfflineChangeApproval{}, errOfflineChangeIdentity
	}
	return snapshot, nil
}

func captureOfflineChangeFacts(ticket Ticket, intent OfflineChangeIntent, f OfflineChangeFacts, now time.Time, phase string, actor *rbac.Principal) (OfflineChangeApproval, error) {
	if !f.Enabled || now.IsZero() || !f.ObservedAt.Equal(now) {
		return OfflineChangeApproval{}, errOfflineChangePolicy
	}
	if ticket.ID <= 0 || ticket.Type != offlineClusterChangeTicketType || ticket.Env != intent.Environment ||
		ticket.CreatedAt.IsZero() || ticket.CreatedAt.After(now) || intent.ClusterID <= 0 ||
		!validOfflineChangeValue(intent.Environment) || !validOfflineChangeValue(intent.TargetID) ||
		!validOfflineChangeValue(intent.Operation) || !validOfflineChangeValue(intent.OperationRevision) ||
		(intent.Namespace != "" && !rbac.ValidNamespace(intent.Namespace)) {
		return OfflineChangeApproval{}, errOfflineChangeIdentity
	}
	applicant, reviewer := f.Applicant.Principal, f.Reviewer.Principal
	if !validOfflineChangeSubject(f.Applicant) || !validOfflineChangeSubject(f.Reviewer) ||
		applicant.UserID != ticket.ApplicantID || applicant.UserID == reviewer.UserID ||
		!applicant.CanEnv(intent.Environment) || !reviewer.CanEnv(intent.Environment) ||
		f.Target.Environment != intent.Environment || f.Target.ClusterID != intent.ClusterID ||
		f.Target.Namespace != intent.Namespace || f.Target.ID != intent.TargetID || !validOfflineChangeValue(f.Target.Revision) {
		return OfflineChangeApproval{}, errOfflineChangeIdentity
	}
	if f.Policy == nil || f.Policy.Env != intent.Environment || !f.Policy.RequireApproval || f.Policy.UpdatedAt.IsZero() ||
		f.Policy.UpdatedAt.After(now) || !concreteOfflinePermission(f.Policy.ApproverPermission) ||
		f.Rule.Operation != intent.Operation || !validOfflineChangeValue(f.Rule.Revision) || !concreteOfflinePermission(f.Rule.RequiredPermission) ||
		(f.Rule.Mode != "enforce" && f.Rule.Mode != "observe") || !f.Rule.HardChecksPassed ||
		(f.Rule.Mode == "enforce" && f.Rule.AdvisoryWouldBlock) {
		return OfflineChangeApproval{}, errOfflineChangePolicy
	}
	if !offlineChangeCan(applicant, intent, f.Rule.RequiredPermission) || !offlineChangeCan(reviewer, intent, f.Policy.ApproverPermission) {
		return OfflineChangeApproval{}, errOfflineChangeIdentity
	}
	w := f.Window
	if !validOfflineChangeValue(w.ID) || !validOfflineChangeValue(w.Revision) || w.Environment != intent.Environment ||
		!w.FreezeStateKnown || w.Frozen || w.OpensAt.IsZero() || w.ClosesAt.IsZero() || now.Before(w.OpensAt) || !now.Before(w.ClosesAt) {
		return OfflineChangeApproval{}, errOfflineChangeWindow
	}
	r := f.Registration
	if !validOfflineChangeValue(r.ID) || !validOfflineChangeValue(r.Revision) || r.TicketID != ticket.ID || r.Intent != intent || !now.Before(r.ValidUntil) {
		return OfflineChangeApproval{}, errOfflineChangeRegistration
	}
	a := f.Audit
	if !a.Persisted || !validOfflineChangeValue(a.ReceiptID) || !validOfflineChangeValue(a.PolicyRevision) ||
		a.Phase != phase || a.RegistrationID != r.ID || a.TicketID != ticket.ID || actor == nil || a.ActorID != actor.UserID || !a.RecordedAt.Equal(now) {
		return OfflineChangeApproval{}, errOfflineChangeAudit
	}
	return OfflineChangeApproval{
		intent: intent, ticketID: ticket.ID, applicantID: applicant.UserID, reviewerID: reviewer.UserID,
		ticketType: ticket.Type, ticketCreatedAt: ticket.CreatedAt.UTC(), approvedAt: now.UTC(),
		applicantRevision: f.Applicant.Revision, reviewerRevision: f.Reviewer.Revision,
		target: f.Target, policy: *f.Policy, rule: f.Rule, window: w, registration: r, audit: a,
	}, nil
}

func validOfflineChangeSubject(s OfflineChangeSubject) bool {
	p := s.Principal
	return p != nil && p.UserID > 0 && p.Scopes != nil && !p.MustChangePassword && validOfflineChangeValue(s.Revision)
}

func validOfflineChangeValue(v string) bool {
	return len(v) > 0 && len(v) <= 256 && strings.TrimSpace(v) == v && !strings.ContainsAny(v, "\x00\r\n\t")
}

func concreteOfflinePermission(perm string) bool {
	return !strings.Contains(perm, "*") && rbac.ValidCode(perm)
}

func offlineChangeCan(p *rbac.Principal, intent OfflineChangeIntent, permission string) bool {
	if intent.Namespace == "" {
		return p.CanClusterWideIn(permission, intent.ClusterID)
	}
	return p.CanIn(permission, intent.ClusterID, intent.Namespace)
}
