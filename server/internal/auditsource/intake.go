package auditsource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
)

// IntakeCounts count dispositions seen by the operator, not visible evidence.
// Replays, conflicts and expired deliveries never increment live layer counts.
type IntakeCounts struct {
	Inputs, Unbound, Malformed, Missing, Unsupported, UnknownScope, ExcludedNamespace int64
	TargetNotApplicable, ResponseNotApplicable                                        int64
	Expired, Replays, Conflicts, ShapeConflicts                                       int64
}

func (c *IntakeCounts) add(d IntakeCounts) {
	c.Inputs += d.Inputs
	c.Unbound += d.Unbound
	c.Malformed += d.Malformed
	c.Missing += d.Missing
	c.Unsupported += d.Unsupported
	c.UnknownScope += d.UnknownScope
	c.ExcludedNamespace += d.ExcludedNamespace
	c.TargetNotApplicable += d.TargetNotApplicable
	c.ResponseNotApplicable += d.ResponseNotApplicable
	c.Expired += d.Expired
	c.Replays += d.Replays
	c.Conflicts += d.Conflicts
	c.ShapeConflicts += d.ShapeConflicts
}

type Batch struct {
	Envelope auditmetadata.Envelope
	Rows     []auditmetadata.Input
}

// Import is an explicit operation on an approved offline lane. Rows must be
// attributed outside their event bytes. The caller keeps Batch immutable for
// the duration of Import. No disallowed field or raw body is sent to PostgreSQL.
func (l *Ledger) Import(ctx context.Context, a Actor, batch Batch) (IntakeCounts, error) {
	o := batch.Envelope.Origin
	if batch.Envelope.Version != ImportVersion || len(batch.Rows) == 0 || len(batch.Rows) > MaxBatchRows {
		return IntakeCounts{}, ErrInvalid
	}
	remaining := maxBatchBytes
	for _, row := range batch.Rows {
		if len(row.Event) > remaining {
			return IntakeCounts{}, ErrInvalid
		}
		remaining -= len(row.Event)
	}
	return transact(ctx, l, a, o, ImportMetadata, func(tx pgx.Tx) (IntakeCounts, error) {
		s, err := lockSource(ctx, tx, o)
		if err != nil || !s.enabled || s.Version != batch.Envelope.Version {
			return IntakeCounts{}, ErrUnavailable
		}
		return importRows(ctx, tx, s, batch)
	})
}

func importRows(ctx context.Context, tx pgx.Tx, s sourceState, batch Batch) (IntakeCounts, error) {
	binding := s.binding()
	var counts IntakeCounts
	for _, row := range batch.Rows {
		if row.Envelope != batch.Envelope || row.Namespace != s.Namespace {
			counts.Inputs++
			counts.Unbound++
			continue
		}
		record, status, c, err := auditmetadata.Classify(binding, row)
		if err != nil {
			return IntakeCounts{}, err
		}
		if err := applyClassified(ctx, tx, s, record, status, c, &counts, auditmetadata.ObservationAnnotation{}); err != nil {
			return IntakeCounts{}, err
		}
	}
	return counts, finishImport(ctx, tx, s, counts)
}

func applyClassified(ctx context.Context, tx pgx.Tx, s sourceState, record auditmetadata.Record, status auditmetadata.InputDisposition, c auditmetadata.Counts, counts *IntakeCounts, annotation auditmetadata.ObservationAnnotation) error {
	counts.add(IntakeCounts{
		Inputs: int64(c.Inputs), Unbound: int64(c.Unbound), Malformed: int64(c.Malformed), Missing: int64(c.Missing),
		Unsupported: int64(c.Unsupported), UnknownScope: int64(c.UnknownScope), ExcludedNamespace: int64(c.ExcludedNamespace),
		TargetNotApplicable: int64(c.TargetNotApplicable), ResponseNotApplicable: int64(c.ResponseNotApplicable),
	})
	if status == auditmetadata.Unkeyed {
		return nil
	}
	if record.RequestAt.After(s.now) || record.StageAt.Before(record.RequestAt) || record.StageAt.After(s.now) {
		if status == auditmetadata.Admitted {
			counts.Malformed++
		}
		return nil
	}
	return persistRecord(ctx, tx, s, record, status, counts, annotation)
}

