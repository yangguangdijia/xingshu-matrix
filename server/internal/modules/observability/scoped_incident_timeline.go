package observability

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// IncidentTimelineCursor is an internal forward cursor. It contains only a
// local sequence and binds that sequence to the scope, subject and current
// authorized projection. A fresh zero cursor begins at the first event.
type IncidentTimelineCursor struct {
	IncidentID uuid.UUID
	Scope      IncidentScope
	SubjectID  int64
	Version    uuid.UUID
	After      int64
}

type IncidentTimelineEntry struct {
	Sequence      int64
	Kind          string
	ActorID       int64
	OccurredAt    time.Time
	Value, Reason string
}

type IncidentMilestones struct {
	DeclaredAt                                                                     time.Time
	ImpactStartedAt, DetectedAt, AcknowledgedAt, MitigatedAt, ResolvedAt, ClosedAt *time.Time
}

type IncidentDurations struct {
	Detection, Acknowledgement, Mitigation, Recovery *time.Duration
}

// Durations exposes the constituent durations, not a cross-incident aggregate.
// Recovery is resolved_at minus impact_started_at; missing facts stay unknown.
func (m IncidentMilestones) Durations() IncidentDurations {
	return IncidentDurations{
		Detection:       incidentDuration(m.ImpactStartedAt, m.DetectedAt),
		Acknowledgement: incidentDuration(m.DetectedAt, m.AcknowledgedAt),
		Mitigation:      incidentDuration(m.ImpactStartedAt, m.MitigatedAt),
		Recovery:        incidentDuration(m.ImpactStartedAt, m.ResolvedAt),
	}
}

func incidentDuration(from, to *time.Time) *time.Duration {
	if from == nil || to == nil || to.Before(*from) {
		return nil
	}
	d := to.Sub(*from)
	if !from.Add(d).Equal(*to) {
		return nil
	}
	return &d
}

type IncidentTimelinePage struct {
	Title, Severity, Status                      string
	Commander, TechnicalLead, CommunicationsLead int64
	Sequence                                     int64
	Milestones                                   IncidentMilestones
	Durations                                    IncidentDurations
	Items                                        []IncidentTimelineEntry
	Next                                         IncidentTimelineCursor
	HasMore                                      bool
}

// ReadTimeline is an internal bounded tail reader, not an HTTP stream. Read
// permission covers all ordinary core entries in this exact incident scope;
// finer-grained evidence has its own reference read and is not counted here.
func (s *ScopedIncidents) ReadTimeline(ctx context.Context, scope IncidentScope, id uuid.UUID, cursor IncidentTimelineCursor, limit int) (IncidentTimelinePage, error) {
	a := IncidentAccess{Scope: scope, IncidentID: id, Operation: IncidentRead}
	g, err := s.grant(ctx, a)
	if err != nil {
		return IncidentTimelinePage{}, err
	}
	if limit < 1 || limit > 100 {
		return IncidentTimelinePage{}, ErrScopedIncidentInvalid
	}
	base := IncidentTimelineCursor{IncidentID: id, Scope: scope, SubjectID: g.SubjectID, Version: g.Version}
	if cursor != (IncidentTimelineCursor{}) {
		if cursor.After < 0 || (IncidentTimelineCursor{IncidentID: cursor.IncidentID, Scope: cursor.Scope, SubjectID: cursor.SubjectID, Version: cursor.Version}) != base {
			return IncidentTimelinePage{}, ErrScopedIncidentDenied
		}
		base.After = cursor.After
	}
	var page IncidentTimelinePage
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		m := &page.Milestones
		err := tx.QueryRow(ctx, `SELECT title,severity,status,COALESCE(commander,0),COALESCE(technical_lead,0),COALESCE(communications_lead,0),timeline_seq,
			declared_at,impact_started_at,detected_at,acknowledged_at,mitigated_at,resolved_at,closed_at
			FROM obs_scoped_incidents WHERE `+incidentScopeWhere, incidentArgs(id, scope)...).Scan(&page.Title, &page.Severity, &page.Status, &page.Commander,
			&page.TechnicalLead, &page.CommunicationsLead, &page.Sequence, &m.DeclaredAt, &m.ImpactStartedAt, &m.DetectedAt, &m.AcknowledgedAt, &m.MitigatedAt, &m.ResolvedAt, &m.ClosedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrScopedIncidentDenied
		}
		if err != nil {
			return err
		}
		if base.After > page.Sequence {
			return ErrScopedIncidentInvalid
		}
		rows, err := tx.Query(ctx, `SELECT seq,kind,actor_id,occurred_at,value,reason FROM obs_scoped_incident_timeline
			WHERE incident_id=$1 AND seq>$2 AND seq<=$3 ORDER BY seq LIMIT $4`, id, base.After, page.Sequence, limit+1)
		if err != nil {
			return err
		}
		page.Items = make([]IncidentTimelineEntry, 0, limit)
		for rows.Next() {
			var e IncidentTimelineEntry
			if err := rows.Scan(&e.Sequence, &e.Kind, &e.ActorID, &e.OccurredAt, &e.Value, &e.Reason); err != nil {
				rows.Close()
				return err
			}
			page.Items = append(page.Items, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		page.HasMore = len(page.Items) > limit
		if page.HasMore {
			page.Items = page.Items[:limit]
		}
		page.Next = base
		if n := len(page.Items); n > 0 {
			page.Next.After = page.Items[n-1].Sequence
		}
		page.Durations = m.Durations()
		if current, err := s.grant(ctx, a); err != nil || current != g {
			return ErrScopedIncidentDenied
		}
		return nil
	})
	if err != nil {
		return IncidentTimelinePage{}, scopedIncidentError(err)
	}
	return page, nil
}

