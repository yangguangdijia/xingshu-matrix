package crypto

import (
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	maxOfflineRotationBatchRows        = 1000
	maxOfflineRotationBatchesPerColumn = 512
)

type OfflineRewrapBatch struct {
	InventoryRevision                 uuid.UUID
	Old, Replacement                  ExternalKeyReference
	Column                            EncryptedColumnRef
	Sequence                          uint32 // starts at one for each column
	Rewrapped, AlreadyCurrent, Failed uint32
	Final                             bool // fixture confirms no further batches for this column
	ObservedAt                        time.Time
}

type OfflineColumnRotationProgress struct {
	Column                            EncryptedColumnRef
	Batches                           uint32
	Rewrapped, AlreadyCurrent, Failed uint64
	Final                             bool
	LastObservedAt                    time.Time
}

// OfflineRotation records reported fixture outcomes only. No crypto operation
// is called, no ciphertext is retained, and no approval to retire is issued.
type OfflineRotation struct {
	inventory        OfflineKeyInventory
	old, replacement ExternalKeyReference
	progress         []OfflineColumnRotationProgress
}

func NewOfflineRotation(i OfflineKeyInventory, old, replacement ExternalKeyReference) (OfflineRotation, error) {
	if !offlineOpaqueID(i.revision) || !offlineOpaqueID(old.id) || !offlineOpaqueID(replacement.id) || old == replacement {
		return OfflineRotation{}, ErrOfflineRotationEvidence
	}
	p := make([]OfflineColumnRotationProgress, 0, len(i.bindings))
	for _, b := range i.bindings {
		if b.Key == old {
			p = append(p, OfflineColumnRotationProgress{Column: b.Column})
		}
	}
	if len(p) == 0 {
		return OfflineRotation{}, ErrOfflineRotationEvidence
	}
	return OfflineRotation{inventory: i, old: old, replacement: replacement, progress: p}, nil
}

func (r OfflineRotation) Record(batch OfflineRewrapBatch) (OfflineRotation, error) {
	if r.inventory.revision == uuid.Nil || batch.InventoryRevision != r.inventory.revision || batch.Old != r.old || batch.Replacement != r.replacement {
		return r, ErrOfflineRotationEvidence
	}
	n := uint64(batch.Rewrapped) + uint64(batch.AlreadyCurrent) + uint64(batch.Failed)
	if n > maxOfflineRotationBatchRows || (n == 0 && !batch.Final) {
		return r, ErrOfflineRotationEvidence
	}
	idx := slices.IndexFunc(r.progress, func(p OfflineColumnRotationProgress) bool { return p.Column == batch.Column })
	if idx < 0 {
		return r, ErrOfflineRotationEvidence
	}
	p := r.progress[idx]
	if p.Final || p.Batches >= maxOfflineRotationBatchesPerColumn || batch.Sequence != p.Batches+1 || !batch.ObservedAt.After(p.LastObservedAt) {
		return r, ErrOfflineRotationEvidence
	}
	p.Batches++
	p.Rewrapped += uint64(batch.Rewrapped)
	p.AlreadyCurrent += uint64(batch.AlreadyCurrent)
	p.Failed += uint64(batch.Failed)
	p.Final, p.LastObservedAt = batch.Final, batch.ObservedAt.UTC()
	r.progress = slices.Clone(r.progress)
	r.progress[idx] = p
	return r, nil
}

func (r OfflineRotation) Progress() []OfflineColumnRotationProgress { return slices.Clone(r.progress) }

// OfflineRetirementEvidence is a distinct, current synthetic census after the
// final batches. OutsideRegistryChecked covers copies this allowlist cannot
// assess, including nested payloads, legacy envelopes and backup references.
type OfflineRetirementEvidence struct {
	RotationInventoryRevision uuid.UUID
	CensusID                  uuid.UUID
	ObservedAt                time.Time
	Old                       ExternalKeyReference
	Columns                   []OfflineRetirementColumn
	OutsideRegistryChecked    bool
	OutsideRegistryReferences uint64
}

type OfflineRetirementColumn struct {
	Column              EncryptedColumnRef
	Complete            bool
	RemainingReferences uint64
}

type OfflineRetirementCheck struct {
	SyntheticPreconditionsMet bool
	Blockers                  []string
}

// CheckRetirement evaluates a supplied fixture, not actual key availability.
// Passing this check cannot authorize or perform a real retirement.
func (r OfflineRotation) CheckRetirement(e OfflineRetirementEvidence) OfflineRetirementCheck {
	out := OfflineRetirementCheck{}
	if r.inventory.revision == uuid.Nil || len(r.progress) == 0 || e.RotationInventoryRevision != r.inventory.revision ||
		!offlineOpaqueID(e.CensusID) || e.CensusID == r.inventory.revision || e.ObservedAt.IsZero() || e.Old != r.old ||
		slices.ContainsFunc(r.progress, func(p OfflineColumnRotationProgress) bool { return !e.ObservedAt.After(p.LastObservedAt) }) {
		out.Blockers = append(out.Blockers, "census_unavailable")
		return out
	}
	if slices.ContainsFunc(r.progress, func(p OfflineColumnRotationProgress) bool { return !p.Final }) {
		out.Blockers = append(out.Blockers, "rotation_incomplete")
	}
	if slices.ContainsFunc(r.progress, func(p OfflineColumnRotationProgress) bool { return p.Failed > 0 }) {
		out.Blockers = append(out.Blockers, "rewrap_failed")
	}
	var seen [len(offlineEncryptedColumns)]bool
	incomplete, hasReferences := len(e.Columns) != len(seen), false
	if len(e.Columns) <= len(seen) {
		for _, c := range e.Columns {
			hasReferences = hasReferences || c.RemainingReferences > 0
			idx := offlineColumnIndex(c.Column)
			if idx < 0 || seen[idx] || !c.Complete {
				incomplete = true
				continue
			}
			seen[idx] = true
		}
	}
	if incomplete || !e.OutsideRegistryChecked {
		out.Blockers = append(out.Blockers, "census_incomplete")
	}
	if hasReferences || e.OutsideRegistryReferences > 0 {
		out.Blockers = append(out.Blockers, "references_remain")
	}
	out.SyntheticPreconditionsMet = len(out.Blockers) == 0
	return out
}
