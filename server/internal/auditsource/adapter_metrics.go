package auditsource

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
)

// OfflineMetrics describes one authorized offline source. Segment and gap
// figures only cover unexpired manifests; source counters are cumulative.
// Delay samples cover successful segment transactions (including replay), not
// individual evidence visibility. Nil durations mean that no sample exists.
type OfflineMetrics struct {
	AsOf                                                            time.Time
	Active                                                          bool
	OpenExports, PendingRows                                        int64
	OldestPendingAge                                                *time.Duration
	MissingRows, DiscardedRows, StoppedRows, ResubmittedMissingRows int64
	BackpressureTotal, ExpiredPendingRowsTotal                      int64
	ReportedMissingTotal, DiscardedTotal, StoppedTotal              int64
	MetadataMissingTotal                                            int64
	LatencySamples                                                  int64
	LatencyP50, LatencyP95                                          *time.Duration
}

// OfflineStatistics is deliberately not part of the shared metrics endpoint.
func (l *Ledger) OfflineStatistics(ctx context.Context, a Actor, o auditmetadata.Origin) (OfflineMetrics, error) {
	return transact(ctx, l, a, o, ReadOfflineMetrics, func(tx pgx.Tx) (OfflineMetrics, error) {
		if l.auth.LockSource(ctx, tx, a, o, ReadStatistics) != nil {
			return OfflineMetrics{}, ErrUnavailable
		}
		s, active, err := offlineSource(ctx, tx, o, false)
		if err != nil {
			return OfflineMetrics{}, err
		}
		m := OfflineMetrics{AsOf: s.now, Active: active, MetadataMissingTotal: s.totals.Missing}
		var oldest *time.Time
		var p50, p95 *int64
		err = tx.QueryRow(ctx, `WITH manifests AS (
			SELECT export_id, observed_at, declared_rows-next_offset AS remaining, state FROM audit_offline_exports
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND observed_at>$4
		), backlog AS (
			SELECT count(*) FILTER (WHERE state='open') AS opened,
			       COALESCE(sum(remaining) FILTER (WHERE state='open'),0) AS pending,
			       min(observed_at) FILTER (WHERE state='open') AS oldest,
			       COALESCE(sum(remaining) FILTER (WHERE state='stopped'),0) AS stopped
			FROM manifests
		), segments AS (
			SELECT disposition,row_count,replayed_at,
			       (EXTRACT(EPOCH FROM ((COALESCE(replayed_at,confirmed_at))-observed_at))*1000000)::bigint AS delay_us
			FROM audit_offline_segments JOIN manifests USING (export_id)
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3
		), stats AS (
			SELECT COALESCE(sum(row_count) FILTER (WHERE disposition='missing' AND replayed_at IS NULL),0) AS missing,
			       COALESCE(sum(row_count) FILTER (WHERE disposition='discarded'),0) AS discarded,
			       COALESCE(sum(row_count) FILTER (WHERE replayed_at IS NOT NULL),0) AS resent,
			       count(*) FILTER (WHERE disposition='imported' OR replayed_at IS NOT NULL) AS samples,
			       percentile_disc(0.5) WITHIN GROUP (ORDER BY delay_us) FILTER (WHERE disposition='imported' OR replayed_at IS NOT NULL) AS p50,
			       percentile_disc(0.95) WITHIN GROUP (ORDER BY delay_us) FILTER (WHERE disposition='imported' OR replayed_at IS NOT NULL) AS p95
			FROM segments
		)
		SELECT opened,pending,oldest,stopped,missing,discarded,resent,samples,p50,p95,
		       offline_backpressure_total,offline_expired_pending_total + COALESCE((
		           SELECT sum(declared_rows-next_offset) FROM audit_offline_exports
		           WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND state='open' AND observed_at<=$4
		       ),0),offline_reported_missing_total,offline_discarded_total,offline_stopped_total
		FROM backlog,stats,audit_offline_sources WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`,
			o.Tenant, o.Source, o.Cluster, s.cutoff()).Scan(&m.OpenExports, &m.PendingRows, &oldest, &m.StoppedRows,
			&m.MissingRows, &m.DiscardedRows, &m.ResubmittedMissingRows, &m.LatencySamples, &p50, &p95, &m.BackpressureTotal, &m.ExpiredPendingRowsTotal,
			&m.ReportedMissingTotal, &m.DiscardedTotal, &m.StoppedTotal)
		if err != nil {
			return OfflineMetrics{}, err
		}
		if oldest != nil {
			age := s.now.Sub(*oldest)
			m.OldestPendingAge = &age
		}
		if p50 != nil {
			v := time.Duration(*p50) * time.Microsecond
			m.LatencyP50 = &v
		}
		if p95 != nil {
			v := time.Duration(*p95) * time.Microsecond
			m.LatencyP95 = &v
		}
		return m, nil
	})
}

// ExpireOffline is explicit, bounded housekeeping. It purges segment receipts
// and timestamps but leaves a UUID marker so the same export cannot reappear.
// This is independent of the existing evidence expiry of the source ledger.
func (l *Ledger) ExpireOffline(ctx context.Context, a Actor, o auditmetadata.Origin, limit int32) (int64, error) {
	if limit < 1 || limit > maxOpenExports {
		return 0, ErrInvalid
	}
	return transact(ctx, l, a, o, ExpireOfflineExports, func(tx pgx.Tx) (int64, error) {
		if l.auth.LockSource(ctx, tx, a, o, ExpireMetadata) != nil {
			return 0, ErrUnavailable
		}
		s, _, err := offlineSource(ctx, tx, o, false)
		if err != nil {
			return 0, err
		}
		var expired, pending int64
		err = tx.QueryRow(ctx, `WITH due AS (
			SELECT export_id,state,declared_rows-next_offset AS remaining FROM audit_offline_exports
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND observed_at<=$4
			ORDER BY observed_at,export_id LIMIT $5
		), removed AS (
			DELETE FROM audit_offline_segments r USING due d
			WHERE r.tenant_id=$1 AND r.source_id=$2 AND r.cluster_id=$3 AND r.export_id=d.export_id
		), retired AS (
			UPDATE audit_offline_exports e SET state='expired',observed_at=NULL,declared_rows=0,next_offset=0 FROM due d
			WHERE e.tenant_id=$1 AND e.source_id=$2 AND e.cluster_id=$3 AND e.export_id=d.export_id
			RETURNING d.state,d.remaining
		) SELECT count(*),COALESCE(sum(remaining) FILTER (WHERE state='open'),0) FROM retired`,
			o.Tenant, o.Source, o.Cluster, s.cutoff(), limit).Scan(&expired, &pending)
		if err != nil {
			return 0, err
		}
		if pending > 0 {
			_, err = tx.Exec(ctx, `UPDATE audit_offline_sources SET offline_expired_pending_total=offline_expired_pending_total+$4
				WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster, pending)
		}
		return expired, err
	})
}
