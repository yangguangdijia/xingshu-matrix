package observability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type ScopedProbeResults struct {
	db        store.DB
	authorize ProbeResultAuthorizer
	load      ProbeResultLoader
}

func NewScopedProbeResults(db store.DB, authorize ProbeResultAuthorizer, load ProbeResultLoader) (*ScopedProbeResults, error) {
	if db == nil || authorize == nil || load == nil {
		return nil, ErrProbeResultsDenied
	}
	return &ScopedProbeResults{db: db, authorize: authorize, load: load}, nil
}

func (s *ScopedProbeResults) grant(ctx context.Context, a ProbeResultAccess) (ProbeResultGrant, error) {
	p := rbac.FromContext(ctx)
	scope := a.Request.Scope
	if s == nil || s.db == nil || s.authorize == nil || s.load == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 || !p.Can(PermMetricsRead) ||
		!p.CanEnv(scope.Environment) || !p.CanCluster(scope.ClusterID) || !p.CanNamespace(scope.ClusterID, scope.Namespace) {
		return ProbeResultGrant{}, ErrProbeResultsDenied
	}
	g, err := s.authorize(ctx, p, a)
	if err != nil || ctx.Err() != nil || g.SubjectID != p.UserID || g.PolicyVersion == uuid.Nil || !g.Synthetic {
		return ProbeResultGrant{}, ErrProbeResultsDenied
	}
	return g, nil
}

func (s *ScopedProbeResults) recheck(ctx context.Context, a ProbeResultAccess, g ProbeResultGrant) error {
	if current, err := s.grant(ctx, a); err != nil || current != g {
		return ErrProbeResultsDenied
	}
	return nil
}

func (s *ScopedProbeResults) visibleRounds(ctx context.Context, req ProbeResultRequest, g ProbeResultGrant) ([]ProbeRoundResult, ProbeResultPolicy, error) {
	x, err := s.load(ctx, req, g)
	if err != nil || ctx.Err() != nil || !x.Synthetic || x.PolicyVersion != g.PolicyVersion || x.Request.Scope != req.Scope || x.Request.CheckID != req.CheckID ||
		x.Request.ProjectionID != req.ProjectionID || !x.Request.AsOf.Equal(req.AsOf) {
		return nil, ProbeResultPolicy{}, ErrProbeResultsDenied
	}
	rounds, err := evaluateProbeRounds(req, x)
	return rounds, x.Policy, err
}

type ProbeResultView struct {
	Request       ProbeResultRequest
	PolicyVersion uuid.UUID
	CurrentState  string
	LatestRound   time.Time
	Rounds        []ProbeRoundResult
}

// Evaluate derives a historical view and does not write signals or state. A
// stale last round is not current evidence, even if it was historically down.
func (s *ScopedProbeResults) Evaluate(ctx context.Context, req ProbeResultRequest) (ProbeResultView, error) {
	req, err := normalizeProbeRequest(req)
	if err != nil {
		return ProbeResultView{}, err
	}
	a := ProbeResultAccess{Request: req, Operation: "read"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return ProbeResultView{}, err
	}
	rounds, policy, err := s.visibleRounds(ctx, req, g)
	if err != nil {
		return ProbeResultView{}, err
	}
	last := rounds[len(rounds)-1]
	state := last.State
	if req.AsOf.Sub(last.At) > policy.MaxAge {
		state = "unknown"
	}
	if err := s.recheck(ctx, a, g); err != nil {
		return ProbeResultView{}, err
	}
	return ProbeResultView{Request: req, PolicyVersion: g.PolicyVersion, CurrentState: state, LatestRound: last.At, Rounds: rounds}, nil
}

type ProbeRecoverySignal struct {
	DownAt, RecoveredAt time.Time
}

type ProbeSignalUpdate struct {
	ActiveFrom  *time.Time
	LatestRound time.Time
	Recovered   []ProbeRecoverySignal // new recoveries committed by this call only
}

const probeStateWhere = `tenant_id=$1 AND environment=$2 AND cluster_id=$3 AND namespace=$4 AND subject_id=$5 AND check_id=$6 AND policy_version=$7`

func probeStateArgs(req ProbeResultRequest, g ProbeResultGrant) []any {
	return []any{req.Scope.TenantID, req.Scope.Environment, req.Scope.ClusterID, req.Scope.Namespace, g.SubjectID, req.CheckID, g.PolicyVersion}
}

type probeRoundDigestMember struct {
	ID                 uuid.UUID
	State, FailureCode string
	ObservedAt         *time.Time
	Latency            []ProbePhaseLatency
}

