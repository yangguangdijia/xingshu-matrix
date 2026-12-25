package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// Background health states. Unknown means no conclusive probe has been stored
// yet; it never raises an event on its own.
const (
	ClusterHealthUnknown     = "unknown"
	ClusterHealthHealthy     = "healthy"
	ClusterHealthUnreachable = "unreachable"
)

type clusterProbeOutcome int

const (
	clusterProbeReachable clusterProbeOutcome = iota + 1
	clusterProbeFailed
	// clusterProbeInconclusive is a platform-side limit (for example this
	// replica cannot relay to the agent tunnel). It never moves the state.
	clusterProbeInconclusive
)

type clusterHealthRecord struct {
	State    string
	Failures int
}

// advanceClusterHealth applies one probe outcome. flipped is true only when the
// cluster is lost (enters unreachable) or recovers (leaves unreachable); the
// first success of a never-probed cluster is a baseline, not a recovery.
func advanceClusterHealth(prev clusterHealthRecord, outcome clusterProbeOutcome, threshold int) (next clusterHealthRecord, flipped bool) {
	switch outcome {
	case clusterProbeReachable:
		return clusterHealthRecord{State: ClusterHealthHealthy}, prev.State == ClusterHealthUnreachable
	case clusterProbeFailed:
		next = clusterHealthRecord{State: prev.State, Failures: prev.Failures + 1}
		if next.Failures >= threshold && prev.State != ClusterHealthUnreachable {
			next.State = ClusterHealthUnreachable
			return next, true
		}
		return next, false
	default:
		return prev, false
	}
}

// clusterBinding is a cluster row plus a digest of everything that decides how
// it is reached. A probe or verification result is only valid for the binding it
// was observed on.
type clusterBinding struct {
	cluster     *Cluster
	fingerprint string
}

// clusterConfigFingerprint hashes stored ciphertext and token digests, never
// plaintext credentials.
func clusterConfigFingerprint(connectMode, apiServer, encKubeconfig, agentTokenHash, agentFingerprint string) string {
	h := sha256.New()
	var size [8]byte
	for _, part := range []string{connectMode, apiServer, encKubeconfig, agentTokenHash, agentFingerprint} {
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		_, _ = h.Write(size[:])
		_, _ = io.WriteString(h, part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loadClusterBinding reads the binding. With lock set it takes the cluster row
// lock, so callers can compare and write inside one transaction.
func loadClusterBinding(ctx context.Context, db store.DB, id int64, lock bool) (clusterBinding, error) {
	query := `SELECT ` + clusterCols + ` FROM cluster_clusters WHERE id=$1`
	if lock {
		query += ` FOR UPDATE`
	}
	cl, err := scanCluster(db.QueryRow(ctx, query, id))
	if err != nil {
		var httpErr *httpx.Error
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
			return clusterBinding{}, app.ErrClusterNotFound
		}
		return clusterBinding{}, err
	}
	var tokenHash string
	err = db.QueryRow(ctx, `SELECT agent_token_hash FROM cluster_clusters WHERE id=$1`, id).Scan(&tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return clusterBinding{}, app.ErrClusterNotFound
	}
	if err != nil {
		return clusterBinding{}, err
	}
	return clusterBinding{cluster: cl, fingerprint: clusterConfigFingerprint(cl.ConnectMode, cl.APIServer,
		cl.encKubeconfig, tokenHash, cl.agentFingerprint)}, nil
}

// ClusterHealthStatus is the recorded background health of one cluster.
type ClusterHealthStatus struct {
	ClusterID           int64      `json:"cluster_id"`
	State               string     `json:"state"`
	Enabled             bool       `json:"enabled"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	ProbedAt            *time.Time `json:"probed_at"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	StateChangedAt      *time.Time `json:"state_changed_at"`
	// VerifiedCurrent reports that the last success used the cluster's current
	// connection configuration.
	VerifiedCurrent bool `json:"verified_current"`
	// SuccessAge is measured by the database clock.
	SuccessAge time.Duration `json:"-"`
}

// Trusted reports whether the cluster may serve as a verification source:
// probing is on, it is healthy with no failure since the last success, and that
// success ran on the current configuration no longer than maxAge ago.
func (s ClusterHealthStatus) Trusted(maxAge time.Duration) bool {
	return s.Enabled && s.State == ClusterHealthHealthy && s.ConsecutiveFailures == 0 &&
		s.VerifiedCurrent && s.LastSuccessAt != nil && s.SuccessAge <= maxAge
}

func loadClusterHealthStatus(ctx context.Context, db store.DB, b clusterBinding) (ClusterHealthStatus, error) {
	out := ClusterHealthStatus{ClusterID: b.cluster.ID, State: ClusterHealthUnknown, Enabled: true}
	var verifiedUpdatedAt *time.Time
	var verifiedFingerprint string
	var successAge *float64
	err := db.QueryRow(ctx, `SELECT state,enabled,consecutive_failures,probed_at,last_success_at,state_changed_at,
		verified_updated_at,verified_fingerprint,EXTRACT(EPOCH FROM now()-last_success_at)::double precision
		FROM cluster_health_state WHERE cluster_id=$1`, b.cluster.ID).
		Scan(&out.State, &out.Enabled, &out.ConsecutiveFailures, &out.ProbedAt, &out.LastSuccessAt, &out.StateChangedAt,
			&verifiedUpdatedAt, &verifiedFingerprint, &successAge)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return ClusterHealthStatus{}, err
	}
	out.VerifiedCurrent = verifiedUpdatedAt != nil && verifiedUpdatedAt.Equal(b.cluster.UpdatedAt) &&
		verifiedFingerprint == b.fingerprint
	if successAge != nil {
		out.SuccessAge = time.Duration(*successAge * float64(time.Second))
	}
	return out, nil
}

// HealthStatus returns the background health recorded for a cluster. It does
// not contact the cluster and applies no caller authorization.
func (m *Module) HealthStatus(ctx context.Context, id int64) (ClusterHealthStatus, error) {
	if m.d == nil || m.d.DB == nil {
		return ClusterHealthStatus{}, errors.New("cluster module is not registered")
	}
	b, err := loadClusterBinding(ctx, m.d.DB, id, false)
	if err != nil {
		return ClusterHealthStatus{}, err
	}
	return loadClusterHealthStatus(ctx, m.d.DB, b)
}

// SetHealthProbing includes or excludes a cluster from background probing.
// Changing it also fences out any probe already in flight. Callers authorize
// and audit the change.
func (m *Module) SetHealthProbing(ctx context.Context, id int64, enabled bool) error {
	if m.d == nil || m.d.DB == nil {
		return errors.New("cluster module is not registered")
	}
	return store.InTx(ctx, m.d.DB, func(tx pgx.Tx) error {
		if _, err := loadClusterBinding(ctx, tx, id, true); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO cluster_health_state (cluster_id,enabled) VALUES ($1,$2)
			ON CONFLICT (cluster_id) DO UPDATE SET enabled=EXCLUDED.enabled,
			generation=cluster_health_state.generation+1,lease_until=NULL,next_probe_at=now(),updated_at=now()`, id, enabled)
		return err
	})
}
