package observability

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const maxOfflineImprovements = 128

// OfflineImprovement is a synthetic follow-up. Closing it does not change the
// source incident or create a ticket, reminder, or external action.
type OfflineImprovement struct {
	ID                     uuid.UUID
	Title, Priority, State string
	OwnerID, Version       int64
	DueAt, UpdatedAt       time.Time
}

type OfflineImprovementChange struct {
	ID                       uuid.UUID
	ExpectedVersion, OwnerID int64
	Title, Priority          string
	DueAt                    time.Time
}

func (p OfflinePostmortem) RecordImprovement(ctx context.Context, authorize IncidentAuthorizer, in OfflineImprovementChange, at time.Time) (OfflinePostmortem, error) {
	a := p.access(IncidentNote)
	if in.OwnerID != 0 {
		a.Operation, a.TargetSubject, a.TargetRole = IncidentPostmortemOwner, in.OwnerID, "improvement_owner"
	}
	g, err := offlineImprovementGrant(ctx, authorize, a)
	if err != nil {
		return p, err
	}
	if in.ID == uuid.Nil || in.OwnerID < 0 || !offlineImprovementPriority(in.Priority) ||
		strings.TrimSpace(in.Title) == "" || !validIntakeText(in.Title, 200) || !validIntakeTimestamp(in.DueAt) ||
		!validIntakeTimestamp(at) || !at.After(p.capturedAt) || !in.DueAt.After(at) {
		return p, ErrScopedIncidentInvalid
	}
	idx := slices.IndexFunc(p.improvements, func(v OfflineImprovement) bool { return v.ID == in.ID })
	if idx < 0 {
		if in.ExpectedVersion != 0 || len(p.improvements) >= maxOfflineImprovements {
			return p, ErrScopedIncidentConflict
		}
	} else {
		old := p.improvements[idx]
		if old.State != "open" || old.Version != in.ExpectedVersion || !at.After(old.UpdatedAt) {
			return p, ErrScopedIncidentConflict
		}
	}
	if current, err := offlineImprovementGrant(ctx, authorize, a); err != nil || current != g {
		return p, ErrScopedIncidentDenied
	}
	item := OfflineImprovement{ID: in.ID, Title: strings.TrimSpace(in.Title), Priority: in.Priority, State: "open",
		OwnerID: in.OwnerID, Version: in.ExpectedVersion + 1, DueAt: in.DueAt.UTC(), UpdatedAt: at.UTC()}
	p.improvements = slices.Clone(p.improvements)
	if idx < 0 {
		p.improvements = append(p.improvements, item)
	} else {
		p.improvements[idx] = item
	}
	return p, nil
}

func (p OfflinePostmortem) CloseImprovement(ctx context.Context, authorize IncidentAuthorizer, id uuid.UUID, expectedVersion int64, at time.Time) (OfflinePostmortem, error) {
	a := p.access(IncidentNote)
	g, err := offlineImprovementGrant(ctx, authorize, a)
	if err != nil {
		return p, err
	}
	idx := slices.IndexFunc(p.improvements, func(v OfflineImprovement) bool { return v.ID == id })
	if idx < 0 {
		return p, ErrScopedIncidentConflict
	}
	item := p.improvements[idx]
	if item.State != "open" || item.Version != expectedVersion || !validIntakeTimestamp(at) || !at.After(item.UpdatedAt) ||
		(item.Priority == "P0" && item.OwnerID == 0) {
		return p, ErrScopedIncidentConflict
	}
	if current, err := offlineImprovementGrant(ctx, authorize, a); err != nil || current != g {
		return p, ErrScopedIncidentDenied
	}
	item.State, item.Version, item.UpdatedAt = "closed", item.Version+1, at.UTC()
	p.improvements = slices.Clone(p.improvements)
	p.improvements[idx] = item
	return p, nil
}

// ImprovementPreview returns a copy and local readiness only. It does not
// authorize closing the incident or claim a persisted workflow transition.
func (p OfflinePostmortem) ImprovementPreview(ctx context.Context, authorize IncidentAuthorizer) ([]OfflineImprovement, bool, error) {
	a := p.access(IncidentRead)
	g, err := authorizeScopedIncident(ctx, authorize, a)
	if err != nil {
		return nil, false, err
	}
	items := slices.Clone(p.improvements)
	hasUnassignedP0 := slices.ContainsFunc(items, func(item OfflineImprovement) bool { return item.Priority == "P0" && item.OwnerID == 0 })
	if current, err := authorizeScopedIncident(ctx, authorize, a); err != nil || current != g {
		return nil, false, ErrScopedIncidentDenied
	}
	return items, hasUnassignedP0, nil
}

func offlineImprovementGrant(ctx context.Context, authorize IncidentAuthorizer, a IncidentAccess) (IncidentGrant, error) {
	g, err := authorizeScopedIncident(ctx, authorize, a)
	if err != nil || !g.Coordinator || !offlinePostmortemHuman(ctx) {
		return IncidentGrant{}, ErrScopedIncidentDenied
	}
	return g, nil
}

func offlineImprovementPriority(v string) bool {
	return v == "P0" || v == "P1" || v == "P2" || v == "P3"
}
