package bastion

import (
	"context"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxOfflineBusEvents = 128

type OfflineRecordingState string

const (
	OfflineRecordingReady    OfflineRecordingState = "ready"
	OfflineRecordingFailed   OfflineRecordingState = "failed"
	OfflineRecordingNotFinal OfflineRecordingState = "not_final"
)

// OfflineRecordingFacts contain only current, separately authorized metadata
// and bounded control-bus observations already provided by the trusted host.
// Replica is an opaque synthetic label; any existing bus output is excluded.
type OfflineRecordingFacts struct {
	SyntheticOnly    bool
	Actor            OfflineBastionActor
	Session          OfflineBastionRef
	Scope            OfflineBastionScope
	Principal        *rbac.Principal
	MetadataRevision uint64
	CurrentAccess    OfflineCheck
	State            OfflineRecordingState
	FinalizedAt      time.Time
	CheckedAt        time.Time
	DurableAudit     OfflineCheck
	BusEvents        []OfflineBusEvent
}

type OfflineBusEvent struct {
	Session OfflineBastionRef
	Scope   OfflineBastionScope
	Replica uint16
	Kind    OfflineBusControl
}

type OfflineBusControl string

const (
	OfflineBusWatch OfflineBusControl = "watch"
	OfflineBusEnd   OfflineBusControl = "end"
	OfflineBusKill  OfflineBusControl = "kill"
)

// OfflineRecordingSource must bind the actor to context and resolve current
// access to the exact recording, including per-asset restrictions. It is not
// permitted to open recordings, obtain URLs or subscribe to the session bus.
type OfflineRecordingSource func(context.Context, OfflineBastionActor, OfflineBastionRef) (OfflineRecordingFacts, error)

// OfflineSessionPolicy consumes assertions, not the platform ticket store,
// bus connection, filesystem or storage credentials. It does not register a
// route and is not a substitute for runtime controls.
type OfflineSessionPolicy struct {
	admission OfflineAdmissionSource
	recording OfflineRecordingSource
}

func NewOfflineSessionPolicy(enabled bool, admission OfflineAdmissionSource, recording OfflineRecordingSource) (*OfflineSessionPolicy, error) {
	if !enabled || admission == nil || recording == nil {
		return nil, ErrOfflineSessionUnavailable
	}
	return &OfflineSessionPolicy{admission: admission, recording: recording}, nil
}

type OfflineAuditSummary struct {
	MetadataRevision      uint64                `json:"metadata_revision"`
	RecordingState        OfflineRecordingState `json:"recording_state"`
	DurableAuditConfirmed bool                  `json:"durable_audit_confirmed"`
	ControlObservations   int                   `json:"control_observations"`
	ObservedReplicas      int                   `json:"observed_replicas"`
	WatchObserved         bool                  `json:"watch_observed"`
	EndObserved           bool                  `json:"end_observed"`
	KillRequestObserved   bool                  `json:"kill_request_observed"`
}

// RecordingAudit returns a point-in-time description, never a download grant.
// Each retrieval reloads the current permission and checks eligibility before
// summarizing notifications. They do not prove a kill, recording, or durable audit.
func (s *OfflineSessionPolicy) RecordingAudit(ctx context.Context, actor OfflineBastionActor, ref OfflineBastionRef) (OfflineAuditSummary, error) {
	if s == nil || s.recording == nil || ctx.Err() != nil || !validOfflineRef(actor, ref) {
		return OfflineAuditSummary{}, ErrOfflineSessionUnavailable
	}
	v, err := s.recording(ctx, actor, ref)
	if err != nil || ctx.Err() != nil || !v.SyntheticOnly || v.Actor != actor || v.Session != ref ||
		v.MetadataRevision == 0 || v.CheckedAt.IsZero() || !offlineBastionCan(actor, v.Scope, v.Principal, PermAudit) ||
		v.CurrentAccess != OfflineConfirmed || v.DurableAudit != OfflineConfirmed || len(v.BusEvents) > maxOfflineBusEvents {
		return OfflineAuditSummary{}, ErrOfflineSessionUnavailable
	}
	switch v.State {
	case OfflineRecordingReady:
		if v.FinalizedAt.IsZero() || v.FinalizedAt.After(v.CheckedAt) {
			return OfflineAuditSummary{}, ErrOfflineSessionUnavailable
		}
	case OfflineRecordingFailed, OfflineRecordingNotFinal:
	default:
		return OfflineAuditSummary{}, ErrOfflineSessionUnavailable
	}
	out := OfflineAuditSummary{MetadataRevision: v.MetadataRevision, RecordingState: v.State, DurableAuditConfirmed: true}
	type eventKey struct {
		replica uint16
		kind    OfflineBusControl
	}
	replicas := make(map[uint16]struct{})
	seen := make(map[eventKey]struct{})
	for _, event := range v.BusEvents {
		if event.Session != ref || event.Scope != v.Scope || event.Replica == 0 {
			continue
		}
		switch event.Kind {
		case OfflineBusWatch:
			out.WatchObserved = true
		case OfflineBusEnd:
			out.EndObserved = true
		case OfflineBusKill:
			out.KillRequestObserved = true
		default:
			continue
		}
		key := eventKey{event.Replica, event.Kind}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		replicas[event.Replica] = struct{}{}
	}
	out.ControlObservations, out.ObservedReplicas = len(seen), len(replicas)
	return out, nil
}
