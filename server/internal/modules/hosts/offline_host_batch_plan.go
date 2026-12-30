package hosts

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxOfflineHostPlanTargets = 2000

var (
	errOfflineHostScope  = errors.New("synthetic host selection or scope unavailable")
	errOfflineHostPolicy = errors.New("invalid synthetic host batch policy")
)

// OfflineHostTarget is a versioned reference supplied by a trusted synthetic
// inventory. It deliberately carries no host address or connection details.
type OfflineHostTarget struct {
	HostID                int64
	Environment, Revision string
}

// OfflineHostAccess is a fresh, trusted selection boundary, not request data.
// The caller supplies only currently visible and authorized synthetic references.
type OfflineHostAccess struct {
	Principal                  *rbac.Principal
	Environment, ScopeRevision string
	Targets                    []OfflineHostTarget
}

type OfflineHostBatchPolicy struct {
	Size, Percent  int // exactly one; percent rounds up from the frozen selection
	FailurePercent int // stop when a completed batch exceeds this rate
}

type OfflineHostPlanRequest struct {
	ID      string
	HostIDs []int64
	Policy  OfflineHostBatchPolicy
}

type OfflineHostBatchPlan struct {
	id, environment, scopeRevision string
	plannerID                      int64
	createdAt                      time.Time
	policy                         OfflineHostBatchPolicy
	batchSize                      int
	targets                        []OfflineHostTarget
}

func PlanOfflineHostBatches(access OfflineHostAccess, req OfflineHostPlanRequest, now time.Time) (OfflineHostBatchPlan, error) {
	if !offlineHostCanPlan(access) || !offlineHostValue(req.ID) || now.IsZero() ||
		len(req.HostIDs) == 0 || len(req.HostIDs) > maxOfflineHostPlanTargets {
		return OfflineHostBatchPlan{}, errOfflineHostScope
	}
	p := req.Policy
	if (p.Size == 0) == (p.Percent == 0) || p.Size < 0 || p.Size > maxBatchHosts ||
		p.Percent < 0 || p.Percent > 100 || p.FailurePercent < 0 || p.FailurePercent > 100 {
		return OfflineHostBatchPlan{}, errOfflineHostPolicy
	}
	size := p.Size
	if p.Percent > 0 {
		size = (len(req.HostIDs)*p.Percent + 99) / 100
	}
	if size > maxBatchHosts {
		return OfflineHostBatchPlan{}, errOfflineHostPolicy
	}
	targets, err := snapshotOfflineHostTargets(access, req.HostIDs)
	if err != nil {
		return OfflineHostBatchPlan{}, err
	}
	return OfflineHostBatchPlan{id: req.ID, environment: access.Environment, scopeRevision: access.ScopeRevision,
		plannerID: access.Principal.UserID, createdAt: now.UTC(), policy: p, batchSize: size, targets: targets}, nil
}

func (p OfflineHostBatchPlan) BatchCount() int {
	if p.batchSize <= 0 {
		return 0
	}
	return (len(p.targets) + p.batchSize - 1) / p.batchSize
}

// Batch returns an independent copy of one zero-based batch.
func (p OfflineHostBatchPlan) Batch(index int) ([]OfflineHostTarget, bool) {
	if index < 0 || index >= p.BatchCount() {
		return nil, false
	}
	start := index * p.batchSize
	return slices.Clone(p.targets[start:min(start+p.batchSize, len(p.targets))]), true
}

func snapshotOfflineHostTargets(access OfflineHostAccess, ids []int64) ([]OfflineHostTarget, error) {
	byID := make(map[int64]OfflineHostTarget, len(ids))
	for _, id := range ids {
		if _, exists := byID[id]; id <= 0 || exists {
			return nil, errOfflineHostScope
		}
		byID[id] = OfflineHostTarget{}
	}
	for _, target := range access.Targets {
		previous, wanted := byID[target.HostID]
		if !wanted || target.Environment != access.Environment {
			continue
		}
		if previous.HostID != 0 || !offlineHostValue(target.Revision) {
			return nil, errOfflineHostScope
		}
		byID[target.HostID] = target
	}
	out := make([]OfflineHostTarget, 0, len(byID))
	for _, target := range byID {
		if target.HostID == 0 {
			return nil, errOfflineHostScope
		}
		out = append(out, target)
	}
	slices.SortFunc(out, func(a, b OfflineHostTarget) int { return cmp.Compare(a.HostID, b.HostID) })
	return out, nil
}

func offlineHostCanPlan(access OfflineHostAccess) bool {
	p := access.Principal
	return p != nil && p.UserID > 0 && p.Scopes != nil && !p.Restricted() && !p.MustChangePassword &&
		offlineHostValue(access.Environment) && offlineHostValue(access.ScopeRevision) && p.CanEnv(access.Environment) && p.Can(permRead)
}

func offlineHostValue(s string) bool {
	return len(s) > 0 && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n\t")
}
