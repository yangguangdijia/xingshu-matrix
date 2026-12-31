package observability

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxOfflinePostmortemNotes = 128

// OfflinePostmortemInput is a trusted fixture derived from an ordinary scoped
// incident. Service and alert names are explicit synthetic matching keys.
type OfflinePostmortemInput struct {
	Scope              IncidentScope
	IncidentID         uuid.UUID
	Service, AlertName string
	Timeline           IncidentTimelinePage
}

type OfflinePostmortemSnapshot struct {
	Scope                     IncidentScope
	IncidentID                uuid.UUID
	Severity, Status, Service string
	Sequence                  int64
	Milestones                IncidentMilestones
}

type OfflinePostmortemOpinion struct {
	Version, ReviewerID int64
	Decision, Reason    string
	At                  time.Time
}

type OfflinePostmortemMatch struct {
	IncidentID             uuid.UUID
	SameService, SameAlert bool
}

// OfflinePostmortem is an in-memory preview. It does not publish a review or
// mutate the underlying incident. Capture and every projection recheck grants.
type OfflinePostmortem struct {
	snapshot     OfflinePostmortemSnapshot
	alertName    string
	authorID     int64
	capturedAt   time.Time
	opinions     []OfflinePostmortemOpinion
	improvements []OfflineImprovement
}

func CaptureOfflinePostmortem(ctx context.Context, authorize IncidentAuthorizer, in OfflinePostmortemInput, at time.Time) (OfflinePostmortem, error) {
	a := IncidentAccess{Scope: in.Scope, IncidentID: in.IncidentID, Operation: IncidentRead}
	g, err := authorizeScopedIncident(ctx, authorize, a)
	if err != nil {
		return OfflinePostmortem{}, err
	}
	p := in.Timeline
	if p.Next.IncidentID != in.IncidentID || p.Next.Scope != in.Scope || p.Next.SubjectID != g.SubjectID || p.Next.Version != g.Version {
		return OfflinePostmortem{}, ErrScopedIncidentDenied
	}
	if !validIntakeTimestamp(at) || p.Sequence < 1 || !incidentSeverity(p.Severity) ||
		(p.Status != "resolved" && p.Status != "closed") || !validIntakeTimestamp(p.Milestones.DeclaredAt) ||
		p.Milestones.ResolvedAt == nil || !validIntakeTimestamp(*p.Milestones.ResolvedAt) || p.Milestones.ResolvedAt.Before(p.Milestones.DeclaredAt) || p.Milestones.ResolvedAt.After(at) ||
		in.Service == "" || !validIntakeText(in.Service, 128) || !validIntakeText(in.AlertName, 128) {
		return OfflinePostmortem{}, ErrScopedIncidentInvalid
	}
	for _, t := range []*time.Time{p.Milestones.ImpactStartedAt, p.Milestones.DetectedAt, p.Milestones.AcknowledgedAt, p.Milestones.MitigatedAt, p.Milestones.ClosedAt} {
		if t != nil && (!validIntakeTimestamp(*t) || t.After(at)) {
			return OfflinePostmortem{}, ErrScopedIncidentInvalid
		}
	}
	if (p.Status == "closed") != (p.Milestones.ClosedAt != nil) || (p.Milestones.ClosedAt != nil && p.Milestones.ClosedAt.Before(*p.Milestones.ResolvedAt)) {
		return OfflinePostmortem{}, ErrScopedIncidentInvalid
	}
	if current, err := authorizeScopedIncident(ctx, authorize, a); err != nil || current != g {
		return OfflinePostmortem{}, ErrScopedIncidentDenied
	}
	return OfflinePostmortem{snapshot: OfflinePostmortemSnapshot{in.Scope, in.IncidentID, p.Severity, p.Status, in.Service, p.Sequence, clonePostmortemMilestones(p.Milestones)},
		alertName: in.AlertName, authorID: g.SubjectID, capturedAt: at.UTC()}, nil
}

func (p OfflinePostmortem) Preview(ctx context.Context, authorize IncidentAuthorizer) (OfflinePostmortemSnapshot, []OfflinePostmortemOpinion, error) {
	a := p.access(IncidentRead)
	g, err := authorizeScopedIncident(ctx, authorize, a)
	if err != nil {
		return OfflinePostmortemSnapshot{}, nil, err
	}
	snapshot := p.snapshot
	snapshot.Milestones = clonePostmortemMilestones(snapshot.Milestones)
	opinions := slices.Clone(p.opinions)
	if current, err := authorizeScopedIncident(ctx, authorize, a); err != nil || current != g {
		return OfflinePostmortemSnapshot{}, nil, ErrScopedIncidentDenied
	}
	return snapshot, opinions, nil
}

