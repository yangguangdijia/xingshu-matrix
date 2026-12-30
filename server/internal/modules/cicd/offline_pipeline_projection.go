package cicd

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxOfflinePipelineStages = 64
const maxOfflineMatrixCells = 256

type OfflinePipelineFixture struct {
	Scope      OfflineCanaryScope
	ObservedAt time.Time
	// Run and RunStage retain the existing read-side contracts. Their text,
	// credentials, job handles and log fields are never projected.
	Run          *Run
	Matrix       []OfflinePipelineCell
	LogRetention *OfflinePipelineRetention
}

type OfflinePipelineCell struct {
	StageIndex int
	Index      int // fixture-local cell index within this stage and scope
	Scope      OfflineCanaryScope
	Status     string
}

type OfflinePipelineRetention struct {
	ExpiresAt   time.Time
	LogsPresent bool
}

type OfflinePipelineView struct {
	PreviewOnly                     bool
	Freshness, Status, LogRetention string
	Stages                          []OfflinePipelineStage
}

type OfflinePipelineStage struct {
	Index        int
	Name, Status string
	Matrix       OfflineMatrixCounts
}

type OfflineMatrixCounts struct {
	Total, Pending, Running, Succeeded, Failed, Cancelled, Unknown int
}

// ProjectOfflinePipeline has no scheduler or log access. A hidden matrix cell
// is removed before validation and counting, and its omission is not reported.
func ProjectOfflinePipeline(a OfflineDeliveryAccess, clock OfflineDeliveryClock, s OfflineCanaryScope, in OfflinePipelineFixture) (OfflinePipelineView, error) {
	if err := authorizeOfflineDelivery(a, s); err != nil {
		return OfflinePipelineView{}, err
	}
	if in.Scope != s {
		return OfflinePipelineView{}, errOfflineDeliveryUnavailable
	}
	if !clock.valid() {
		return OfflinePipelineView{}, errors.New("invalid offline pipeline snapshot clock")
	}
	out := OfflinePipelineView{PreviewOnly: true, Freshness: "missing", Status: "unknown", LogRetention: "unknown", Stages: []OfflinePipelineStage{}}
	if in.Run == nil {
		return out, nil
	}
	out.Freshness = clock.freshness(in.ObservedAt)
	if out.Freshness != "fresh" {
		return out, nil
	}
	if in.Run.ID <= 0 || in.Run.PipelineID <= 0 || in.Run.AppID <= 0 || in.Run.CreatedAt.IsZero() || in.Run.CreatedAt.After(in.ObservedAt) || len(in.Run.Stages) > maxOfflinePipelineStages {
		return OfflinePipelineView{}, errors.New("invalid offline pipeline snapshot")
	}
	out.Status = offlinePipelineStatus(in.Run.Status, false)
	byIndex := make(map[int]int, len(in.Run.Stages))
	for _, stage := range in.Run.Stages {
		if stage == nil || stage.Idx < 0 || stage.Idx >= maxOfflinePipelineStages || len(stage.Name) > 40 || !rbac.ValidNamespace(stage.Name) {
			return OfflinePipelineView{}, errors.New("invalid pipeline stage")
		}
		if _, ok := byIndex[stage.Idx]; ok {
			return OfflinePipelineView{}, errors.New("duplicate pipeline stage")
		}
		byIndex[stage.Idx] = len(out.Stages)
		out.Stages = append(out.Stages, OfflinePipelineStage{Index: stage.Idx, Name: stage.Name, Status: offlinePipelineStatus(stage.Status, true)})
	}
	visible := 0
	seen := make(map[[2]int]bool)
	for _, cell := range in.Matrix {
		if cell.Scope != s {
			continue
		}
		visible++
		pos, ok := byIndex[cell.StageIndex]
		key := [2]int{cell.StageIndex, cell.Index}
		if !ok || cell.Index < 0 || cell.Index >= maxOfflineMatrixCells || seen[key] || visible > maxOfflineMatrixCells {
			return OfflinePipelineView{}, errors.New("invalid or duplicate visible pipeline matrix cell")
		}
		seen[key] = true
		counts := &out.Stages[pos].Matrix
		counts.Total++
		switch cell.Status {
		case "pending", "queued":
			counts.Pending++
		case "running":
			counts.Running++
		case "succeeded":
			counts.Succeeded++
		case "failed":
			counts.Failed++
		case "cancelled":
			counts.Cancelled++
		default:
			counts.Unknown++
		}
	}
	slices.SortFunc(out.Stages, func(a, b OfflinePipelineStage) int { return cmp.Compare(a.Index, b.Index) })
	if r := in.LogRetention; r != nil && !r.ExpiresAt.IsZero() {
		switch {
		case r.ExpiresAt.Before(in.Run.CreatedAt):
			return OfflinePipelineView{}, errors.New("invalid offline log retention evidence")
		case !clock.At.Before(r.ExpiresAt):
			out.LogRetention = "expired"
		case r.LogsPresent:
			out.LogRetention = "retained"
		default:
			out.LogRetention = "missing"
		}
	}
	return out, nil
}

func offlinePipelineStatus(s string, stage bool) string {
	switch s {
	case "running", "succeeded", "failed", "cancelled":
		return s
	case "queued", "cancelling":
		if !stage {
			return s
		}
	case "pending", "awaiting_approval", "approved", "rejected", "skipped":
		if stage {
			return s
		}
	}
	return "unknown"
}
