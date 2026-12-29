package auditsource

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
)

// Metadata returns an admitted record only while its request is in retention.
// Authority must grant the actual metadata read, including the source's exact
// namespace and approved fields; an intake grant alone is insufficient.
func (l *Ledger) Metadata(ctx context.Context, a Actor, key auditmetadata.RecordKey) (auditmetadata.Record, error) {
	r, err := transact(ctx, l, a, key.Request.Origin, ReadMetadata, func(tx pgx.Tx) (*auditmetadata.Record, error) {
		data, err := readRetained(ctx, tx, key, false)
		if err != nil || data == nil {
			return nil, err
		}
		return &data.Record, nil
	})
	if err != nil {
		return auditmetadata.Record{}, err
	}
	if r == nil {
		return auditmetadata.Record{}, ErrUnavailable
	}
	return *r, nil
}

type retainedRecord struct {
	approvedMetadata
	annotation       *auditmetadata.ObservationAnnotation
	annotationPolicy bool
}

func readRetained(ctx context.Context, tx pgx.Tx, key auditmetadata.RecordKey, includeAnnotation bool) (*retainedRecord, error) {
	o := key.Request.Origin
	s, err := lockSource(ctx, tx, o)
	if err != nil {
		return nil, err
	}
	if !s.enabled || !identifier.MatchString(key.Request.AuditID) || !slices.Contains(s.Stages, key.Stage) {
		return nil, nil
	}
	digest := requestKey(key.Request.AuditID)
	data := retainedRecord{annotationPolicy: s.Fields.ObservationAnnotations}
	err = tx.QueryRow(ctx, `SELECT r.metadata, CASE WHEN $7::boolean THEN r.observation_annotation END
		FROM audit_offline_records r JOIN audit_offline_requests q
		USING (tenant_id, source_id, cluster_id, request_key)
		WHERE r.tenant_id=$1 AND r.source_id=$2 AND r.cluster_id=$3 AND r.request_key=$4 AND r.stage=$5
		  AND r.state='admitted' AND q.request_at>$6`, o.Tenant, o.Source, o.Cluster, digest[:], string(key.Stage), s.cutoff(),
		includeAnnotation && s.Fields.ObservationAnnotations).Scan(&data.approvedMetadata, &data.annotation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || data.AuditID != key.Request.AuditID || (data.annotation != nil && !data.annotation.Valid()) {
		return nil, ErrUnavailable
	}
	data.Record.Key = key
	return &data, nil
}

type LayerCounts struct {
	Records, Requests, Aggregates int64
}

// Statistics is an operator-only view, not an investigation projection. Intake
// totals are cumulative non-identifying operational counters. Live excludes
// conflicted, unapproved and expired data, including before physical expiry.
type Statistics struct {
	AsOf    time.Time
	Enabled bool
	Intake  IntakeCounts
	Live    LayerCounts
}

func (l *Ledger) Statistics(ctx context.Context, a Actor, o auditmetadata.Origin) (Statistics, error) {
	return transact(ctx, l, a, o, ReadStatistics, func(tx pgx.Tx) (Statistics, error) {
		s, err := lockSource(ctx, tx, o)
		if err != nil {
			return Statistics{}, err
		}
		live, err := refreshLayers(ctx, tx, s)
		return Statistics{AsOf: s.now, Enabled: s.enabled, Intake: s.totals, Live: live}, err
	})
}

// Each live request contributes at most once to a source-local UTC hourly
// bucket by verb and resource type from its earliest admitted lifecycle stage.
// These operational buckets assert no B1 evidence association or causal chain.
func refreshLayers(ctx context.Context, tx pgx.Tx, s sourceState) (LayerCounts, error) {
	o := s.Origin
	var counts LayerCounts
	err := tx.QueryRow(ctx, `WITH live AS (
		SELECT r.request_key, r.stage, r.metadata, q.request_at
		FROM audit_offline_records r JOIN audit_offline_requests q
		USING (tenant_id, source_id, cluster_id, request_key)
		WHERE r.tenant_id=$1 AND r.source_id=$2 AND r.cluster_id=$3
		  AND r.state='admitted' AND q.request_at>$4
	), requests AS (
		SELECT DISTINCT ON (request_key) request_at, metadata FROM live
		ORDER BY request_key, CASE stage WHEN 'RequestReceived' THEN 1 WHEN 'ResponseStarted' THEN 2
		                                       WHEN 'ResponseComplete' THEN 3 ELSE 4 END
	), aggregates AS (
		SELECT DISTINCT date_trunc('hour', request_at AT TIME ZONE 'UTC'), metadata->>'verb',
		                metadata#>>'{target,api_group}', metadata#>>'{target,api_version}', metadata#>>'{target,resource}'
		FROM requests
	)
	UPDATE audit_offline_sources
	SET live_records=(SELECT count(*) FROM live), live_requests=(SELECT count(*) FROM requests),
	    live_aggregates=(SELECT count(*) FROM aggregates)
	WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3
	RETURNING live_records, live_requests, live_aggregates`, o.Tenant, o.Source, o.Cluster, s.cutoff()).
		Scan(&counts.Records, &counts.Requests, &counts.Aggregates)
	return counts, err
}

const maxExpireRequests = 500

// Expire removes approved fields, conflict markers and timestamps for a bounded
// set of expired requests. Exact-key non-reusable tombstones survive expiry so
// a later delivery with a changed timestamp cannot reintroduce the data.
func (l *Ledger) Expire(ctx context.Context, a Actor, o auditmetadata.Origin, limit int) (int64, error) {
	if limit < 1 || limit > maxExpireRequests {
		return 0, ErrInvalid
	}
	return transact(ctx, l, a, o, ExpireMetadata, func(tx pgx.Tx) (int64, error) {
		s, err := lockSource(ctx, tx, o)
		if err != nil {
			return 0, err
		}
		var expired int64
		err = tx.QueryRow(ctx, `WITH due AS (
			SELECT request_key FROM audit_offline_requests
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_at<=$4
			ORDER BY request_at, request_key LIMIT $5
		), removed AS (
			DELETE FROM audit_offline_records r USING due d
			WHERE r.tenant_id=$1 AND r.source_id=$2 AND r.cluster_id=$3 AND r.request_key=d.request_key
		), tombstones AS (
			UPDATE audit_offline_requests q SET request_at=NULL FROM due d
			WHERE q.tenant_id=$1 AND q.source_id=$2 AND q.cluster_id=$3 AND q.request_key=d.request_key
			RETURNING 1
		) SELECT count(*) FROM tombstones`, o.Tenant, o.Source, o.Cluster, s.cutoff(), limit).Scan(&expired)
		if err != nil {
			return 0, err
		}
		_, err = refreshLayers(ctx, tx, s)
		return expired, err
	})
}
