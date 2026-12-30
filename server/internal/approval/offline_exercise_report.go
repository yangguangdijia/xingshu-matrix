package approval

import (
	"slices"
	"time"
)

const (
	maxOfflineExerciseObservations    = 128
	maxOfflineExerciseRecoveryRecords = 128
)

// OfflineExerciseFact is an already-given synthetic observation, not an
// instruction, a causal inference, or a production incident event.
type OfflineExerciseFact struct {
	Origin, ExerciseID, Revision, AuditReceiptID string
	Scope                                        OfflineExerciseScope
	Outcome                                      string
	AuditAcknowledged                            bool
}

type OfflineExerciseEvent struct {
	At                            time.Time
	Kind, Outcome, AuditReceiptID string
	RecorderID                    int64
}

type OfflineExerciseReport struct {
	Origin, ExerciseID, Revision, ScenarioRef, State string
	Scope                                            OfflineExerciseScope
	AsOf, PreflightUntil                             time.Time
	Events                                           []OfflineExerciseEvent
	Recovery                                         *OfflineRecoveryView
}

func (e OfflineExercise) RecordObservation(recorder OfflineExerciseAccess, f OfflineExerciseFact, now time.Time) (OfflineExercise, error) {
	if e.stopped || e.preflightAt.IsZero() || len(e.events) >= maxOfflineExerciseObservations || !now.Before(e.preflightUntil) || !e.acceptsFact(recorder, f, "oncall:manage", now) {
		return e, errOfflineExercise
	}
	switch f.Outcome {
	case "normal", "degraded", "unknown":
		return e.appendEvent("synthetic_observation", f, recorder.Principal.UserID, now), nil
	default:
		return e, errOfflineExercise
	}
}

// RecordStop records a human decision without requesting or triggering work.
func (e OfflineExercise) RecordStop(recorder OfflineExerciseAccess, f OfflineExerciseFact, now time.Time) (OfflineExercise, error) {
	if e.stopped || e.preflightAt.IsZero() || !e.acceptsFact(recorder, f, "oncall:manage", now) || f.Outcome != "manual_stop" {
		return e, errOfflineExercise
	}
	e.stopped = true
	return e.appendEvent("stop", f, recorder.Principal.UserID, now), nil
}

func (e OfflineExercise) RecordRecovery(recorder OfflineExerciseAccess, f OfflineExerciseFact, now time.Time) (OfflineExercise, error) {
	if e.preflightAt.IsZero() || !e.acceptsFact(recorder, f, "oncall:read", now) ||
		(!e.stopped && now.Before(e.preflightUntil)) || e.recoveryCount >= maxOfflineExerciseRecoveryRecords || e.recovery.Outcome == OfflineRecoveryVerified {
		return e, errOfflineExercise
	}
	id := recorder.Principal.UserID
	switch f.Outcome {
	case OfflineRecoveryFailed, OfflineRecoveryUnknown:
		if id != e.preflight.RecoveryOwnerID {
			return e, errOfflineExercise
		}
	case OfflineRecoveryVerified:
		if id == e.preflight.RecoveryOwnerID || id == e.creatorID || id == e.reviewerID || !recorder.Principal.Can("oncall:manage") {
			return e, errOfflineExercise
		}
	default:
		return e, errOfflineExercise
	}
	e = e.appendEvent("recovery_record", f, id, now)
	e.recovery = e.events[len(e.events)-1]
	e.recoveryCount++
	return e, nil
}

func (e OfflineExercise) Report(reader OfflineExerciseAccess, auditAvailable bool, now time.Time) (OfflineExerciseReport, error) {
	r := e.registration
	if r.ID == "" || !offlineExerciseAccess(reader, r.Scope, "oncall:read", now) || now.Before(e.lastRecordAt()) {
		return OfflineExerciseReport{}, errOfflineExercise
	}
	view := OfflineExerciseReport{Origin: OfflineExerciseOrigin, ExerciseID: r.ID, Revision: r.Revision, ScenarioRef: r.ScenarioRef,
		Scope: r.Scope, AsOf: now.UTC(), PreflightUntil: e.preflightUntil, State: "registered", Events: slices.Clone(e.events)}
	switch {
	case e.stopped:
		view.State = "stopped"
	case !e.preflightAt.IsZero() && now.Before(e.preflightUntil):
		view.State = "preflight_recorded"
	case (!e.preflightAt.IsZero() && !now.Before(e.preflightUntil)) || !now.Before(r.ExpiresAt):
		view.State = "expired"
	}
	if !e.preflightAt.IsZero() {
		recovery := offlineRecoveryView(e.preflight.RecoveryRecordID, e.preflight.RecoveryOwnerID, e.preflight.RecoveryDueAt,
			e.recovery.Outcome, e.recovery.At, now, auditAvailable)
		view.Recovery = &recovery
	}
	return view, nil
}

func (e OfflineExercise) acceptsFact(access OfflineExerciseAccess, f OfflineExerciseFact, perm string, now time.Time) bool {
	r := e.registration
	if f.Origin != OfflineExerciseOrigin || f.ExerciseID != r.ID || f.Revision != r.Revision || f.Scope != r.Scope ||
		!offlineExerciseAccess(access, r.Scope, perm, now) || !now.After(e.lastRecordAt()) ||
		!f.AuditAcknowledged || !validOfflineChangeValue(f.AuditReceiptID) || f.AuditReceiptID == e.preflight.AuditReceiptID {
		return false
	}
	for _, prior := range e.events {
		if f.AuditReceiptID == prior.AuditReceiptID {
			return false
		}
	}
	return true
}

func (e OfflineExercise) lastRecordAt() time.Time {
	if len(e.events) > 0 {
		return e.events[len(e.events)-1].At
	}
	if !e.preflightAt.IsZero() {
		return e.preflightAt
	}
	return e.registeredAt
}

func (e OfflineExercise) appendEvent(kind string, f OfflineExerciseFact, recorderID int64, now time.Time) OfflineExercise {
	e.events = append(slices.Clone(e.events), OfflineExerciseEvent{now.UTC(), kind, f.Outcome, f.AuditReceiptID, recorderID})
	return e
}