// Hash the last round's normalized evidence, not caller formatting or
// arbitrary labels. Continuing windows must also match the accepted prefix.
func probeRoundDigest(r ProbeRoundResult, p ProbeResultPolicy) (string, error) {
	members := make([]probeRoundDigestMember, 0, len(r.Members))
	for _, m := range r.Members {
		members = append(members, probeRoundDigestMember{ID: m.MemberID, State: m.State, FailureCode: m.FailureCode, ObservedAt: m.ObservedAt, Latency: m.Latency})
	}
	b, err := json.Marshal(struct {
		At               time.Time
		Members          []probeRoundDigestMember
		M, N, K          int
		Interval, MaxAge time.Duration
	}{r.At, members, p.M, p.N, p.K, p.Interval, p.MaxAge})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func probePrefixDigest(rounds []ProbeRoundResult, policy ProbeResultPolicy) (string, error) {
	h := sha256.New()
	for _, r := range rounds[max(0, len(rounds)-max(policy.K, 2)):] {
		d, err := probeRoundDigest(r, policy)
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(d))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func probeResultError(err error) error {
	if err == nil || errors.Is(err, ErrProbeResultsDenied) || errors.Is(err, ErrProbeResultsInvalid) || errors.Is(err, ErrProbeResultsConflict) {
		return err
	}
	return ErrProbeResultsUnavailable
}

// RecordSignals stores only the private, synthetic down/recovery state. It
// does not create an alert, write an outbox entry, or contact any destination.
// New windows must overlap the prior accepted round and include enough
// prefix slots to reconstruct streaks for the first newly accepted round.
func (s *ScopedProbeResults) RecordSignals(ctx context.Context, req ProbeResultRequest) (ProbeSignalUpdate, error) {
	req, err := normalizeProbeRequest(req)
	if err != nil {
		return ProbeSignalUpdate{}, err
	}
	a := ProbeResultAccess{Request: req, Operation: "record_signals"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return ProbeSignalUpdate{}, err
	}
	read := ProbeResultAccess{Request: req, Operation: "read"}
	if err := s.recheck(ctx, read, g); err != nil {
		return ProbeSignalUpdate{}, err
	}
	rounds, policy, err := s.visibleRounds(ctx, req, g)
	if err != nil {
		return ProbeSignalUpdate{}, err
	}
	latest := rounds[len(rounds)-1]
	if req.AsOf.Sub(latest.At) > policy.MaxAge {
		return ProbeSignalUpdate{}, ErrProbeResultsConflict
	}
	digest, err := probePrefixDigest(rounds, policy)
	if err != nil {
		return ProbeSignalUpdate{}, ErrProbeResultsUnavailable
	}
	result := ProbeSignalUpdate{LatestRound: latest.At, Recovered: make([]ProbeRecoverySignal, 0)}
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		// Serialize initialization too, when no stable state row can be locked.
		lock := "obs:probe-results:" + req.Scope.TenantID.String() + ":" + req.CheckID.String()
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lock); err != nil {
			return err
		}
		args := probeStateArgs(req, g)
		var prior time.Time
		var previousDigest string
		var active *time.Time
		err := tx.QueryRow(ctx, `SELECT last_round,digest,active_from FROM obs_scoped_probe_state WHERE `+probeStateWhere, args...).Scan(&prior, &previousDigest, &active)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		start := 0
		if err == nil {
			if latest.At.Before(prior) {
				return ErrProbeResultsConflict
			}
			idx := -1
			for i, r := range rounds {
				if r.At.Equal(prior) {
					idx = i
					break
				}
			}
			if idx < 0 {
				return ErrProbeResultsConflict
			}
			old, err := probePrefixDigest(rounds[:idx+1], policy)
			if err != nil || old != previousDigest {
				return ErrProbeResultsConflict
			}
			start = idx + 1
			if start < len(rounds) && rounds[start].At.Sub(prior) == policy.Interval && start < max(policy.K-1, 1) {
				return ErrProbeResultsConflict
			}
		}
		for _, r := range rounds[start:] {
			if active == nil && r.State == "down" {
				at := r.At
				active = &at
				continue
			}
			if active == nil || !r.RecoveryReady {
				continue
			}
			tag, err := tx.Exec(ctx, `INSERT INTO obs_scoped_probe_signals(tenant_id,environment,cluster_id,namespace,subject_id,check_id,
				policy_version,active_from,recovered_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`, append(args, *active, r.At)...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 1 {
				result.Recovered = append(result.Recovered, ProbeRecoverySignal{DownAt: *active, RecoveredAt: r.At})
			}
			active = nil
		}
		result.ActiveFrom = active
		if start < len(rounds) {
			_, err = tx.Exec(ctx, `INSERT INTO obs_scoped_probe_state(tenant_id,environment,cluster_id,namespace,subject_id,
				check_id,policy_version,last_round,digest,active_from) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
				ON CONFLICT(tenant_id,environment,cluster_id,namespace,subject_id,check_id,policy_version)
				DO UPDATE SET last_round=EXCLUDED.last_round,digest=EXCLUDED.digest,active_from=EXCLUDED.active_from`, append(args, latest.At, digest, active)...)
			if err != nil {
				return err
			}
		}
		if err := s.recheck(ctx, read, g); err != nil {
			return err
		}
		return s.recheck(ctx, a, g)
	})
	if err != nil {
		return ProbeSignalUpdate{}, probeResultError(err)
	}
	return result, nil
}
