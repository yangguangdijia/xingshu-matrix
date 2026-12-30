package cicd

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxDeliverySnapshotAge = 24 * time.Hour

var errOfflineDeliveryUnavailable = errors.New("offline delivery scope unavailable")

// OfflineDeliveryAccess binds fixture scopes from an independent resolver. The
// application controller namespace and project never confer target access.
type OfflineDeliveryAccess struct {
	Principal *rbac.Principal
	Visible   []OfflineCanaryScope
}

type OfflineDeliveryClock struct {
	At     time.Time
	MaxAge time.Duration
}

func authorizeOfflineDelivery(a OfflineDeliveryAccess, s OfflineCanaryScope) error {
	p := a.Principal
	if !validCanaryScope(s) || p == nil || p.UserID <= 0 || p.Scopes == nil || p.MustChangePassword || !p.CanEnv(s.Environment) || !p.CanIn("cicd:read", s.ClusterID, s.Namespace) || len(a.Visible) > 4096 {
		return errOfflineDeliveryUnavailable
	}
	for _, v := range a.Visible {
		if v == s {
			return nil
		}
	}
	return errOfflineDeliveryUnavailable
}

func (c OfflineDeliveryClock) valid() bool {
	return !c.At.IsZero() && c.MaxAge >= time.Second && c.MaxAge <= maxDeliverySnapshotAge
}

func (c OfflineDeliveryClock) freshness(at time.Time) string {
	switch {
	case at.IsZero():
		return "missing"
	case at.After(c.At):
		return "invalid"
	case c.At.Sub(at) > c.MaxAge:
		return "stale"
	default:
		return "fresh"
	}
}

// OfflineGitOpsFixture contains only supplied local evidence. ArgoCDJSON is
// a single Application in the repository's existing detail response shape.
// Rollout is a synthetic status projection, not an assumed CRD wire format.
type OfflineGitOpsFixture struct {
	Scope                                       OfflineCanaryScope
	ArgoObservedAt, RolloutObservedAt           time.Time
	ArgoCDJSON                                  []byte
	ArgoApplication, ArgoNamespace, ArgoProject string // expected fixture identity
	Rollout                                     *OfflineRolloutFixture
}

type OfflineRolloutFixture struct {
	Generation, ObservedGeneration int64
	Health                         string // healthy, progressing, degraded or paused
}

type OfflineGitOpsView struct {
	PreviewOnly bool
	ArgoCD      OfflineGitOpsState
	Rollout     OfflineGitOpsState
}

type OfflineGitOpsState struct {
	Freshness, Sync, Health, Drift string
}

func unknownGitOpsState(freshness string) OfflineGitOpsState {
	return OfflineGitOpsState{Freshness: freshness, Sync: "unknown", Health: "unknown", Drift: "unknown"}
}

// ProjectOfflineGitOps never authorizes use of the Argo controller namespace
// as a target. The caller binds both identities to the same fixture separately.
func ProjectOfflineGitOps(a OfflineDeliveryAccess, clock OfflineDeliveryClock, s OfflineCanaryScope, in OfflineGitOpsFixture) (OfflineGitOpsView, error) {
	if err := authorizeOfflineDelivery(a, s); err != nil {
		return OfflineGitOpsView{}, err
	}
	if in.Scope != s {
		return OfflineGitOpsView{}, errOfflineDeliveryUnavailable
	}
	if !clock.valid() || len(in.ArgoCDJSON) > 256<<10 {
		return OfflineGitOpsView{}, errors.New("invalid offline GitOps snapshot budget")
	}
	out := OfflineGitOpsView{PreviewOnly: true, ArgoCD: unknownGitOpsState("missing"), Rollout: unknownGitOpsState("missing")}
	if len(in.ArgoCDJSON) > 0 {
		out.ArgoCD = unknownGitOpsState(clock.freshness(in.ArgoObservedAt))
		if out.ArgoCD.Freshness == "fresh" {
			state, err := projectArgoCDFixture(in)
			if err != nil {
				return OfflineGitOpsView{}, err
			}
			out.ArgoCD = state
		}
	}
	if r := in.Rollout; r != nil {
		out.Rollout = unknownGitOpsState(clock.freshness(in.RolloutObservedAt))
		if out.Rollout.Freshness == "fresh" {
			switch {
			case r.Generation <= 0 || r.ObservedGeneration < 0 || r.ObservedGeneration > r.Generation:
				out.Rollout.Freshness = "invalid"
			case r.ObservedGeneration == 0:
				out.Rollout.Freshness = "missing"
			case r.ObservedGeneration < r.Generation:
				out.Rollout.Freshness = "stale"
			default:
				switch r.Health {
				case "healthy", "progressing", "degraded", "paused":
					out.Rollout.Health = r.Health
				}
			}
		}
	}
	return out, nil
}

func projectArgoCDFixture(in OfflineGitOpsFixture) (OfflineGitOpsState, error) {
	if !rbac.ValidNamespace(in.ArgoApplication) || !rbac.ValidNamespace(in.ArgoNamespace) || !rbac.ValidNamespace(in.ArgoProject) {
		return OfflineGitOpsState{}, errors.New("invalid offline Argo CD fixture identity")
	}
	var application argoApplication
	if err := json.Unmarshal(in.ArgoCDJSON, &application); err != nil {
		return OfflineGitOpsState{}, errors.New("invalid offline Argo CD application")
	}
	if application.Metadata.Name != in.ArgoApplication || application.Metadata.Namespace != in.ArgoNamespace || application.projectName() != in.ArgoProject {
		return OfflineGitOpsState{}, errOfflineDeliveryUnavailable
	}
	out := unknownGitOpsState("fresh")
	switch application.Status.Sync.Status {
	case "Synced":
		out.Sync, out.Drift = "synced", "not_reported"
	case "OutOfSync":
		out.Sync, out.Drift = "out_of_sync", "reported"
	}
	switch application.Status.Health.Status {
	case "Healthy":
		out.Health = "healthy"
	case "Progressing":
		out.Health = "progressing"
	case "Degraded":
		out.Health = "degraded"
	case "Suspended":
		out.Health = "suspended"
	case "Missing":
		out.Health = "missing"
	}
	return out, nil
}