func finishImport(ctx context.Context, tx pgx.Tx, s sourceState, counts IntakeCounts) error {
	o := s.Origin
	s.totals.add(counts)
	_, err := tx.Exec(ctx, `UPDATE audit_offline_sources SET intake_totals=$4
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster, s.totals)
	if err != nil {
		return err
	}
	_, err = refreshLayers(ctx, tx, s)
	return err
}

const (
	admitted      = "admitted"
	blocked       = "blocked"
	shapeBlocked  = "shape_blocked"
	conflict      = "conflict"
	shapeConflict = "shape_conflict"
)

func (s sourceState) projected(r auditmetadata.Record) auditmetadata.Record {
	if !s.Fields.ObjectName {
		r.Target.Name = ""
	}
	if !s.Fields.Subresource {
		r.Target.Subresource = ""
	}
	if !s.Fields.ResponseCode {
		r.ResponseCode = 0
	}
	return r
}

type approvedMetadata struct {
	AuditID string `json:"audit_id"`
	auditmetadata.Record
}

func requestKey(id string) [32]byte { return sha256.Sum256([]byte(id)) }

func persistRecord(ctx context.Context, tx pgx.Tx, s sourceState, r auditmetadata.Record, disposition auditmetadata.InputDisposition, c *IntakeCounts, annotation auditmetadata.ObservationAnnotation) error {
	o := s.Origin
	key := requestKey(r.Key.Request.AuditID)
	at := r.RequestAt.Truncate(time.Microsecond)
	if disposition != auditmetadata.Admitted && !at.After(s.cutoff()) {
		c.Expired++
		return nil
	}
	var earliest *time.Time
	err := tx.QueryRow(ctx, `SELECT request_at FROM audit_offline_requests
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_key=$4`, o.Tenant, o.Source, o.Cluster, key[:]).Scan(&earliest)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		var keep *time.Time
		if at.After(s.cutoff()) {
			keep = &at
		}
		_, err = tx.Exec(ctx, `INSERT INTO audit_offline_requests (tenant_id, source_id, cluster_id, request_key, request_at)
			VALUES ($1,$2,$3,$4,$5)`, o.Tenant, o.Source, o.Cluster, key[:], keep)
		if err != nil {
			return err
		}
		earliest = keep
	case err != nil:
		return err
	case earliest != nil && at.Before(*earliest):
		if !at.After(s.cutoff()) {
			if err := purgeRequest(ctx, tx, o, key[:]); err != nil {
				return err
			}
			earliest = nil
		} else {
			_, err = tx.Exec(ctx, `UPDATE audit_offline_requests SET request_at=$5
				WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_key=$4`, o.Tenant, o.Source, o.Cluster, key[:], at)
			if err != nil {
				return err
			}
			earliest = &at
		}
	}
	if earliest == nil || !earliest.After(s.cutoff()) {
		c.Expired++
		return nil
	}

	stage := string(r.Key.Stage)
	var state string
	var priorDigest []byte
	err = tx.QueryRow(ctx, `SELECT state, approved_digest FROM audit_offline_records
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_key=$4 AND stage=$5`,
		o.Tenant, o.Source, o.Cluster, key[:], stage).Scan(&state, &priorDigest)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	next := admitted
	var digest []byte
	var metadata any
	switch disposition {
	case auditmetadata.Admitted:
		approved := approvedMetadata{AuditID: r.Key.Request.AuditID, Record: s.projected(r)}
		body, err := json.Marshal(approved)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(body)
		digest, metadata = sum[:], json.RawMessage(body)
	case auditmetadata.ShapeBlocked:
		next = shapeBlocked
	case auditmetadata.ScopeBlocked:
		next = blocked
	default:
		return ErrInvalid
	}
	if state == "" {
		var provenance any
		if next == admitted && s.Fields.ObservationAnnotations && !annotation.Empty() {
			provenance = annotation
		}
		_, err := tx.Exec(ctx, `INSERT INTO audit_offline_records
			(tenant_id, source_id, cluster_id, request_key, stage, state, approved_digest, metadata, observation_annotation)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, o.Tenant, o.Source, o.Cluster, key[:], stage, next, digest, metadata, provenance)
		return err
	}
	switch {
	case state == shapeConflict || (state == conflict && next != shapeBlocked):
		return nil
	case state == admitted && next == admitted && bytes.Equal(priorDigest, digest):
		c.Replays++
		return nil
	case state == shapeBlocked && next == blocked:
		return nil
	case state == next && next != admitted:
		return nil
	case state == shapeBlocked || next == shapeBlocked:
		if state == admitted || state == conflict || next == admitted {
			next = shapeConflict
		}
	case state == admitted || next == admitted:
		next = conflict
	}
	if next == conflict || next == shapeConflict {
		if state != conflict {
			c.Conflicts++
		}
		if next == shapeConflict {
			c.ShapeConflicts++
		}
	}
	// Never replace the first approved metadata or digest with a competitor.
	_, err = tx.Exec(ctx, `UPDATE audit_offline_records SET state=$6, observation_annotation=NULL
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_key=$4 AND stage=$5`,
		o.Tenant, o.Source, o.Cluster, key[:], stage, next)
	return err
}

func purgeRequest(ctx context.Context, tx pgx.Tx, o auditmetadata.Origin, key []byte) error {
	if _, err := tx.Exec(ctx, `DELETE FROM audit_offline_records
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_key=$4`, o.Tenant, o.Source, o.Cluster, key); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE audit_offline_requests SET request_at=NULL
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND request_key=$4`, o.Tenant, o.Source, o.Cluster, key)
	return err
}
