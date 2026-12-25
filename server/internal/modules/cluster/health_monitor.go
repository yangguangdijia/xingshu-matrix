package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/jobs"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const (
	clusterHealthSweepJob = "cluster.health.sweep"
	clusterHealthActor    = "cluster-health-probe"
	clusterHealthJitter   = 0.2
	// Mirrors the tunnel hub's default stale window for agent sessions.
	clusterAgentSessionFreshness = 45 * time.Second
	// Expects cluster_health_state as s and cluster_clusters as c.
	clusterHealthDue = `s.enabled AND (s.lease_until IS NULL OR s.lease_until<now())
		AND (s.next_probe_at<=now() OR s.probe_updated_at IS DISTINCT FROM c.updated_at)`
)

// ClusterHealthOptions tune the background probe. Zero values use the
// defaults; out-of-range values are clamped.
type ClusterHealthOptions struct {
	// Interval is the delay before re-probing a reachable cluster (60s; 10s-1h).
	Interval time.Duration
	// ProbeTimeout bounds one probe (10s; 1s-15s).
	ProbeTimeout time.Duration
	// FailureThreshold consecutive failures mark a cluster unreachable (3; 1-20).
	FailureThreshold int
	// BackoffBase and BackoffMax bound the exponential retry delay after
	// failures (15s and 10m).
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// Concurrency is the number of parallel probes per sweep (8; 1-32).
	Concurrency int
	// BatchSize caps the clusters probed by one sweep (100; 1-500).
	BatchSize int
	// ScanInterval is how often Run looks for due clusters (15s; 1s-5m).
	ScanInterval time.Duration
	// HistoryRetention keeps finished sweep rows in platform_jobs (24h; 1h-30d).
	HistoryRetention time.Duration
	// Alerter receives stored transitions; nil discards them.
	Alerter ClusterHealthAlerter
}

func clampOption[T ~int | ~int64](value, def, low, high T) T {
	if value <= 0 {
		value = def
	}
	return min(max(value, low), high)
}

func (o ClusterHealthOptions) withDefaults() ClusterHealthOptions {
	o.Interval = clampOption(o.Interval, time.Minute, 10*time.Second, time.Hour)
	o.ProbeTimeout = clampOption(o.ProbeTimeout, 10*time.Second, time.Second, 15*time.Second)
	o.FailureThreshold = clampOption(o.FailureThreshold, 3, 1, 20)
	o.BackoffBase = clampOption(o.BackoffBase, 15*time.Second, time.Second, time.Hour)
	o.BackoffMax = clampOption(o.BackoffMax, 10*time.Minute, o.BackoffBase, time.Hour)
	o.Concurrency = clampOption(o.Concurrency, 8, 1, 32)
	o.BatchSize = clampOption(o.BatchSize, 100, 1, 500)
	o.ScanInterval = clampOption(o.ScanInterval, 15*time.Second, time.Second, 5*time.Minute)
	o.HistoryRetention = clampOption(o.HistoryRetention, 24*time.Hour, time.Hour, 30*24*time.Hour)
	return o
}

// ClusterHealthTransition is a stored loss or recovery. It carries no
// credentials or addresses.
type ClusterHealthTransition struct {
	ClusterID           int64
	Cluster             string
	Env                 string
	From                string
	To                  string
	ConsecutiveFailures int
	// Reason is a fixed failure class, empty on recovery.
	Reason  string
	AuditID int64
}

// ClusterHealthAlerter is told about transitions after they are stored.
// Delivery is best effort (the audit chain is the durable record) and
// implementations must honour ctx.
type ClusterHealthAlerter interface {
	ClusterHealthChanged(ctx context.Context, t ClusterHealthTransition)
}

// ClusterHealthQueue is the part of jobs.PgStore the scheduler needs.
type ClusterHealthQueue interface {
	Enqueue(ctx context.Context, req jobs.EnqueueRequest) (int64, error)
}

type clusterProbeResult struct {
	outcome clusterProbeOutcome
	version string
	// reason is a fixed class: raw errors can carry API server URLs.
	reason string
}

