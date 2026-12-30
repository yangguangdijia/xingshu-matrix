package cicd

import (
	"fmt"
	"strings"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const offlineGatewayV1 = "gateway.networking.k8s.io/v1"

type OfflineCanaryScope struct {
	Environment, Namespace string
	ClusterID              int64
}

type OfflineCanaryService struct {
	Namespace, Name string
	Port            int
	Weight          int
}

// OfflineCanaryWorkload describes a replica floor and an absolute PDB.
// Fractional PDB values and selector inference are outside this preview.
type OfflineCanaryWorkload struct {
	Desired, Ready int
	HPAEnabled     bool
	HPAMin, HPAMax int
	PDBMode        string // empty, min_available or max_unavailable
	PDBCount       int
}

type OfflineCanaryDeclaration struct {
	Scope                                                             OfflineCanaryScope
	APIVersion                                                        string
	RouteName, RouteRevision, GatewayNamespace, GatewayName, Listener string
	TargetRevision                                                    string
	DeclaredRuleCount, RuleIndex                                      int
	Accepted, ResolvedRefs                                            bool
	Stable, Canary                                                    OfflineCanaryService
	StableWorkload, CanaryWorkload                                    OfflineCanaryWorkload
}

type OfflineCanaryDeclarationReview struct {
	Compatible bool
	Reasons    []string
}

func validCanaryScope(s OfflineCanaryScope) bool {
	return s.Environment != "" && s.Environment != "*" && len(s.Environment) <= 64 && strings.TrimSpace(s.Environment) == s.Environment && !strings.ContainsAny(s.Environment, "\x00\r\n\t") && s.ClusterID > 0 && rbac.ValidNamespace(s.Namespace)
}

func validCanaryRevision(s string) bool {
	return len(s) > 0 && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n\t")
}

func canReviewCanary(p *rbac.Principal, s OfflineCanaryScope) bool {
	return p != nil && p.UserID > 0 && p.Scopes != nil && !p.MustChangePassword && p.CanEnv(s.Environment) && p.CanIn("cicd:deploy", s.ClusterID, s.Namespace)
}

// ReviewOfflineCanaryDeclaration validates a narrow two-backend HTTPRoute
// projection. Gateway/Service references must be local; cross-namespace grants
// and controller behavior cannot be established from this input.
func ReviewOfflineCanaryDeclaration(p *rbac.Principal, d OfflineCanaryDeclaration) OfflineCanaryDeclarationReview {
	if !validCanaryScope(d.Scope) || !canReviewCanary(p, d.Scope) {
		return OfflineCanaryDeclarationReview{Reasons: []string{"scope_unavailable"}}
	}
	out := OfflineCanaryDeclarationReview{Reasons: []string{}}
	add := func(reason string) { out.Reasons = append(out.Reasons, reason) }
	if d.APIVersion != offlineGatewayV1 || !rbac.ValidNamespace(d.RouteName) || !validCanaryRevision(d.RouteRevision) || !validCanaryRevision(d.TargetRevision) ||
		d.GatewayNamespace != d.Scope.Namespace || !rbac.ValidNamespace(d.GatewayName) || !rbac.ValidNamespace(d.Listener) ||
		d.DeclaredRuleCount < 1 || d.DeclaredRuleCount > 16 || d.RuleIndex < 0 || d.RuleIndex >= d.DeclaredRuleCount {
		add("unsupported_route_or_gateway_reference")
	}
	if !d.Accepted || !d.ResolvedRefs {
		add("route_status_not_established")
	}
	validBackend := func(b OfflineCanaryService) bool {
		return b.Namespace == d.Scope.Namespace && rbac.ValidNamespace(b.Name) && b.Port >= 1 && b.Port <= 65535 && b.Weight >= 0 && b.Weight <= 100
	}
	if !validBackend(d.Stable) || !validBackend(d.Canary) || d.Stable.Name == d.Canary.Name || d.Stable.Weight+d.Canary.Weight != 100 || d.Stable.Weight == 0 {
		add("invalid_or_unsupported_backend_weights")
	}
	if !validCanaryWorkload(d.StableWorkload, d.Stable.Weight > 0) {
		add("stable_workload_budget_incompatible")
	}
	if !validCanaryWorkload(d.CanaryWorkload, d.Canary.Weight > 0) {
		add("canary_workload_budget_incompatible")
	}
	out.Compatible = len(out.Reasons) == 0
	return out
}

func validCanaryWorkload(w OfflineCanaryWorkload, weighted bool) bool {
	if w.Desired < 0 || w.Desired > 10000 || w.Ready < 0 || w.Ready > w.Desired {
		return false
	}
	floor := w.Desired
	if w.HPAEnabled {
		if w.HPAMin < 1 || w.HPAMax > 10000 || w.HPAMax < w.HPAMin || w.Desired < w.HPAMin || w.Desired > w.HPAMax {
			return false
		}
		floor = w.HPAMin
	} else if w.HPAMin != 0 || w.HPAMax != 0 {
		return false
	}
	if weighted && (floor < 1 || w.Ready < 1) {
		return false
	}
	switch w.PDBMode {
	case "":
		return w.PDBCount == 0
	case "min_available":
		return w.PDBCount >= 1 && w.PDBCount < floor && w.Ready >= w.PDBCount
	case "max_unavailable":
		return w.PDBCount >= 1 && w.PDBCount < floor && w.Ready >= floor-w.PDBCount
	default:
		return false
	}
}

// OfflineCanaryApproval binds the exact reviewed declaration and metric policy
// to an immutable synthetic Matrix approval. It is not authorization to act.
type OfflineCanaryApproval struct {
	change         approval.OfflineChangeApproval
	declaration    OfflineCanaryDeclaration
	policy         OfflineCanaryPolicy
	registrationID string
	intent         approval.OfflineChangeIntent
	at             time.Time
}

func canaryIntentMatches(d OfflineCanaryDeclaration, i approval.OfflineChangeIntent, f approval.OfflineChangeFacts) bool {
	return i.Operation == "network_configuration_apply" && f.Rule.RequiredPermission == "network:write" && i.Environment == d.Scope.Environment && i.ClusterID == d.Scope.ClusterID && i.Namespace == d.Scope.Namespace &&
		i.TargetID == d.RouteName && i.OperationRevision == d.RouteRevision && f.Target.Revision == d.TargetRevision
}

func CaptureOfflineCanaryApproval(ledger *approval.OfflineChangeLedger, id string, d OfflineCanaryDeclaration, policy OfflineCanaryPolicy, ticket approval.Ticket, intent approval.OfflineChangeIntent, facts approval.OfflineChangeFacts, at time.Time) (OfflineCanaryApproval, error) {
	if ledger == nil || !canaryIntentMatches(d, intent, facts) || !ReviewOfflineCanaryDeclaration(facts.Applicant.Principal, d).Compatible || !validOfflineCanaryPolicy(policy) {
		return OfflineCanaryApproval{}, fmt.Errorf("offline canary declaration, policy or scope not eligible for review")
	}
	approved, err := ledger.CaptureApproval(id, ticket, intent, facts, at)
	if err != nil {
		return OfflineCanaryApproval{}, err
	}
	return OfflineCanaryApproval{change: approved, declaration: d, policy: policy, registrationID: id, intent: intent, at: at.UTC()}, nil
}