// IncidentReference names an exact scoped ordinary alert occurrence, workload
// event or resource. External keys are opaque stable refs, never URLs or raw
// content. The trusted authorizer must resolve them within the supplied scope.
type IncidentReference struct {
	Kind       string                  `json:"kind"`
	Alert      *IncidentAlertReference `json:"alert,omitempty"`
	ExternalID uuid.UUID               `json:"external_id,omitempty"`
	Version    uuid.UUID               `json:"version,omitempty"`
}

type IncidentAlertReference struct {
	SourceID    uuid.UUID        `json:"source_id"`
	SourceKind  IntakeSourceKind `json:"source_kind"`
	BindingID   uuid.UUID        `json:"binding_id"`
	Fingerprint string           `json:"fingerprint"`
	StartsAt    time.Time        `json:"starts_at"`
}

func normalizeIncidentReference(r IncidentReference) (IncidentReference, error) {
	switch r.Kind {
	case "alert":
		if r.Alert == nil || r.ExternalID != uuid.Nil || r.Version != uuid.Nil {
			break
		}
		a := *r.Alert
		if a.SourceID == uuid.Nil || a.BindingID == uuid.Nil || a.Fingerprint == "" || !validIntakeText(a.Fingerprint, 263) || !validIntakeTimestamp(a.StartsAt) {
			break
		}
		switch a.SourceKind {
		case IntakeAlertmanager, IntakeZabbix, IntakeWebhook:
			a.StartsAt = a.StartsAt.UTC().Truncate(time.Microsecond)
			r.Alert = &a
			return r, nil
		}
	case "workload_event", "resource":
		if r.Alert == nil && r.ExternalID != uuid.Nil && r.Version != uuid.Nil {
			return r, nil
		}
	}
	return IncidentReference{}, ErrScopedIncidentInvalid
}

