package observability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type InspectionFindingRequest struct {
	ClusterID int64
	Namespace string
	SourceID  uuid.UUID
}

type InspectionFindingAccess struct {
	Request     InspectionFindingRequest
	Operation   string
	Check       InspectionCheck
	Exemption   *InspectionFindingExemption
	ReportScope *InspectionScope
}

type InspectionFindingGrant struct {
	TenantID, SourceID, Version uuid.UUID
	SubjectID                   int64
	Environment                 string
	Synthetic                   bool
	ExpiresAt                   time.Time
}

// InspectionFindingAuthorizer must approve the entire exact local projection,
// including its immutable expected-check roster, evidence and retention. Do
// not authorize a partial view of a saved projection: change Version when
// roster, visibility or source binding changes. Report references require
// authority to associate both projections, not merely permission to read them.
type InspectionFindingAuthorizer func(context.Context, *rbac.Principal, InspectionFindingAccess) (InspectionFindingGrant, error)

// InspectionFindingLoader returns pre-supplied synthetic operands only. It
// must neither collect data nor expand the immutable authorized roster.
type InspectionFindingLoader func(context.Context, InspectionFindingRequest, InspectionFindingGrant) (InspectionFindingBatch, error)

type ScopedInspectionFindings struct {
	db        store.DB
	authorize InspectionFindingAuthorizer
	load      InspectionFindingLoader
}

func NewScopedInspectionFindings(db store.DB, authorize InspectionFindingAuthorizer, load InspectionFindingLoader) (*ScopedInspectionFindings, error) {
	if db == nil || authorize == nil || load == nil {
		return nil, ErrInspectionDenied
	}
	return &ScopedInspectionFindings{db: db, authorize: authorize, load: load}, nil
}

func (s *ScopedInspectionFindings) grant(ctx context.Context, a InspectionFindingAccess) (InspectionFindingGrant, error) {
	p := rbac.FromContext(ctx)
	r := a.Request
	if s == nil || s.db == nil || s.authorize == nil || s.load == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 || !p.Can(PermAlertRead) ||
		r.ClusterID <= 0 || !rbac.ValidNamespace(r.Namespace) || r.SourceID == uuid.Nil || !p.CanCluster(r.ClusterID) || !p.CanNamespace(r.ClusterID, r.Namespace) {
		return InspectionFindingGrant{}, ErrInspectionDenied
	}
	g, err := s.authorize(ctx, p, a)
	if err != nil || ctx.Err() != nil || !g.Synthetic || g.SubjectID != p.UserID || g.TenantID == uuid.Nil || g.SourceID != r.SourceID || g.Version == uuid.Nil ||
		strings.TrimSpace(g.Environment) == "" || len(g.Environment) > 128 || !p.CanEnv(g.Environment) {
		return InspectionFindingGrant{}, ErrInspectionDenied
	}
	g.ExpiresAt = g.ExpiresAt.UTC().Truncate(time.Microsecond)
	if !g.ExpiresAt.After(time.Now()) || g.ExpiresAt.Year() > 9999 {
		return InspectionFindingGrant{}, ErrInspectionDenied
	}
	return g, nil
}

func (s *ScopedInspectionFindings) recheck(ctx context.Context, a InspectionFindingAccess, g InspectionFindingGrant) error {
	if current, err := s.grant(ctx, a); err != nil || current != g {
		return ErrInspectionDenied
	}
	return nil
}

type inspectionFindingState struct {
	BatchDigest   string
	Checks        []InspectionCheck
	Findings      []InspectionFinding
	Complete      bool
	Known, Failed int
}

const inspectionFindingWhere = `tenant_id=$1 AND subject_id=$2 AND environment=$3 AND cluster_id=$4 AND namespace=$5 AND source_id=$6 AND projection_version=$7 AND rule_version=$8`

func inspectionFindingArgs(r InspectionFindingRequest, g InspectionFindingGrant) []any {
	return []any{g.TenantID, g.SubjectID, g.Environment, r.ClusterID, r.Namespace, g.SourceID, g.Version, inspectionFindingRuleVersion}
}

func inspectionFindingsError(err error) error {
	if err == nil || errors.Is(err, ErrInspectionDenied) || errors.Is(err, ErrInspectionInvalid) || errors.Is(err, ErrInspectionFindingsConflict) {
		return err
	}
	return ErrInspectionUnavailable
}

func lockInspectionFindings(ctx context.Context, tx pgx.Tx, r InspectionFindingRequest, g InspectionFindingGrant) error {
	key := "obs:inspection-findings:" + g.TenantID.String() + ":" + strconv.FormatInt(g.SubjectID, 10) + ":" + strconv.FormatInt(r.ClusterID, 10) + ":" + r.Namespace + ":" + r.SourceID.String()
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key)
	return err
}

