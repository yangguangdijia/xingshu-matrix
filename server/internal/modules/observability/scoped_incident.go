package observability

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

var (
	ErrScopedIncidentDenied      = errors.New("scoped incident access denied")
	ErrScopedIncidentInvalid     = errors.New("invalid scoped incident input")
	ErrScopedIncidentConflict    = errors.New("scoped incident state changed or action conflicts")
	ErrScopedIncidentUnavailable = errors.New("scoped incident store unavailable")
)

type IncidentScope struct {
	TenantID    uuid.UUID
	Environment string
	ClusterID   int64
	Namespace   string
}

type IncidentOperation string

const (
	IncidentDeclare         IncidentOperation = "declare"
	IncidentRead            IncidentOperation = "read"
	IncidentAssign          IncidentOperation = "assign"
	IncidentClassify        IncidentOperation = "classify"
	IncidentAcknowledge     IncidentOperation = "acknowledge"
	IncidentMitigate        IncidentOperation = "mitigate"
	IncidentResolve         IncidentOperation = "resolve"
	IncidentClose           IncidentOperation = "close"
	IncidentNote            IncidentOperation = "note"
	IncidentLink            IncidentOperation = "link"
	IncidentReadReference   IncidentOperation = "read_reference"
	IncidentPostmortemOwner IncidentOperation = "postmortem_owner"
)

type IncidentAccess struct {
	Scope         IncidentScope
	IncidentID    uuid.UUID
	Operation     IncidentOperation
	TargetSubject int64
	TargetRole    string
	Severity      string
	Reference     *IncidentReference
}

// IncidentGrant authorizes one exact ordinary-operations scope. Version must
// change on permission or projection changes. Coordinator authorizes managing
// roles/classification independent of assignment within this scope only.
type IncidentGrant struct {
	SubjectID                        int64
	Version                          uuid.UUID
	Synthetic, Ordinary, Coordinator bool
}

// IncidentAuthorizer re-resolves the authenticated subject, current scope and
// permission ceiling on every call. It must authorize requested role targets
// and exact references, including the authority to disclose their attribution.
// IncidentRead requires authority to see the entire core timeline projection;
// callers with finer restrictions must fail closed, not redact it afterward.
type IncidentAuthorizer func(context.Context, *rbac.Principal, IncidentAccess) (IncidentGrant, error)

type ScopedIncidents struct {
	db        store.DB
	authorize IncidentAuthorizer
}

func NewScopedIncidents(db store.DB, authorize IncidentAuthorizer) (*ScopedIncidents, error) {
	if db == nil || authorize == nil {
		return nil, ErrScopedIncidentDenied
	}
	return &ScopedIncidents{db: db, authorize: authorize}, nil
}

func (s *ScopedIncidents) grant(ctx context.Context, a IncidentAccess) (IncidentGrant, error) {
	if s == nil || s.db == nil {
		return IncidentGrant{}, ErrScopedIncidentDenied
	}
	return authorizeScopedIncident(ctx, s.authorize, a)
}

func authorizeScopedIncident(ctx context.Context, authorize IncidentAuthorizer, a IncidentAccess) (IncidentGrant, error) {
	p := rbac.FromContext(ctx)
	if authorize == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 ||
		a.Scope.TenantID == uuid.Nil || a.Scope.ClusterID <= 0 || strings.TrimSpace(a.Scope.Environment) == "" ||
		!validIntakeText(a.Scope.Environment, 128) || !rbac.ValidNamespace(a.Scope.Namespace) || a.IncidentID == uuid.Nil || !p.CanEnv(a.Scope.Environment) {
		return IncidentGrant{}, ErrScopedIncidentDenied
	}
	perm := "oncall:manage"
	if a.Operation == IncidentRead || a.Operation == IncidentReadReference {
		perm = "oncall:read"
	}
	if !p.Can(perm) || !p.CanCluster(a.Scope.ClusterID) || !p.CanNamespace(a.Scope.ClusterID, a.Scope.Namespace) {
		return IncidentGrant{}, ErrScopedIncidentDenied
	}
	g, err := authorize(ctx, p, a)
	if err != nil || ctx.Err() != nil || g.SubjectID != p.UserID || g.Version == uuid.Nil || !g.Synthetic || !g.Ordinary {
		return IncidentGrant{}, ErrScopedIncidentDenied
	}
	return g, nil
}

func scopedIncidentError(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrScopedIncidentDenied), errors.Is(err, ErrScopedIncidentInvalid), errors.Is(err, ErrScopedIncidentConflict):
		return err
	default:
		return ErrScopedIncidentUnavailable
	}
}

type IncidentDeclaration struct {
	Title, Severity             string
	Commander                   int64
	ImpactStartedAt, DetectedAt *time.Time
}

func incidentSeverity(v string) bool { return v == "P1" || v == "P2" || v == "P3" || v == "P4" }
func seriousIncident(v string) bool  { return v == "P1" || v == "P2" }