func (p OfflinePostmortem) RecordOpinion(ctx context.Context, authorize IncidentAuthorizer, expectedVersion int64, decision, reason string, at time.Time) (OfflinePostmortem, error) {
	a := p.access(IncidentNote)
	g, err := authorizeScopedIncident(ctx, authorize, a)
	if err != nil || !g.Coordinator || !offlinePostmortemHuman(ctx) || g.SubjectID == p.authorID {
		return p, ErrScopedIncidentDenied
	}
	if expectedVersion != int64(len(p.opinions)) || len(p.opinions) >= maxOfflinePostmortemNotes {
		return p, ErrScopedIncidentConflict
	}
	last := p.capturedAt
	if len(p.opinions) > 0 {
		last = p.opinions[len(p.opinions)-1].At
	}
	if !validIntakeTimestamp(at) || !at.After(last) || reason == "" || !validIntakeText(reason, 512) || (decision != "accepted" && decision != "changes_requested") {
		return p, ErrScopedIncidentInvalid
	}
	if current, err := authorizeScopedIncident(ctx, authorize, a); err != nil || current != g {
		return p, ErrScopedIncidentDenied
	}
	p.opinions = append(slices.Clone(p.opinions), OfflinePostmortemOpinion{expectedVersion + 1, g.SubjectID, decision, reason, at.UTC()})
	return p, nil
}

// SimilarOfflinePostmortems compares only authorized, accepted synthetic
// previews in the same exact scope; it does not query or rank hidden records.
func (p OfflinePostmortem) SimilarOfflinePostmortems(ctx context.Context, authorize IncidentAuthorizer, candidates []OfflinePostmortem) ([]OfflinePostmortemMatch, error) {
	a := p.access(IncidentRead)
	g, err := authorizeScopedIncident(ctx, authorize, a)
	if err != nil {
		return nil, err
	}
	type ranked struct {
		match  OfflinePostmortemMatch
		grant  IncidentGrant
		access IncidentAccess
	}
	matches := make([]ranked, 0, 3)
	for _, c := range candidates {
		if c.snapshot.Scope != p.snapshot.Scope || c.snapshot.IncidentID == p.snapshot.IncidentID || len(c.opinions) == 0 || c.opinions[len(c.opinions)-1].Decision != "accepted" {
			continue
		}
		m := OfflinePostmortemMatch{c.snapshot.IncidentID, c.snapshot.Service == p.snapshot.Service, p.alertName != "" && c.alertName == p.alertName}
		if !m.SameService && !m.SameAlert {
			continue
		}
		req := c.access(IncidentRead)
		grant, err := authorizeScopedIncident(ctx, authorize, req)
		if err != nil {
			continue
		}
		if slices.ContainsFunc(matches, func(r ranked) bool { return r.match.IncidentID == m.IncidentID }) {
			continue
		}
		matches = append(matches, ranked{m, grant, req})
		slices.SortFunc(matches, func(a, b ranked) int {
			if a.match.SameService != b.match.SameService {
				if a.match.SameService {
					return -1
				}
				return 1
			}
			if a.match.SameAlert != b.match.SameAlert {
				if a.match.SameAlert {
					return -1
				}
				return 1
			}
			return bytes.Compare(a.match.IncidentID[:], b.match.IncidentID[:])
		})
		if len(matches) > 3 {
			matches = matches[:3]
		}
	}
	out := make([]OfflinePostmortemMatch, 0, len(matches))
	for _, m := range matches {
		if current, err := authorizeScopedIncident(ctx, authorize, m.access); err != nil || current != m.grant {
			return nil, ErrScopedIncidentDenied
		}
		out = append(out, m.match)
	}
	if current, err := authorizeScopedIncident(ctx, authorize, a); err != nil || current != g {
		return nil, ErrScopedIncidentDenied
	}
	return out, nil
}

func (p OfflinePostmortem) access(op IncidentOperation) IncidentAccess {
	return IncidentAccess{Scope: p.snapshot.Scope, IncidentID: p.snapshot.IncidentID, Operation: op}
}

func offlinePostmortemHuman(ctx context.Context) bool {
	p := rbac.FromContext(ctx)
	return p != nil && p.AuthMethod == "session" && !p.ViaToken() && !p.ServiceAccount && !p.MustChangePassword
}

func clonePostmortemMilestones(m IncidentMilestones) IncidentMilestones {
	for _, p := range []**time.Time{&m.ImpactStartedAt, &m.DetectedAt, &m.AcknowledgedAt, &m.MitigatedAt, &m.ResolvedAt, &m.ClosedAt} {
		if *p != nil {
			t := (*p).UTC()
			*p = &t
		}
	}
	return m
}
