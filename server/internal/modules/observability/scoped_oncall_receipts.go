package observability

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type OncallSwap struct {
	ID                    uuid.UUID
	Layer                 int
	Outgoing, Incoming    int64
	Start, End, ExpiresAt time.Time
}

type OncallSwapReceipt struct {
	Swap                                               OncallSwap
	ConfirmedAt, HandoffReadyAt, HandoffAcknowledgedAt *time.Time
}

const (
	OncallConfirmSwap        = "confirm_swap"
	OncallPrepareHandoff     = "prepare_handoff"
	OncallAcknowledgeHandoff = "acknowledge_handoff"
)

func lockOncallSchedule(ctx context.Context, tx pgx.Tx, a OncallAccess) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "obs:scoped-oncall:"+a.Scope.TenantID.String()+":"+a.ScheduleID.String())
	return err
}

func scopeClock(ctx context.Context, tx pgx.Tx) (time.Time, error) {
	var now time.Time
	err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now, err
}

func validOncallSwap(c OncallCalendar, req OncallSwap) bool {
	if req.ID == uuid.Nil || req.Layer < 1 || req.Layer > 9 || req.Outgoing <= 0 || req.Incoming <= 0 || req.Outgoing == req.Incoming ||
		!validCalendarWindow(req.Start, req.End) || !validIntakeTimestamp(req.ExpiresAt) || req.ExpiresAt.Nanosecond() != 0 || req.ExpiresAt.After(req.Start) {
		return false
	}
	view, err := buildOncallWindow(c, nil, req.Start, req.End)
	if err != nil {
		return false
	}
	found := false
	for _, slot := range view.Slots {
		if slot.Layer != req.Layer {
			continue
		}
		found = true
		if slot.SubjectID != req.Outgoing {
			return false
		}
	}
	return found
}

func readOncallSwap(ctx context.Context, tx pgx.Tx, a OncallAccess, id uuid.UUID) (OncallSwapReceipt, uuid.UUID, error) {
	var r OncallSwapReceipt
	var version uuid.UUID
	r.Swap.ID = id
	err := tx.QueryRow(ctx, `SELECT version,layer,outgoing,incoming,starts_at,ends_at,expires_at,confirmed_at,handoff_ready_at,handoff_acked_at
		FROM obs_scoped_oncall_swaps WHERE `+oncallScopeWhere+` AND request_id=$6`, append(oncallScopeArgs(a.Scope, a.ScheduleID), id)...).Scan(
		&version, &r.Swap.Layer, &r.Swap.Outgoing, &r.Swap.Incoming, &r.Swap.Start, &r.Swap.End, &r.Swap.ExpiresAt, &r.ConfirmedAt, &r.HandoffReadyAt, &r.HandoffAcknowledgedAt)
	return r, version, err
}

func sameOncallSwap(a, b OncallSwap) bool {
	return a.ID == b.ID && a.Layer == b.Layer && a.Outgoing == b.Outgoing && a.Incoming == b.Incoming && a.Start.Equal(b.Start) && a.End.Equal(b.End) && a.ExpiresAt.Equal(b.ExpiresAt)
}

// RequestSwap is the outgoing person's confirmation. The shift changes only
// if the named incoming person confirms the same request before expiry.
func (s *ScopedOncall) RequestSwap(ctx context.Context, scope IncidentScope, schedule uuid.UUID, req OncallSwap) error {
	a := OncallAccess{Scope: scope, ScheduleID: schedule, Operation: "request_swap", Layer: req.Layer, Outgoing: req.Outgoing, Incoming: req.Incoming, Swap: &req}
	g, err := s.grant(ctx, a)
	if err != nil || g.SubjectID != req.Outgoing {
		return ErrScopedOncallDenied
	}
	if !validOncallSwap(g.Calendar, req) {
		return ErrScopedOncallInvalid
	}
	return oncallError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockOncallSchedule(ctx, tx, a); err != nil {
			return err
		}
		r, version, err := readOncallSwap(ctx, tx, a, req.ID)
		if err == nil {
			if version != g.Calendar.Version || !sameOncallSwap(r.Swap, req) {
				return ErrScopedOncallConflict
			}
			return s.recheck(ctx, a, g)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		now, err := scopeClock(ctx, tx)
		if err != nil {
			return err
		}
		if !now.Before(req.ExpiresAt) || req.End.After(now.AddDate(0, 0, 62)) {
			return ErrScopedOncallConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO obs_scoped_oncall_swaps(tenant_id,schedule_id,environment,cluster_id,namespace,
			request_id,version,layer,outgoing,incoming,starts_at,ends_at,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
			append(oncallScopeArgs(scope, schedule), req.ID, g.Calendar.Version, req.Layer, req.Outgoing, req.Incoming, req.Start, req.End, req.ExpiresAt)...)
		if err != nil {
			return err
		}
		return s.recheck(ctx, a, g)
	}))
}