func (s *ScopedIncidents) Declare(ctx context.Context, scope IncidentScope, in IncidentDeclaration) (uuid.UUID, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || !validIntakeText(in.Title, 200) || !incidentSeverity(in.Severity) || in.Commander < 0 ||
		(seriousIncident(in.Severity) && in.Commander == 0) || !validIncidentDate(in.ImpactStartedAt) || !validIncidentDate(in.DetectedAt) ||
		(in.ImpactStartedAt != nil && in.DetectedAt != nil && in.ImpactStartedAt.After(*in.DetectedAt)) {
		return uuid.Nil, ErrScopedIncidentInvalid
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return uuid.Nil, ErrScopedIncidentUnavailable
	}
	a := IncidentAccess{Scope: scope, IncidentID: id, Operation: IncidentDeclare, TargetSubject: in.Commander, Severity: in.Severity}
	if in.Commander != 0 {
		a.TargetRole = "commander"
	}
	g, err := s.grant(ctx, a)
	if err != nil {
		return uuid.Nil, err
	}
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var at time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
			return err
		}
		if (in.ImpactStartedAt != nil && in.ImpactStartedAt.After(at)) || (in.DetectedAt != nil && in.DetectedAt.After(at)) {
			return ErrScopedIncidentInvalid
		}
		_, err := tx.Exec(ctx, `INSERT INTO obs_scoped_incidents(id,tenant_id,environment,cluster_id,namespace,title,severity,status,commander,
			declared_at,impact_started_at,detected_at,timeline_seq) VALUES($1,$2,$3,$4,$5,$6,$7,'declared',NULLIF($8,0),$9,$10,$11,1)`,
			id, scope.TenantID, scope.Environment, scope.ClusterID, scope.Namespace, in.Title, in.Severity, in.Commander, at, in.ImpactStartedAt, in.DetectedAt)
		if err != nil {
			return err
		}
		value := in.Severity
		if in.Commander != 0 {
			value += ":commander=" + strconv.FormatInt(in.Commander, 10)
		}
		if err := appendScopedIncidentEvent(ctx, tx, id, 1, "declared", g.SubjectID, at, value, ""); err != nil {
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
	return id, nil
}

func validIncidentDate(t *time.Time) bool { return t == nil || validIntakeTimestamp(*t) }

type IncidentChange struct {
	Operation              IncidentOperation
	ExpectedSequence       int64
	Severity, Role, Reason string
	SubjectID              int64
}

type scopedIncidentState struct {
	status, severity                          string
	commander, technical, communications, seq int64
	lastAt                                    time.Time
	participant                               bool
}

const incidentScopeWhere = `id=$1 AND tenant_id=$2 AND environment=$3 AND cluster_id=$4 AND namespace=$5`

func incidentArgs(id uuid.UUID, scope IncidentScope) []any {
	return []any{id, scope.TenantID, scope.Environment, scope.ClusterID, scope.Namespace}
}

func lockScopedIncident(ctx context.Context, tx pgx.Tx, a IncidentAccess, actor int64) (scopedIncidentState, error) {
	var r scopedIncidentState
	err := tx.QueryRow(ctx, `SELECT status,severity,COALESCE(commander,0),COALESCE(technical_lead,0),COALESCE(communications_lead,0),timeline_seq
		FROM obs_scoped_incidents WHERE `+incidentScopeWhere+` FOR UPDATE`, incidentArgs(a.IncidentID, a.Scope)...).Scan(
		&r.status, &r.severity, &r.commander, &r.technical, &r.communications, &r.seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrScopedIncidentDenied
	}
	if err != nil {
		return r, err
	}
	err = tx.QueryRow(ctx, `SELECT occurred_at, EXISTS(SELECT 1 FROM obs_scoped_incident_participants WHERE incident_id=$1 AND subject_id=$3)
		FROM obs_scoped_incident_timeline WHERE incident_id=$1 AND seq=$2`, a.IncidentID, r.seq, actor).Scan(&r.lastAt, &r.participant)
	return r, err
}

