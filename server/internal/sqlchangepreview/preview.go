package sqlchangepreview

import (
	"context"
	"errors"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var ErrUnavailable = errors.New("offline SQL change preview unavailable")

type Reader struct{ Tenant, Subject int64 }
type Ref struct{ Tenant, ID int64 }

type Recoverability string

const (
	RecoveryUnknown          Recoverability = "unknown"
	RecoveryUnavailable      Recoverability = "unavailable"
	RecoveryEvidenceReported Recoverability = "recovery_evidence_reported"
)

// Snapshot resolves the exact object and approval scope for one synthetic
// dossier. A trusted source must bind the subject to ctx, authorize the exact
// ref and ticket-preview purpose, and attest the bound target and facts from a
// coherent current policy view. There is no client-supplied target or SQL.
type Snapshot struct {
	Reader                           Reader
	Ref                              Ref
	SyntheticOnly                    bool
	Scope                            approval.OfflineCalendarScope
	Principal                        *rbac.Principal
	MetadataRevision, PolicyRevision uint64
	Facts                            Facts
	Recoverability                   Recoverability
}

type Source func(context.Context, Reader, Ref) (Snapshot, error)
type Service struct{ source Source }

func New(enabled bool, source Source) (*Service, error) {
	if !enabled || source == nil {
		return nil, ErrUnavailable
	}
	return &Service{source: source}, nil
}

type ManualStep string

const (
	VerifyCurrentScope      ManualStep = "verify_current_scope"
	ConfirmImpact           ManualStep = "confirm_impact_and_affected_scope"
	ConfirmRecoveryEvidence ManualStep = "confirm_recovery_evidence"
	PlanIndependentRecovery ManualStep = "plan_independent_recovery"
	ReviewWithDatabaseOwner ManualStep = "review_with_database_owner"
	ConfirmPostChangeChecks ManualStep = "confirm_post_change_checks"
)

type TicketPreview struct {
	Category             string    `json:"category"`
	MetadataRevision     uint64    `json:"metadata_revision"`
	PolicyRevision       uint64    `json:"policy_revision"`
	Engine               Engine    `json:"engine"`
	Operation            Operation `json:"operation"`
	EstimatedRows        *int      `json:"estimated_rows,omitempty"`
	ManualReviewRequired bool      `json:"manual_review_required"`
}

type RollbackPreview struct {
	Evidence           Recoverability `json:"evidence"`
	Steps              []ManualStep   `json:"steps"`
	RollbackGuaranteed bool           `json:"rollback_guaranteed"`
}

type Preview struct {
	Decision Decision         `json:"decision"`
	Ticket   *TicketPreview   `json:"ticket,omitempty"`
	Rollback *RollbackPreview `json:"rollback,omitempty"`
}

// Preview is advisory. It does not register a change, submit a ticket, infer
// rollback feasibility, or bypass freeze, approval, execution or recovery gates.
func (s *Service) Preview(ctx context.Context, who Reader, ref Ref) (Preview, error) {
	if s == nil || s.source == nil || who.Tenant <= 0 || who.Subject <= 0 || ref.Tenant != who.Tenant || ref.ID <= 0 || ctx.Err() != nil {
		return Preview{}, ErrUnavailable
	}
	v, err := s.source(ctx, who, ref)
	if err != nil || ctx.Err() != nil || v.Reader != who || v.Ref != ref || !v.SyntheticOnly || v.MetadataRevision == 0 || v.PolicyRevision == 0 || !mayPreview(v.Principal, who, v.Scope) {
		return Preview{}, ErrUnavailable
	}
	facts := v.Facts
	if facts.RowEstimate != nil {
		estimate := *facts.RowEstimate
		facts.RowEstimate = &estimate
	}
	d := assess(facts)
	response := Preview{Decision: d}
	if d.Disposition != ManualChangeReview {
		return response, nil
	}
	response.Ticket = &TicketPreview{Category: "db", MetadataRevision: v.MetadataRevision, PolicyRevision: v.PolicyRevision,
		Engine: facts.Engine, Operation: facts.Operation, ManualReviewRequired: true}
	switch facts.Operation {
	case Insert, Update, Delete, Merge:
		response.Ticket.EstimatedRows = facts.RowEstimate
	}
	evidence := v.Recoverability
	if evidence != RecoveryEvidenceReported && evidence != RecoveryUnavailable {
		evidence = RecoveryUnknown
	}
	steps := []ManualStep{VerifyCurrentScope, ConfirmImpact, ConfirmRecoveryEvidence}
	if evidence != RecoveryEvidenceReported || d.Risk == RiskHigh {
		steps = append(steps, PlanIndependentRecovery)
	}
	response.Rollback = &RollbackPreview{Evidence: evidence, Steps: append(steps, ReviewWithDatabaseOwner, ConfirmPostChangeChecks)}
	return response, nil
}

func mayPreview(p *rbac.Principal, who Reader, scope approval.OfflineCalendarScope) bool {
	return p != nil && p.UserID == who.Subject && p.Scopes != nil && !p.MustChangePassword && !p.ServiceAccount && !p.ViaToken() &&
		scope.Environment != "" && scope.Environment != "*" && scope.ClusterID > 0 && rbac.ValidNamespace(scope.Namespace) &&
		p.CanEnv(scope.Environment) && p.CanIn("cluster:read", scope.ClusterID, scope.Namespace) &&
		p.CanIn("namespace:read", scope.ClusterID, scope.Namespace)
}