// ClusterHealthMonitor runs background probes. It does nothing until a sweep is
// enqueued.
type ClusterHealthMonitor struct {
	module *Module
	opts   ClusterHealthOptions
	probe  func(ctx context.Context, cl *Cluster) clusterProbeResult
}

// RegisterClusterHealthJobs registers the health sweep job on reg and schedules
// nothing. Register before the job worker starts (it reads the job types once),
// then call Run or EnqueueSweep from the wiring that owns real probing.
func RegisterClusterHealthJobs(reg *jobs.Registry, m *Module, opts ClusterHealthOptions) (*ClusterHealthMonitor, error) {
	if reg == nil || m == nil {
		return nil, errors.New("cluster health: a job registry and the cluster module are required")
	}
	h := &ClusterHealthMonitor{module: m, opts: opts.withDefaults()}
	h.probe = h.probeCluster
	if err := reg.Register(clusterHealthSweepJob, h.handleSweep, jobs.HandlerOptions{
		MaxAttempts: 3, Timeout: h.sweepTimeout(), BaseBackoff: 5 * time.Second, MaxBackoff: time.Minute,
	}); err != nil {
		return nil, err
	}
	return h, nil
}

// EnqueueSweep queues one sweep unless one is already unfinished, so replicas
// scheduling at the same time cannot stack probes.
func (h *ClusterHealthMonitor) EnqueueSweep(ctx context.Context, queue ClusterHealthQueue) (bool, error) {
	_, err := queue.Enqueue(ctx, jobs.EnqueueRequest{Type: clusterHealthSweepJob, DedupeKey: clusterHealthSweepJob})
	if errors.Is(err, jobs.ErrDuplicate) {
		return false, nil
	}
	return err == nil, err
}