func appendScopedIncidentEvent(ctx context.Context, tx pgx.Tx, id uuid.UUID, seq int64, kind string, actor int64, at time.Time, value, reason string) error {
	_, err := tx.Exec(ctx, `INSERT INTO obs_scoped_incident_timeline(incident_id,seq,kind,actor_id,occurred_at,value,reason)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, id, seq, kind, actor, at, value, reason)
	return err
}

func (r scopedIncidentState) canContribute(g IncidentGrant) bool {
	return g.Coordinator || r.commander == g.SubjectID || r.technical == g.SubjectID || r.communications == g.SubjectID || r.participant
}

// Change atomically persists one accepted transition or role update and its
// timeline entry. ExpectedSequence is the current visible core sequence.
func (s *ScopedIncidents) Change(ctx context.Context, scope IncidentScope, id uuid.UUID, change IncidentChange) error {
	change.Reason = strings.TrimSpace(change.Reason)
	if change.ExpectedSequence <= 0 || change.Reason == "" || !validIntakeText(change.Reason, 1000) {
		return ErrScopedIncidentInvalid
	}
	a := IncidentAccess{Scope: scope, IncidentID: id, Operation: change.Operation}
	switch change.Operation {
	case IncidentAssign:
		if change.SubjectID <= 0 || change.Severity != "" {
			return ErrScopedIncidentInvalid
		}
		switch change.Role {
		case "commander", "technical_lead", "communications_lead", "participant":
		default:
			return ErrScopedIncidentInvalid
		}
		a.TargetSubject, a.TargetRole = change.SubjectID, change.Role
	case IncidentClassify:
		if !incidentSeverity(change.Severity) || change.Role != "" || change.SubjectID != 0 {
			return ErrScopedIncidentInvalid
		}
		a.Severity = change.Severity
	case IncidentAcknowledge, IncidentMitigate, IncidentResolve, IncidentClose, IncidentNote:
		if change.Severity != "" || change.Role != "" || change.SubjectID != 0 {
			return ErrScopedIncidentInvalid
		}
	default:
		return ErrScopedIncidentInvalid
	}
	g, err := s.grant(ctx, a)
	if err != nil {
		return err
	}
	return scopedIncidentError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		r, err := lockScopedIncident(ctx, tx, a, g.SubjectID)
		if err != nil {
			return err
		}
		if !r.canContribute(g) {
			return ErrScopedIncidentDenied
		}
		if r.seq != change.ExpectedSequence || r.status == "closed" {
			return ErrScopedIncidentConflict
		}
		var at time.Time
		if err := tx.QueryRow(ctx, `SELECT GREATEST(clock_timestamp(),$1::timestamptz)`, r.lastAt).Scan(&at); err != nil {
			return err
		}
		value, err := applyScopedIncidentChange(ctx, tx, id, r, g, at, change)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE obs_scoped_incidents SET timeline_seq=$2 WHERE id=$1`, id, r.seq+1); err != nil {
			return err
		}
		if err := appendScopedIncidentEvent(ctx, tx, id, r.seq+1, string(change.Operation), g.SubjectID, at, value, change.Reason); err != nil {
			return err
		}
		if current, err := s.grant(ctx, a); err != nil || current != g {
			return ErrScopedIncidentDenied
		}
		return nil
	}))
}

func applyScopedIncidentChange(ctx context.Context, tx pgx.Tx, id uuid.UUID, r scopedIncidentState, g IncidentGrant, at time.Time, c IncidentChange) (string, error) {
	manage := g.Coordinator || r.commander == g.SubjectID
	technical := manage || r.technical == g.SubjectID
	var column, from, to string
	switch c.Operation {
	case IncidentAssign:
		if !manage {
			return "", ErrScopedIncidentDenied
		}
		var current int64
		switch c.Role {
		case "commander":
			column, current = "commander", r.commander
		case "technical_lead":
			column, current = "technical_lead", r.technical
		case "communications_lead":
			column, current = "communications_lead", r.communications
		case "participant":
			tag, err := tx.Exec(ctx, `INSERT INTO obs_scoped_incident_participants(incident_id,subject_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, id, c.SubjectID)
			if err == nil && tag.RowsAffected() == 0 {
				return "", ErrScopedIncidentConflict
			}
			return c.Role + ":" + strconv.FormatInt(c.SubjectID, 10), err
		default:
			return "", ErrScopedIncidentInvalid
		}
		if current == c.SubjectID {
			return "", ErrScopedIncidentConflict
		}
		_, err := tx.Exec(ctx, `UPDATE obs_scoped_incidents SET `+column+`=$2 WHERE id=$1`, id, c.SubjectID)
		return c.Role + ":" + strconv.FormatInt(current, 10) + "->" + strconv.FormatInt(c.SubjectID, 10), err
	case IncidentClassify:
		if !manage {
			return "", ErrScopedIncidentDenied
		}
		if r.severity == c.Severity || (seriousIncident(c.Severity) && r.commander == 0) {
			return "", ErrScopedIncidentConflict
		}
		_, err := tx.Exec(ctx, `UPDATE obs_scoped_incidents SET severity=$2 WHERE id=$1`, id, c.Severity)
		return r.severity + "->" + c.Severity, err
	case IncidentAcknowledge:
		if !technical {
			return "", ErrScopedIncidentDenied
		}
		from, to, column = "declared", "acknowledged", "acknowledged_at"
	case IncidentMitigate:
		if !technical {
			return "", ErrScopedIncidentDenied
		}
		from, to, column = "acknowledged", "mitigated", "mitigated_at"
	case IncidentResolve:
		if !technical {
			return "", ErrScopedIncidentDenied
		}
		from, to, column = "mitigated", "resolved", "resolved_at"
	case IncidentClose:
		if !manage {
			return "", ErrScopedIncidentDenied
		}
		from, to, column = "resolved", "closed", "closed_at"
	case IncidentNote:
		return "", nil
	}
	if r.status != from {
		return "", ErrScopedIncidentConflict
	}
	_, err := tx.Exec(ctx, `UPDATE obs_scoped_incidents SET status=$2,`+column+`=$3 WHERE id=$1`, id, to, at)
	return to, err
}