// UpdateSwap confirms a swap, records the outgoing handoff, or acknowledges it
// as the incoming participant. Repeating a completed action returns its receipt.
func (s *ScopedOncall) UpdateSwap(ctx context.Context, scope IncidentScope, schedule, id uuid.UUID, operation string) (OncallSwapReceipt, error) {
	if id == uuid.Nil {
		return OncallSwapReceipt{}, ErrScopedOncallInvalid
	}
	switch operation {
	case OncallConfirmSwap, OncallPrepareHandoff, OncallAcknowledgeHandoff:
	default:
		return OncallSwapReceipt{}, ErrScopedOncallInvalid
	}
	a := OncallAccess{Scope: scope, ScheduleID: schedule, Operation: operation}
	base, err := s.grant(ctx, a)
	if err != nil {
		return OncallSwapReceipt{}, err
	}
	var r OncallSwapReceipt
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockOncallSchedule(ctx, tx, a); err != nil {
			return err
		}
		current, version, err := readOncallSwap(ctx, tx, a, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrScopedOncallDenied
		}
		if err != nil {
			return err
		}
		a.Layer, a.Outgoing, a.Incoming = current.Swap.Layer, current.Swap.Outgoing, current.Swap.Incoming
		a.Swap = &current.Swap
		g, err := s.grant(ctx, a)
		if err != nil || g.Calendar.Version != base.Calendar.Version || g.Calendar.Version != version {
			return ErrScopedOncallDenied
		}
		participant := a.Incoming
		if operation == OncallPrepareHandoff {
			participant = a.Outgoing
		}
		if g.SubjectID != participant {
			return ErrScopedOncallDenied
		}
		now, err := scopeClock(ctx, tx)
		if err != nil {
			return err
		}
		var column string
		switch operation {
		case OncallConfirmSwap:
			if current.ConfirmedAt == nil {
				if !now.Before(current.Swap.ExpiresAt) || !validOncallSwap(g.Calendar, current.Swap) {
					return ErrScopedOncallConflict
				}
				var overlap bool
				err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM obs_scoped_oncall_swaps WHERE `+oncallScopeWhere+
					` AND version=$6 AND layer=$7 AND confirmed_at IS NOT NULL AND starts_at<$9 AND ends_at>$8)`,
					append(oncallScopeArgs(scope, schedule), version, a.Layer, current.Swap.Start, current.Swap.End)...).Scan(&overlap)
				if err != nil {
					return err
				}
				if overlap {
					return ErrScopedOncallConflict
				}
				column = "confirmed_at"
				current.ConfirmedAt = &now
			}
		case OncallPrepareHandoff:
			if current.HandoffReadyAt == nil {
				if current.ConfirmedAt == nil || now.Before(*current.ConfirmedAt) || !now.Before(current.Swap.End) {
					return ErrScopedOncallConflict
				}
				column = "handoff_ready_at"
				current.HandoffReadyAt = &now
			}
		case OncallAcknowledgeHandoff:
			if current.HandoffAcknowledgedAt == nil {
				if current.HandoffReadyAt == nil || now.Before(*current.HandoffReadyAt) || !now.Before(current.Swap.End) {
					return ErrScopedOncallConflict
				}
				column = "handoff_acked_at"
				current.HandoffAcknowledgedAt = &now
			}
		}
		if column != "" {
			if _, err := tx.Exec(ctx, `UPDATE obs_scoped_oncall_swaps SET `+column+`=$7 WHERE `+oncallScopeWhere+` AND request_id=$6`, append(oncallScopeArgs(scope, schedule), id, now)...); err != nil {
				return err
			}
		}
		if err := s.recheck(ctx, a, g); err != nil {
			return err
		}
		r = current
		return nil
	})
	if err != nil {
		return OncallSwapReceipt{}, oncallError(err)
	}
	return r, nil
}

type OncallClaimReceipt struct {
	RequestID uuid.UUID
	ActorID   int64
	ClaimedAt time.Time
}

func lockOncallIncident(ctx context.Context, tx pgx.Tx, a OncallAccess) (string, time.Time, error) {
	var status string
	var declared time.Time
	err := tx.QueryRow(ctx, `SELECT status,declared_at FROM obs_scoped_incidents WHERE `+incidentScopeWhere+` FOR UPDATE`, incidentArgs(a.IncidentID, a.Scope)...).Scan(&status, &declared)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, ErrScopedOncallDenied
	}
	return status, declared, err
}

func activeOncallSubjects(ctx context.Context, tx pgx.Tx, a OncallAccess, g OncallGrant, now time.Time) (map[int]int64, error) {
	from := now.UTC().Truncate(time.Second)
	to := from.Add(time.Second)
	ovs, err := calendarOverrides(ctx, tx, a, g.Calendar.Version, from, to)
	if err != nil {
		return nil, err
	}
	view, err := buildOncallWindow(g.Calendar, ovs, from, to)
	if err != nil {
		return nil, err
	}
	active := make(map[int]int64)
	for _, slot := range view.Slots {
		if slot.SubjectID > 0 && !now.Before(slot.Start) && now.Before(slot.End) {
			active[slot.Layer] = slot.SubjectID
		}
	}
	return active, nil
}

// ClaimIncident records the on-call acknowledgement and stops simulated
// escalation. Parent incident lifecycle transitions remain separate.
func (s *ScopedOncall) ClaimIncident(ctx context.Context, scope IncidentScope, schedule, incident, request uuid.UUID) (OncallClaimReceipt, error) {
	if incident == uuid.Nil || request == uuid.Nil {
		return OncallClaimReceipt{}, ErrScopedOncallInvalid
	}
	a := OncallAccess{Scope: scope, ScheduleID: schedule, IncidentID: incident, Operation: "claim_incident"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return OncallClaimReceipt{}, err
	}
	var r OncallClaimReceipt
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		status, _, err := lockOncallIncident(ctx, tx, a)
		if err != nil {
			return err
		}
		if err := lockOncallSchedule(ctx, tx, a); err != nil {
			return err
		}
		var previousSchedule uuid.UUID
		err = tx.QueryRow(ctx, `SELECT schedule_id,request_id,actor_id,claimed_at FROM obs_scoped_oncall_claims WHERE incident_id=$1`, incident).Scan(&previousSchedule, &r.RequestID, &r.ActorID, &r.ClaimedAt)
		if err == nil {
			if previousSchedule != schedule || r.RequestID != request || r.ActorID != g.SubjectID {
				return ErrScopedOncallConflict
			}
			return s.recheck(ctx, a, g)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if status != "declared" {
			return ErrScopedOncallConflict
		}
		now, err := scopeClock(ctx, tx)
		if err != nil {
			return err
		}
		active, err := activeOncallSubjects(ctx, tx, a, g, now)
		if err != nil {
			return err
		}
		assigned := false
		for _, id := range active {
			assigned = assigned || id == g.SubjectID
		}
		if !assigned {
			return ErrScopedOncallDenied
		}
		_, err = tx.Exec(ctx, `INSERT INTO obs_scoped_oncall_claims(incident_id,schedule_id,request_id,actor_id,claimed_at) VALUES($1,$2,$3,$4,$5)`, incident, schedule, request, g.SubjectID, now)
		if err != nil {
			return err
		}
		r = OncallClaimReceipt{RequestID: request, ActorID: g.SubjectID, ClaimedAt: now}
		return s.recheck(ctx, a, g)
	})
	if err != nil {
		return OncallClaimReceipt{}, oncallError(err)
	}
	return r, nil
}

type OncallEscalationDecision struct {
	State     string
	Layer     int
	SubjectID int64
	DueAt     *time.Time
}

// DecideEscalation records at most one simulated decision per incident/layer.
// A claim or a parent lifecycle acknowledgement stops all later decisions.
// A returned decision is not an authorization to route or send a notification.
func (s *ScopedOncall) DecideEscalation(ctx context.Context, scope IncidentScope, schedule, incident uuid.UUID) (OncallEscalationDecision, error) {
	if incident == uuid.Nil {
		return OncallEscalationDecision{}, ErrScopedOncallInvalid
	}
	a := OncallAccess{Scope: scope, ScheduleID: schedule, IncidentID: incident, Operation: "decide_escalation"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return OncallEscalationDecision{}, err
	}
	var decision OncallEscalationDecision
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		status, declared, err := lockOncallIncident(ctx, tx, a)
		if err != nil {
			return err
		}
		if err := lockOncallSchedule(ctx, tx, a); err != nil {
			return err
		}
		var claimed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM obs_scoped_oncall_claims WHERE incident_id=$1)`, incident).Scan(&claimed); err != nil {
			return err
		}
		if claimed || status != "declared" {
			decision.State = "stopped"
			return s.recheck(ctx, a, g)
		}
		now, err := scopeClock(ctx, tx)
		if err != nil {
			return err
		}
		active, err := activeOncallSubjects(ctx, tx, a, g, now)
		if err != nil {
			return err
		}
		decision.State = "exhausted"
		var layer *OncallLayer
		for i := range g.Calendar.Layers {
			l := &g.Calendar.Layers[i]
			var marked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM obs_scoped_oncall_escalation_marks WHERE incident_id=$1 AND layer=$2)`, incident, l.Layer).Scan(&marked); err != nil {
				return err
			}
			if !marked && (layer == nil || l.Layer < layer.Layer) {
				layer = l
			}
		}
		if layer == nil {
			return s.recheck(ctx, a, g)
		}
		due := declared.Add(layer.EscalateAfter)
		decision = OncallEscalationDecision{State: "waiting", Layer: layer.Layer, DueAt: &due}
		if !now.Before(due) {
			if id := active[layer.Layer]; id > 0 {
				_, err := tx.Exec(ctx, `INSERT INTO obs_scoped_oncall_escalation_marks(incident_id,schedule_id,layer) VALUES($1,$2,$3)`, incident, schedule, layer.Layer)
				if err != nil {
					return err
				}
				decision.State, decision.SubjectID = "recorded", id
			} else {
				decision.State = "uncovered"
			}
		}
		return s.recheck(ctx, a, g)
	})
	if err != nil {
		return OncallEscalationDecision{}, oncallError(err)
	}
	return decision, nil
}