func readInspectionFindingState(ctx context.Context, tx pgx.Tx, r InspectionFindingRequest, g InspectionFindingGrant) (inspectionFindingState, time.Time, time.Time, error) {
	var state inspectionFindingState
	var observed, expires time.Time
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT observed_at,expires_at,state FROM obs_scoped_inspection_findings WHERE `+inspectionFindingWhere,
		inspectionFindingArgs(r, g)...).Scan(&observed, &expires, &raw)
	if err != nil {
		return state, observed, expires, err
	}
	if len(raw) > 256*1024 || json.Unmarshal(raw, &state) != nil || len(state.Checks) == 0 || len(state.Checks) > inspectionFindingLimit || len(state.Findings) > len(state.Checks) {
		return inspectionFindingState{}, time.Time{}, time.Time{}, ErrInspectionUnavailable
	}
	if !expires.After(time.Now()) || expires.After(g.ExpiresAt) {
		return inspectionFindingState{}, time.Time{}, time.Time{}, ErrInspectionDenied
	}
	return state, observed, expires, nil
}

func inspectionBatchIdentity(complete bool, rows []inspectionJudgment) (string, error) {
	b, err := json.Marshal(struct {
		Complete bool
		Rows     []inspectionJudgment
	}{complete, rows})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// Apply consumes one authorized batch. Partial, missing and unknown inputs can
// open/update failures but can never resolve them. The stored raw inputs are
// limited to the last failure and explicit recovery operands of each finding.
func (s *ScopedInspectionFindings) Apply(ctx context.Context, r InspectionFindingRequest) error {
	a := InspectionFindingAccess{Request: r, Operation: "apply"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return err
	}
	b, err := s.load(ctx, r, g)
	if err != nil || ctx.Err() != nil || !b.Synthetic || b.Request != r || b.TenantID != g.TenantID || b.SourceID != g.SourceID || b.Version != g.Version {
		return ErrInspectionDenied
	}
	at := b.ObservedAt.UTC()
	if at.Year() < 1971 || at.Year() > 9999 || at.Nanosecond()%1000 != 0 || at.After(time.Now()) || !at.Before(g.ExpiresAt) {
		return ErrInspectionInvalid
	}
	rows, complete, err := evaluateInspectionBatch(b)
	if err != nil {
		return err
	}
	digest, err := inspectionBatchIdentity(complete, rows)
	if err != nil {
		return ErrInspectionUnavailable
	}
	checks := make([]InspectionCheck, 0, len(rows))
	for _, j := range rows {
		checks = append(checks, j.Check)
	}
	return inspectionFindingsError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockInspectionFindings(ctx, tx, r, g); err != nil {
			return err
		}
		state, prior, expiry, err := readInspectionFindingState(ctx, tx, r, g)
		if errors.Is(err, pgx.ErrNoRows) {
			state.Checks = checks
			expiry = g.ExpiresAt
		} else if err != nil {
			return err
		} else {
			if !slices.Equal(state.Checks, checks) || at.Before(prior) || (at.Equal(prior) && digest != state.BatchDigest) {
				return ErrInspectionFindingsConflict
			}
			if at.Equal(prior) {
				return s.recheck(ctx, a, g)
			}
		}
		if !at.Before(expiry) {
			return ErrInspectionDenied
		}
		applyInspectionJudgments(&state, rows, complete)
		state.BatchDigest = digest
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO obs_scoped_inspection_findings(tenant_id,subject_id,environment,cluster_id,namespace,source_id,projection_version,
			rule_version,observed_at,expires_at,state) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb)
			ON CONFLICT (tenant_id,subject_id,environment,cluster_id,namespace,source_id,projection_version,rule_version)
			DO UPDATE SET observed_at=EXCLUDED.observed_at,state=EXCLUDED.state`, append(inspectionFindingArgs(r, g), at, expiry, string(raw))...)
		if err != nil {
			return err
		}
		return s.recheck(ctx, a, g)
	}))
}

func applyInspectionJudgments(s *inspectionFindingState, rows []inspectionJudgment, complete bool) {
	prior := make(map[InspectionCheck]InspectionFinding, len(s.Findings))
	for _, f := range s.Findings {
		prior[f.Check] = f
	}
	s.Complete, s.Known, s.Failed = complete, 0, 0
	s.Findings = make([]InspectionFinding, 0, len(prior))
	for _, j := range rows {
		f, exists := prior[j.Check]
		if j.Evidence != nil {
			s.Known++
			if j.Failed {
				s.Failed++
				if !exists || f.Status == "recovered" {
					f = InspectionFinding{Check: j.Check, FirstDetectedAt: j.Evidence.ObservedAt}
				}
				f.Status, f.LastFailure = "open", *j.Evidence
				exists = true
			} else if complete && exists && f.Status == "open" {
				f.Status, f.Recovery, f.Exemption = "recovered", j.Evidence, nil
			}
		}
		if exists {
			s.Findings = append(s.Findings, f)
		}
	}
}