func checkIncidentReference(ctx context.Context, tx pgx.Tx, scope IncidentScope, r IncidentReference) error {
	if r.Kind != "alert" {
		return nil
	}
	a := r.Alert
	var found bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM obs_intake_alerts
		WHERE tenant_id=$1 AND environment=$2 AND cluster_id=$3 AND namespace=$4 AND source_id=$5
		  AND source_kind=$6 AND binding_id=$7 AND fingerprint=$8 AND starts_at=$9)`, scope.TenantID, scope.Environment, scope.ClusterID,
		scope.Namespace, a.SourceID, a.SourceKind, a.BindingID, a.Fingerprint, a.StartsAt).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return ErrScopedIncidentDenied
	}
	return nil
}

// Link records an explicit association, not a causal inference or a write to
// the referenced system. It deliberately does not advance the core cursor.
func (s *ScopedIncidents) Link(ctx context.Context, scope IncidentScope, id uuid.UUID, ref IncidentReference) (uuid.UUID, error) {
	ref, err := normalizeIncidentReference(ref)
	if err != nil {
		return uuid.Nil, err
	}
	a := IncidentAccess{Scope: scope, IncidentID: id, Operation: IncidentLink, Reference: &ref}
	g, err := s.grant(ctx, a)
	if err != nil {
		return uuid.Nil, err
	}
	linkID, err := uuid.NewRandom()
	if err != nil {
		return uuid.Nil, ErrScopedIncidentUnavailable
	}
	raw, err := json.Marshal(ref)
	if err != nil {
		return uuid.Nil, ErrScopedIncidentInvalid
	}
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		r, err := lockScopedIncident(ctx, tx, a, g.SubjectID)
		if err != nil {
			return err
		}
		if !r.canContribute(g) {
			return ErrScopedIncidentDenied
		}
		if r.status == "closed" {
			return ErrScopedIncidentConflict
		}
		if err := checkIncidentReference(ctx, tx, scope, ref); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO obs_scoped_incident_references(id,incident_id,reference,actor_id)
			VALUES($1,$2,$3::jsonb,$4) ON CONFLICT(incident_id,reference) DO NOTHING RETURNING id`, linkID, id, string(raw), g.SubjectID).Scan(&linkID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `SELECT id FROM obs_scoped_incident_references WHERE incident_id=$1 AND reference=$2::jsonb`, id, string(raw)).Scan(&linkID)
		}
		if err != nil {
			return err
		}
		if current, err := s.grant(ctx, a); err != nil || current != g {
			return ErrScopedIncidentDenied
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, scopedIncidentError(err)
	}
	return linkID, nil
}

type IncidentLinkRecord struct {
	Reference IncidentReference
	ActorID   int64
	LinkedAt  time.Time
}

// ReadLink reveals only an explicitly named, currently authorized association.
// It never returns a global count, a hidden sequence or an unfiltered list.
func (s *ScopedIncidents) ReadLink(ctx context.Context, scope IncidentScope, id, linkID uuid.UUID) (IncidentLinkRecord, error) {
	a := IncidentAccess{Scope: scope, IncidentID: id, Operation: IncidentRead}
	g, err := s.grant(ctx, a)
	if err != nil || linkID == uuid.Nil {
		return IncidentLinkRecord{}, ErrScopedIncidentDenied
	}
	var result IncidentLinkRecord
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var raw []byte
		err := tx.QueryRow(ctx, `SELECT r.reference,r.actor_id,r.linked_at FROM obs_scoped_incident_references r
			WHERE r.incident_id=(SELECT id FROM obs_scoped_incidents WHERE `+incidentScopeWhere+`) AND r.id=$6`, append(incidentArgs(id, scope), linkID)...).Scan(&raw, &result.ActorID, &result.LinkedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrScopedIncidentDenied
		}
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, &result.Reference) != nil {
			return ErrScopedIncidentUnavailable
		}
		ref, err := normalizeIncidentReference(result.Reference)
		if err != nil {
			return ErrScopedIncidentUnavailable
		}
		linkAccess := IncidentAccess{Scope: scope, IncidentID: id, Operation: IncidentReadReference, Reference: &ref}
		rl, err := s.grant(ctx, linkAccess)
		if err != nil {
			return err
		}
		if err := checkIncidentReference(ctx, tx, scope, ref); err != nil {
			return err
		}
		if current, err := s.grant(ctx, a); err != nil || current != g {
			return ErrScopedIncidentDenied
		}
		if current, err := s.grant(ctx, linkAccess); err != nil || current != rl {
			return ErrScopedIncidentDenied
		}
		result.Reference = ref
		return nil
	})
	if err != nil {
		return IncidentLinkRecord{}, scopedIncidentError(err)
	}
	return result, nil
}
