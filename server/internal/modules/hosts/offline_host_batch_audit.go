package hosts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

const (
	OfflineHostAuditConfirm  = "confirmed"
	OfflineHostAuditObserve  = "observed"
	OfflineHostResultPassed  = "passed"
	OfflineHostResultFailed  = "failed"
	OfflineHostResultUnknown = "unknown"
)

var errOfflineHostAudit = errors.New("synthetic batch confirmation, observation or audit unavailable")

// OfflineHostBatchReceipt represents an acknowledged synthetic audit record,
// not an authorization or an actual audit-store write.
type OfflineHostBatchReceipt struct {
	ID, Snapshot, Phase string
	Batch               int
	ActorID             int64
	RecordedAt          time.Time
	Acknowledged        bool
}

type OfflineHostObservation struct {
	Target  OfflineHostTarget
	Outcome string
}

type OfflineHostBatchRecord struct {
	Batch                     int
	Confirmation, Observation OfflineHostBatchReceipt
	Passed, Failed, Unknown   int
	Stopped                   bool
	Reason                    string
}

// OfflineHostBatchLedger tracks a simulation. A confirmation only allows an
// observation to be recorded; it cannot be converted into a host task.
type OfflineHostBatchLedger struct {
	plan     OfflineHostBatchPlan
	snapshot string
	records  []OfflineHostBatchRecord
}

func NewOfflineHostBatchLedger(plan OfflineHostBatchPlan) (OfflineHostBatchLedger, error) {
	if plan.BatchCount() == 0 {
		return OfflineHostBatchLedger{}, errOfflineHostAudit
	}
	snapshot, err := json.Marshal(struct {
		ID, Environment, ScopeRevision string
		PlannerID                      int64
		CreatedAt                      time.Time
		Policy                         OfflineHostBatchPolicy
		Targets                        []OfflineHostTarget
	}{plan.id, plan.environment, plan.scopeRevision, plan.plannerID, plan.createdAt, plan.policy, plan.targets})
	if err != nil {
		return OfflineHostBatchLedger{}, err
	}
	digest := sha256.Sum256(snapshot)
	return OfflineHostBatchLedger{plan: plan, snapshot: hex.EncodeToString(digest[:])}, nil
}

func (l OfflineHostBatchLedger) Snapshot() string { return l.snapshot }

func (l OfflineHostBatchLedger) Records() []OfflineHostBatchRecord { return slices.Clone(l.records) }

func (l OfflineHostBatchLedger) Confirm(planner, reviewer OfflineHostAccess, receipt OfflineHostBatchReceipt, now time.Time) (OfflineHostBatchLedger, error) {
	p := l.plan
	batch := len(l.records)
	if batch >= p.BatchCount() || !l.accepts(receipt, OfflineHostAuditConfirm, batch, now) ||
		!offlineHostCanPlan(planner) || !offlineHostCanPlan(reviewer) ||
		planner.Principal.UserID != p.plannerID || reviewer.Principal.UserID == p.plannerID ||
		reviewer.Principal.ViaToken() || reviewer.Principal.ServiceAccount || reviewer.Principal.AuthMethod != "session" ||
		!reviewer.Principal.Can("approval:approve") || receipt.ActorID != reviewer.Principal.UserID ||
		planner.Environment != p.environment || reviewer.Environment != p.environment || planner.ScopeRevision != p.scopeRevision {
		return l, errOfflineHostAudit
	}
	if batch > 0 {
		prev := l.records[batch-1]
		if prev.Stopped || prev.Observation.ID == "" || !receipt.RecordedAt.After(prev.Observation.RecordedAt) {
			return l, errOfflineHostAudit
		}
	} else if receipt.RecordedAt.Before(p.createdAt) {
		return l, errOfflineHostAudit
	}
	ids := make([]int64, len(p.targets))
	for i, target := range p.targets {
		ids[i] = target.HostID
	}
	for _, access := range []OfflineHostAccess{planner, reviewer} {
		current, err := snapshotOfflineHostTargets(access, ids)
		if err != nil || !slices.Equal(current, p.targets) {
			return l, errOfflineHostScope
		}
	}
	l.records = append(slices.Clone(l.records), OfflineHostBatchRecord{Batch: batch, Confirmation: receipt})
	return l, nil
}

func (l OfflineHostBatchLedger) Observe(reviewer OfflineHostAccess, receipt OfflineHostBatchReceipt, observed []OfflineHostObservation, now time.Time) (OfflineHostBatchLedger, error) {
	batch := len(l.records) - 1
	targets, ok := l.plan.Batch(batch)
	if !ok || len(observed) > len(targets) || !l.accepts(receipt, OfflineHostAuditObserve, batch, now) {
		return l, errOfflineHostAudit
	}
	record := l.records[batch]
	if record.Observation.ID != "" || !receipt.RecordedAt.After(record.Confirmation.RecordedAt) ||
		!offlineHostCanPlan(reviewer) || reviewer.Environment != l.plan.environment ||
		reviewer.Principal.UserID != record.Confirmation.ActorID || receipt.ActorID != record.Confirmation.ActorID ||
		reviewer.Principal.ViaToken() || reviewer.Principal.ServiceAccount || reviewer.Principal.AuthMethod != "session" ||
		!reviewer.Principal.Can("approval:approve") {
		return l, errOfflineHostAudit
	}
	pending := make(map[int64]OfflineHostTarget, len(targets))
	ids := make([]int64, 0, len(targets))
	for _, target := range targets {
		pending[target.HostID] = target
		ids = append(ids, target.HostID)
	}
	current, err := snapshotOfflineHostTargets(reviewer, ids)
	if err != nil || !slices.Equal(current, targets) {
		return l, errOfflineHostScope
	}
	for _, result := range observed {
		if target, exists := pending[result.Target.HostID]; !exists || target != result.Target {
			return l, errOfflineHostAudit
		}
		delete(pending, result.Target.HostID)
		switch result.Outcome {
		case OfflineHostResultPassed:
			record.Passed++
		case OfflineHostResultFailed:
			record.Failed++
		case OfflineHostResultUnknown:
			record.Unknown++
		default:
			return l, errOfflineHostAudit
		}
	}
	record.Unknown += len(pending)
	record.Observation = receipt
	switch {
	case record.Unknown > 0:
		record.Stopped, record.Reason = true, "outcome_requires_human"
	case record.Failed*100 > len(targets)*l.plan.policy.FailurePercent:
		record.Stopped, record.Reason = true, "failure_threshold_exceeded"
	}
	l.records = slices.Clone(l.records)
	l.records[batch] = record
	return l, nil
}

func (l OfflineHostBatchLedger) accepts(r OfflineHostBatchReceipt, phase string, batch int, now time.Time) bool {
	if l.snapshot == "" || !offlineHostValue(r.ID) || r.Snapshot != l.snapshot || r.Phase != phase || r.Batch != batch ||
		!r.Acknowledged || r.ActorID <= 0 || r.RecordedAt.IsZero() || r.RecordedAt.After(now) {
		return false
	}
	for _, prev := range l.records {
		if r.ID == prev.Confirmation.ID || r.ID == prev.Observation.ID {
			return false
		}
	}
	return true
}