// Run enqueues a sweep whenever probes are due, until ctx ends. notify may be
// the job worker's Notify. The module never starts it: the application opts in.
func (h *ClusterHealthMonitor) Run(ctx context.Context, queue ClusterHealthQueue, notify func()) {
	if !h.ready() || queue == nil {
		h.log().Error("cluster health scheduling needs a registered cluster module and a job queue")
		return
	}
	ticker := time.NewTicker(h.opts.ScanInterval)
	defer ticker.Stop()
	for {
		if err := h.schedule(ctx, queue, notify); err != nil && ctx.Err() == nil {
			h.log().Warn("schedule cluster health sweep", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *ClusterHealthMonitor) schedule(ctx context.Context, queue ClusterHealthQueue, notify func()) error {
	var due bool
	if err := h.module.d.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cluster_clusters c
		LEFT JOIN cluster_health_state s ON s.cluster_id=c.id
		WHERE s.cluster_id IS NULL OR (`+clusterHealthDue+`))`).Scan(&due); err != nil || !due {
		return err
	}
	queued, err := h.EnqueueSweep(ctx, queue)
	if queued && notify != nil {
		notify()
	}
	return err
}

func (h *ClusterHealthMonitor) ready() bool { return h.module.d != nil && h.module.d.DB != nil }

func (h *ClusterHealthMonitor) log() *slog.Logger {
	if h.module.log != nil {
		return h.module.log
	}
	return slog.Default()
}

func (h *ClusterHealthMonitor) sweepTimeout() time.Duration {
	rounds := (h.opts.BatchSize + h.opts.Concurrency - 1) / h.opts.Concurrency
	return time.Duration(rounds)*(h.opts.ProbeTimeout+5*time.Second) + time.Minute
}

func (h *ClusterHealthMonitor) handleSweep(ctx context.Context, _ *jobs.Job) error {
	if !h.ready() {
		return jobs.Permanent(errors.New("cluster health: cluster module is not registered"))
	}
	// platform_jobs has no retention of its own, and sweeps are periodic.
	if _, err := h.module.d.DB.Exec(ctx, `DELETE FROM platform_jobs WHERE type=$1 AND status='succeeded'
		AND finished_at<now()-make_interval(secs => $2)`, clusterHealthSweepJob, h.opts.HistoryRetention.Seconds()); err != nil {
		h.log().Warn("prune cluster health sweep history", "error", err)
	}
	ids, err := h.dueClusters(ctx)
	if err != nil {
		return err
	}
	return h.probeAll(ctx, ids)
}

func (h *ClusterHealthMonitor) dueClusters(ctx context.Context) ([]int64, error) {
	db := h.module.d.DB
	if _, err := db.Exec(ctx, `INSERT INTO cluster_health_state (cluster_id)
		SELECT id FROM cluster_clusters WHERE true ON CONFLICT (cluster_id) DO NOTHING`); err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, `SELECT s.cluster_id FROM cluster_health_state s
		JOIN cluster_clusters c ON c.id=s.cluster_id
		WHERE `+clusterHealthDue+` ORDER BY s.next_probe_at,s.cluster_id LIMIT $1`, h.opts.BatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (h *ClusterHealthMonitor) probeAll(ctx context.Context, ids []int64) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	slots := make(chan struct{}, h.opts.Concurrency)
	for _, id := range ids {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(id int64) {
			var err error
			defer func() {
				// The worker only recovers panics on the handler goroutine.
				if p := recover(); p != nil {
					err = fmt.Errorf("cluster %d health probe panic: %v", id, p)
				}
				if err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
				<-slots
				wg.Done()
			}()
			err = h.probeOne(ctx, id)
		}(id)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return first
}

// claim takes the per-cluster probe lease and bumps the generation, so a later
// claim (or a disable) fences out this probe's result.
func (h *ClusterHealthMonitor) claim(ctx context.Context, id int64) (int64, bool, error) {
	var generation int64
	err := h.module.d.DB.QueryRow(ctx, `UPDATE cluster_health_state s SET generation=s.generation+1,
		lease_until=now()+make_interval(secs => $2),updated_at=now()
		FROM cluster_clusters c
		WHERE s.cluster_id=$1 AND c.id=s.cluster_id AND `+clusterHealthDue+`
		RETURNING s.generation`, id, (h.opts.ProbeTimeout + 30*time.Second).Seconds()).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return generation, true, nil
}

func (h *ClusterHealthMonitor) probeOne(ctx context.Context, id int64) error {
	generation, claimed, err := h.claim(ctx, id)
	if err != nil || !claimed {
		return err
	}
	probed, err := loadClusterBinding(ctx, h.module.d.DB, id, false)
	if errors.Is(err, app.ErrClusterNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	result := h.probe(ctx, probed.cluster)
	if ctx.Err() != nil {
		// Shutdown or a lost job lease says nothing about the cluster.
		return ctx.Err()
	}
	transition, err := h.commit(ctx, probed, generation, result)
	if err != nil {
		return err
	}
	if transition != nil {
		h.log().Info("cluster health changed", "cluster_id", transition.ClusterID,
			"from", transition.From, "to", transition.To, "reason", transition.Reason)
		h.alert(ctx, *transition)
	}
	return nil
}

// probeCluster goes through the registered-cluster client path, so the outbound
// policy and layered transport timeouts apply to background probes too.
func (h *ClusterHealthMonitor) probeCluster(ctx context.Context, cl *Cluster) clusterProbeResult {
	m := h.module
	attempt, cancel := context.WithTimeout(ctx, h.opts.ProbeTimeout)
	defer cancel()
	agent := cl.ConnectMode == app.ClusterConnectAgent
	if !agent {
		// A keyring problem on this replica is not a cluster outage.
		if m.d.Crypto == nil {
			return clusterProbeResult{outcome: clusterProbeInconclusive, reason: "credentials_unavailable"}
		}
		if _, err := m.d.Crypto.Decrypt(cl.encKubeconfig); err != nil {
			return clusterProbeResult{outcome: clusterProbeInconclusive, reason: "credentials_unavailable"}
		}
	}
	var version string
	kc, err := m.kube(attempt, cl)
	building := err != nil
	switch {
	case err == nil:
		version, err = serverVersion(attempt, kc.cs)
	case agent && !errors.Is(err, app.ErrClusterOffline):
		return clusterProbeResult{outcome: clusterProbeInconclusive, reason: "tunnel_unavailable"}
	}
	if err == nil {
		return clusterProbeResult{outcome: clusterProbeReachable, version: truncateRunes(version, 64)}
	}
	if errors.Is(err, app.ErrClusterOffline) {
		if fresh, lookupErr := h.agentSessionFresh(ctx, cl.ID); lookupErr != nil || fresh {
			return clusterProbeResult{outcome: clusterProbeInconclusive, reason: "relay_unavailable"}
		}
	}
	return clusterProbeResult{outcome: clusterProbeFailed, reason: clusterProbeReason(attempt, err, building)}
}

// agentSessionFresh reports whether some replica holds a live tunnel, in which
// case "offline" only means this replica cannot relay to it.
func (h *ClusterHealthMonitor) agentSessionFresh(ctx context.Context, id int64) (bool, error) {
	var fresh bool
	err := h.module.d.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cluster_agent_sessions
		WHERE cluster_id=$1 AND seen_at>now()-make_interval(secs => $2))`, id, clusterAgentSessionFreshness.Seconds()).Scan(&fresh)
	return fresh, err
}

func clusterProbeReason(attempt context.Context, err error, building bool) string {
	switch {
	case errors.Is(attempt.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errBlockedClusterServer), errors.Is(err, errClusterProxy),
		errors.Is(err, errInvalidClusterServer), errors.Is(err, errKubeconfigProxy):
		return "policy_blocked"
	case errors.Is(err, errClusterDNS):
		return "dns"
	case errors.Is(err, errClusterDial):
		return "connect"
	case errors.Is(err, app.ErrClusterOffline):
		return "agent_offline"
	case apierrors.IsUnauthorized(err), apierrors.IsForbidden(err):
		return "auth_rejected"
	case building:
		return "client_config"
	default:
		return "request_failed"
	}
}

func (h *ClusterHealthMonitor) nextDelay(outcome clusterProbeOutcome, failures int) time.Duration {
	if outcome != clusterProbeFailed {
		return h.opts.Interval
	}
	return jobs.Backoff(failures, h.opts.BackoffBase, h.opts.BackoffMax, clusterHealthJitter, rand.Float64())
}

// commit stores one probe result. Under the cluster row lock it re-reads the
// binding and the claim: a deleted, disabled, superseded or reconfigured cluster
// discards the result without writing health, status or audit data.
func (h *ClusterHealthMonitor) commit(ctx context.Context, probed clusterBinding, generation int64, result clusterProbeResult) (*ClusterHealthTransition, error) {
	var transition *ClusterHealthTransition
	id := probed.cluster.ID
	err := store.InTx(ctx, h.module.d.DB, func(tx pgx.Tx) error {
		current, err := loadClusterBinding(ctx, tx, id, true)
		if errors.Is(err, app.ErrClusterNotFound) {
			return nil // the state row is removed with the cluster
		}
		if err != nil {
			return err
		}
		var (
			prev             clusterHealthRecord
			claimed          int64
			enabled          bool
			probeUpdatedAt   *time.Time
			probeFingerprint string
		)
		err = tx.QueryRow(ctx, `SELECT state,consecutive_failures,generation,enabled,probe_updated_at,probe_fingerprint
			FROM cluster_health_state WHERE cluster_id=$1 FOR UPDATE`, id).
			Scan(&prev.State, &prev.Failures, &claimed, &enabled, &probeUpdatedAt, &probeFingerprint)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if claimed != generation || !enabled {
			return nil // a newer claim or a disable owns the row now
		}
		if !current.cluster.UpdatedAt.Equal(probed.cluster.UpdatedAt) || current.fingerprint != probed.fingerprint {
			_, err = tx.Exec(ctx, `UPDATE cluster_health_state SET lease_until=NULL,updated_at=now() WHERE cluster_id=$1`, id)
			return err
		}
		if probeUpdatedAt == nil || !probeUpdatedAt.Equal(current.cluster.UpdatedAt) || probeFingerprint != current.fingerprint {
			prev.Failures = 0 // failures against another configuration do not count
		}
		next, flipped := advanceClusterHealth(prev, result.outcome, h.opts.FailureThreshold)
		if _, err = tx.Exec(ctx, `UPDATE cluster_health_state SET state=$2::varchar,consecutive_failures=$3,
			probe_updated_at=$4::timestamptz,probe_fingerprint=$5::varchar,
			verified_updated_at=CASE WHEN $6::boolean THEN $4::timestamptz ELSE verified_updated_at END,
			verified_fingerprint=CASE WHEN $6::boolean THEN $5::varchar ELSE verified_fingerprint END,
			last_success_at=CASE WHEN $6::boolean THEN now() ELSE last_success_at END,
			probed_at=CASE WHEN $7::boolean THEN now() ELSE probed_at END,
			state_changed_at=CASE WHEN state<>$2::varchar THEN now() ELSE state_changed_at END,
			last_error=$8,next_probe_at=now()+make_interval(secs => $9),lease_until=NULL,updated_at=now()
			WHERE cluster_id=$1`,
			id, next.State, next.Failures, current.cluster.UpdatedAt, current.fingerprint,
			result.outcome == clusterProbeReachable, result.outcome != clusterProbeInconclusive,
			result.reason, h.nextDelay(result.outcome, next.Failures).Seconds()); err != nil {
			return err
		}
		if result.outcome == clusterProbeReachable ||
			(result.outcome == clusterProbeFailed && next.State == ClusterHealthUnreachable) {
			status, message := "connected", ""
			if next.State == ClusterHealthUnreachable {
				status = "error"
				message = fmt.Sprintf("background health probe failed %d times in a row: %s", next.Failures, result.reason)
			}
			// updated_at stays put: a health write must not invalidate the binding.
			if _, err = tx.Exec(ctx, `UPDATE cluster_clusters SET status=$2,last_error=$3,
				version=CASE WHEN $4::varchar='' THEN version ELSE $4::varchar END,checked_at=now() WHERE id=$1`,
				id, status, message, result.version); err != nil {
				return err
			}
		}
		if !flipped {
			return nil
		}
		auditID, err := audit.WriteChained(ctx, tx,
			clusterHealthAudit(current.cluster, prev.State, next, result, h.opts.FailureThreshold))
		if err != nil {
			return err
		}
		transition = &ClusterHealthTransition{ClusterID: id, Cluster: current.cluster.Name, Env: current.cluster.Env,
			From: prev.State, To: next.State, ConsecutiveFailures: next.Failures, Reason: result.reason, AuditID: auditID}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return transition, nil
}

// clusterHealthAudit describes a flip without kubeconfigs, tokens or API server
// addresses.
func clusterHealthAudit(cl *Cluster, from string, next clusterHealthRecord, result clusterProbeResult, threshold int) audit.Entry {
	action, outcome := "cluster.health.unreachable", audit.ResultFailure
	detail := map[string]any{"cluster": cl.Name, "env": cl.Env, "connect_mode": cl.ConnectMode,
		"from": from, "to": next.State, "consecutive_failures": next.Failures, "failure_threshold": threshold,
		"config_updated_at": cl.UpdatedAt.UTC().Format(time.RFC3339Nano)}
	if next.State == ClusterHealthHealthy {
		action, outcome = "cluster.health.recovered", audit.ResultSuccess
		detail["version"] = result.version
	} else {
		detail["reason"] = result.reason
	}
	raw, _ := json.Marshal(detail)
	return audit.Entry{Username: clusterHealthActor, Resource: "cluster", ResourceID: fmt.Sprint(cl.ID),
		Action: action, Result: outcome, Detail: raw}
}

func (h *ClusterHealthMonitor) alert(ctx context.Context, t ClusterHealthTransition) {
	if h.opts.Alerter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	defer func() {
		if recover() != nil {
			h.log().Error("cluster health alerter panicked", "cluster_id", t.ClusterID)
		}
	}()
	h.opts.Alerter.ClusterHealthChanged(ctx, t)
}
