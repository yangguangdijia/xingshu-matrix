package cluster

import (
	"context"
	"maps"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// ScaleVerificationTarget pins one approved plan and one cluster to exact revisions.
// TenantID is an explicit tenant identifier, not a cluster name or environment.
type ScaleVerificationTarget struct {
	TenantID          string
	ClusterID         int64
	ClusterGeneration int64
	PlanID            int64
	PlanGeneration    int64
}

type ScaleVerificationBaseline struct {
	CapturedAt time.Time
	Complete   bool
	NodeUIDs   []types.UID
}

// ScaleVerificationSnapshot contains server-owned facts for one actor and target.
// AuthorizationGeneration must change on any relevant authorization change,
// including revoke and regrant. Target generations must not be reused.
type ScaleVerificationSnapshot struct {
	Target                  ScaleVerificationTarget
	ActorID                 int64
	Authorized              bool
	AuthorizationGeneration int64
	Approved                bool
	ApprovedAt              time.Time
	ExpectedNodeUIDs        []types.UID
	Baseline                ScaleVerificationBaseline
	Health                  ClusterHealthStatus
}

// ScaleVerificationSnapshotSource provides a coherent, current server-side view
// of explicit authorization, plan approval, immutable baseline and recorded
// health for the target's current cluster generation. It must not use a caller's
// asserted scope or contact the cluster to refresh health.
type ScaleVerificationSnapshotSource interface {
	CurrentScaleVerification(ctx context.Context, actorID int64, target ScaleVerificationTarget) (ScaleVerificationSnapshot, error)
}

type ScaleVerificationNodeObservation struct {
	UID   types.UID
	Ready bool
}

type ScaleVerificationObservation struct {
	Target     ScaleVerificationTarget
	ObservedAt time.Time
	Complete   bool
	Nodes      []ScaleVerificationNodeObservation
}

// ScaleVerificationObservationSource supplies only offline synthetic observations.
// ObservedAt is when the observation was captured, not when it was retrieved.
type ScaleVerificationObservationSource interface {
	ReadSyntheticScaleObservation(ctx context.Context, target ScaleVerificationTarget) (ScaleVerificationObservation, error)
}

type ScaleVerificationStatus string

const (
	ScaleVerificationPending            ScaleVerificationStatus = "pending_verification"
	ScaleVerificationExpectedNodesReady ScaleVerificationStatus = "expected_nodes_ready"
)

type ScaleVerificationService struct {
	snapshots         ScaleVerificationSnapshotSource
	observations      ScaleVerificationObservationSource
	maxHealthAge      time.Duration
	maxObservationAge time.Duration
}

// NewScaleVerificationService installs no default source. An absent source or
// nonpositive freshness budget leaves verification pending.
func NewScaleVerificationService(snapshots ScaleVerificationSnapshotSource, observations ScaleVerificationObservationSource,
	maxHealthAge, maxObservationAge time.Duration) *ScaleVerificationService {
	return &ScaleVerificationService{
		snapshots: snapshots, observations: observations,
		maxHealthAge: maxHealthAge, maxObservationAge: maxObservationAge,
	}
}

// Verify returns only whether the evidence proves readiness for the expected
// node UIDs. It does not establish that an external join operation succeeded.
func (s *ScaleVerificationService) Verify(ctx context.Context, target ScaleVerificationTarget) ScaleVerificationStatus {
	if s == nil || s.snapshots == nil || s.observations == nil || s.maxHealthAge <= 0 || s.maxObservationAge <= 0 ||
		!target.valid() || ctx.Err() != nil {
		return ScaleVerificationPending
	}
	actor := rbac.FromContext(ctx)
	if actor == nil || actor.UserID <= 0 {
		return ScaleVerificationPending
	}
	actorID := actor.UserID

	before, err := s.snapshots.CurrentScaleVerification(ctx, actorID, target)
	if err != nil || !before.matches(actorID, target) {
		return ScaleVerificationPending
	}
	plan, ok := before.verificationPlan()
	if !ok || ctx.Err() != nil || !before.trusted(time.Now(), s.maxHealthAge) {
		return ScaleVerificationPending
	}

	observation, err := s.observations.ReadSyntheticScaleObservation(ctx, target)
	observedAt := observation.ObservedAt
	ready := err == nil && observation.Target == target && plan.provesReadiness(observation)
	if ctx.Err() != nil {
		return ScaleVerificationPending
	}

	after, err := s.snapshots.CurrentScaleVerification(ctx, actorID, target)
	if err != nil || !after.matches(actorID, target) || after.AuthorizationGeneration != before.AuthorizationGeneration {
		return ScaleVerificationPending
	}
	currentPlan, ok := after.verificationPlan()
	if !ok || !plan.equal(currentPlan) {
		return ScaleVerificationPending
	}
	now := time.Now()
	if ctx.Err() != nil || !after.trusted(now, s.maxHealthAge) || !ready || !freshScaleVerificationTime(observedAt, now, s.maxObservationAge) {
		return ScaleVerificationPending
	}
	return ScaleVerificationExpectedNodesReady
}

func (t ScaleVerificationTarget) valid() bool {
	return scaleVerificationIdentifier(t.TenantID) && t.ClusterID > 0 && t.ClusterGeneration > 0 &&
		t.PlanID > 0 && t.PlanGeneration > 0
}

func (s ScaleVerificationSnapshot) matches(actorID int64, target ScaleVerificationTarget) bool {
	return s.Target == target && s.ActorID == actorID && s.Authorized && s.AuthorizationGeneration > 0 &&
		s.Approved && s.Health.ClusterID == target.ClusterID
}

func (s ScaleVerificationSnapshot) trusted(now time.Time, maxHealthAge time.Duration) bool {
	// Trusted uses a recorded age; check the timestamp too so time spent in
	// verification cannot make an expired success count as fresh.
	return !s.ApprovedAt.After(now) && s.Health.SuccessAge >= 0 && s.Health.Trusted(maxHealthAge) &&
		freshScaleVerificationTime(*s.Health.LastSuccessAt, now, maxHealthAge)
}

func freshScaleVerificationTime(at, now time.Time, maxAge time.Duration) bool {
	return !at.IsZero() && !at.After(now) && now.Sub(at) <= maxAge
}

type scaleVerificationPlan struct {
	approvedAt time.Time
	baselineAt time.Time
	expected   map[types.UID]struct{}
	baseline   map[types.UID]struct{}
}

func (s ScaleVerificationSnapshot) verificationPlan() (scaleVerificationPlan, bool) {
	if !s.Baseline.Complete || s.Baseline.CapturedAt.IsZero() || s.ApprovedAt.IsZero() ||
		s.Baseline.CapturedAt.After(s.ApprovedAt) || len(s.ExpectedNodeUIDs) == 0 {
		return scaleVerificationPlan{}, false
	}
	baseline, ok := scaleVerificationUIDSet(s.Baseline.NodeUIDs)
	if !ok {
		return scaleVerificationPlan{}, false
	}
	expected, ok := scaleVerificationUIDSet(s.ExpectedNodeUIDs)
	if !ok {
		return scaleVerificationPlan{}, false
	}
	for uid := range expected {
		if _, existed := baseline[uid]; existed {
			return scaleVerificationPlan{}, false
		}
	}
	return scaleVerificationPlan{
		approvedAt: s.ApprovedAt, baselineAt: s.Baseline.CapturedAt,
		expected: expected, baseline: baseline,
	}, true
}

func (p scaleVerificationPlan) equal(other scaleVerificationPlan) bool {
	return p.approvedAt.Equal(other.approvedAt) && p.baselineAt.Equal(other.baselineAt) &&
		maps.Equal(p.expected, other.expected) && maps.Equal(p.baseline, other.baseline)
}

func (p scaleVerificationPlan) provesReadiness(observation ScaleVerificationObservation) bool {
	if !observation.Complete || observation.ObservedAt.Before(p.approvedAt) || !observation.ObservedAt.After(p.baselineAt) {
		return false
	}
	seen := make(map[types.UID]bool, len(observation.Nodes))
	for _, node := range observation.Nodes {
		if !scaleVerificationIdentifier(string(node.UID)) {
			return false
		}
		if _, exists := seen[node.UID]; exists {
			return false
		}
		seen[node.UID] = node.Ready
	}
	for uid := range p.expected {
		if !seen[uid] {
			return false
		}
	}
	return true
}

func scaleVerificationUIDSet(uids []types.UID) (map[types.UID]struct{}, bool) {
	set := make(map[types.UID]struct{}, len(uids))
	for _, uid := range uids {
		if !scaleVerificationIdentifier(string(uid)) {
			return nil, false
		}
		if _, exists := set[uid]; exists {
			return nil, false
		}
		set[uid] = struct{}{}
	}
	return set, true
}

func scaleVerificationIdentifier(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}
