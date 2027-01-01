package auditsource

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
)

var (
	ErrBackpressure   = errors.New("offline audit backlog quota reached")
	ErrCheckpoint     = errors.New("offline audit checkpoint does not match")
	ErrOutcomeUnknown = errors.New("offline audit commit outcome not confirmed; inspect checkpoint")
)

const (
	SwitchOfflineAdapter  Operation = "switch_offline_adapter"
	RegisterOfflineExport Operation = "register_offline_export"
	ReadOfflineCheckpoint Operation = "read_offline_checkpoint"
	ImportOfflineSegment  Operation = "import_offline_segment"
	StopOfflineExport     Operation = "stop_offline_export"
	ReportOfflineGap      Operation = "report_offline_gap"
	ReplayOfflineGap      Operation = "replay_offline_gap"
	ReadOfflineMetrics    Operation = "read_offline_metrics"
	ExpireOfflineExports  Operation = "expire_offline_exports"

	maxExportRows      = 10000
	maxPendingRows     = 20000
	maxOpenExports     = 16
	maxRetainedExports = 128
	maxExportMarkers   = 10000
)

// OfflineExport identifies a trusted immutable export. Its random UUID and
// its offsets must not be derived from or reused for another input corpus.
// The caller retains the data and must attest the count and ordered slots.
type OfflineExport struct {
	Envelope   auditmetadata.Envelope
	ID         [16]byte
	ObservedAt time.Time
	Rows       int32
}

type OfflineRef struct {
	Origin auditmetadata.Origin
	ID     [16]byte
}

type OfflineCheckpoint struct {
	Next, Rows int32
	State      string
}

func exportArgs(ref OfflineRef) []any {
	o := ref.Origin
	return []any{o.Tenant, o.Source, o.Cluster, pgtype.UUID{Bytes: ref.ID, Valid: true}}
}

func validRef(ref OfflineRef) bool { return ref.ID != [16]byte{} }

// SwitchOffline couples the adapter switch to the existing source switch. A
// source must be enabled first; turning this adapter off leaves its data and
// checkpoints intact. Turning the source off blocks both import entry points.
func (l *Ledger) SwitchOffline(ctx context.Context, a Actor, o auditmetadata.Origin, enabled bool) error {
	_, err := transact(ctx, l, a, o, SwitchOfflineAdapter, func(tx pgx.Tx) (struct{}, error) {
		if l.auth.LockSource(ctx, tx, a, o, SwitchSource) != nil {
			return struct{}{}, ErrUnavailable
		}
		tag, err := tx.Exec(ctx, `UPDATE audit_offline_sources SET offline_adapter_enabled=$4
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND (NOT $4 OR enabled)`, o.Tenant, o.Source, o.Cluster, enabled)
		if err != nil || tag.RowsAffected() != 1 {
			return struct{}{}, ErrUnavailable
		}
		return struct{}{}, nil
	})
	return err
}

func offlineSource(ctx context.Context, tx pgx.Tx, o auditmetadata.Origin, requireActive bool) (sourceState, bool, error) {
	s, err := lockSource(ctx, tx, o)
	if err != nil {
		return sourceState{}, false, err
	}
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT offline_adapter_enabled FROM audit_offline_sources
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster).Scan(&enabled)
	active := enabled && s.enabled
	if err != nil || (requireActive && !active) {
		return sourceState{}, false, ErrUnavailable
	}
	return s, active, nil
}

func loadCheckpoint(ctx context.Context, tx pgx.Tx, ref OfflineRef) (OfflineCheckpoint, *time.Time, error) {
	var p OfflineCheckpoint
	var seen *time.Time
	err := tx.QueryRow(ctx, `SELECT next_offset, declared_rows, state, observed_at FROM audit_offline_exports
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND export_id=$4`, exportArgs(ref)...).
		Scan(&p.Next, &p.Rows, &p.State, &seen)
	return p, seen, err
}

func liveExport(seen *time.Time, s sourceState) bool { return seen != nil && seen.After(s.cutoff()) }

// BeginOffline registers a manifest without reading or accepting payloads. An
// identical retry returns the persisted checkpoint; TTL is never refreshed.
func (l *Ledger) BeginOffline(ctx context.Context, a Actor, manifest OfflineExport) (OfflineCheckpoint, error) {
	ref := OfflineRef{Origin: manifest.Envelope.Origin, ID: manifest.ID}
	if !validRef(ref) || manifest.Envelope.Version != ImportVersion || manifest.Rows < 1 || manifest.Rows > maxExportRows || manifest.ObservedAt.IsZero() {
		return OfflineCheckpoint{}, ErrInvalid
	}
	at := manifest.ObservedAt.UTC().Truncate(time.Microsecond)
	type result struct {
		checkpoint OfflineCheckpoint
		paused     bool
	}
	r, err := transact(ctx, l, a, ref.Origin, RegisterOfflineExport, func(tx pgx.Tx) (result, error) {
		s, _, err := offlineSource(ctx, tx, ref.Origin, true)
		if err != nil || s.Version != manifest.Envelope.Version {
			return result{}, ErrUnavailable
		}
		p, seen, err := loadCheckpoint(ctx, tx, ref)
		if err == nil {
			if !liveExport(seen, s) || p.Rows != manifest.Rows || !seen.Equal(at) {
				return result{}, ErrCheckpoint
			}
			return result{checkpoint: p}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return result{}, err
		}
		if !at.After(s.cutoff()) || at.After(s.now) {
			return result{}, ErrInvalid
		}
		o := ref.Origin
		var markers, retained, opened, pending int64
		err = tx.QueryRow(ctx, `SELECT count(*), count(observed_at), count(*) FILTER (WHERE state='open' AND observed_at>$4),
			COALESCE(sum(declared_rows-next_offset) FILTER (WHERE state='open' AND observed_at>$4), 0)
			FROM audit_offline_exports WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`,
			o.Tenant, o.Source, o.Cluster, s.cutoff()).Scan(&markers, &retained, &opened, &pending)
		if err != nil {
			return result{}, err
		}
		if markers >= maxExportMarkers || retained >= maxRetainedExports || opened >= maxOpenExports || pending+int64(manifest.Rows) > maxPendingRows {
			_, err = tx.Exec(ctx, `UPDATE audit_offline_sources SET offline_backpressure_total=offline_backpressure_total+1
				WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster)
			return result{paused: true}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO audit_offline_exports
			(tenant_id,source_id,cluster_id,export_id,observed_at,declared_rows,state) VALUES ($1,$2,$3,$4,$5,$6,'open')`,
			append(exportArgs(ref), at, manifest.Rows)...)
		return result{checkpoint: OfflineCheckpoint{Rows: manifest.Rows, State: "open"}}, err
	})
	if err != nil {
		return OfflineCheckpoint{}, err
	}
	if r.paused {
		return OfflineCheckpoint{}, ErrBackpressure
	}
	return r.checkpoint, nil
}

// OfflineProgress is a read under current source authority; a caller with an
// unknown write outcome must reconcile here rather than assuming consumption.
func (l *Ledger) OfflineProgress(ctx context.Context, a Actor, ref OfflineRef) (OfflineCheckpoint, error) {
	if !validRef(ref) {
		return OfflineCheckpoint{}, ErrInvalid
	}
	p, err := transact(ctx, l, a, ref.Origin, ReadOfflineCheckpoint, func(tx pgx.Tx) (*OfflineCheckpoint, error) {
		s, _, err := offlineSource(ctx, tx, ref.Origin, false)
		if err != nil {
			return nil, err
		}
		p, seen, err := loadCheckpoint(ctx, tx, ref)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !liveExport(seen, s)) {
			return nil, nil
		}
		return &p, err
	})
	if err != nil {
		return OfflineCheckpoint{}, err
	}
	if p == nil {
		return OfflineCheckpoint{}, ErrUnavailable
	}
	return *p, nil
}

// StopOffline abandons the unconsumed tail, without deleting prior evidence or
// making the tail replayable. Pausing an entire source instead retains positions.
func (l *Ledger) StopOffline(ctx context.Context, a Actor, ref OfflineRef, expected int32) (OfflineCheckpoint, error) {
	if !validRef(ref) || expected < 0 {
		return OfflineCheckpoint{}, ErrInvalid
	}
	return transact(ctx, l, a, ref.Origin, StopOfflineExport, func(tx pgx.Tx) (OfflineCheckpoint, error) {
		s, _, err := offlineSource(ctx, tx, ref.Origin, false)
		if err != nil {
			return OfflineCheckpoint{}, err
		}
		p, seen, err := loadCheckpoint(ctx, tx, ref)
		if err != nil || !liveExport(seen, s) {
			return OfflineCheckpoint{}, ErrUnavailable
		}
		if p.Next != expected || p.State == "complete" {
			return OfflineCheckpoint{}, ErrCheckpoint
		}
		if p.State == "stopped" {
			return p, nil
		}
		tag, err := tx.Exec(ctx, `UPDATE audit_offline_exports SET state='stopped'
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND export_id=$4 AND state='open'`, exportArgs(ref)...)
		if err != nil || tag.RowsAffected() != 1 {
			return OfflineCheckpoint{}, ErrUnavailable
		}
		o := ref.Origin
		_, err = tx.Exec(ctx, `UPDATE audit_offline_sources SET offline_stopped_total=offline_stopped_total+$4
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster, int64(p.Rows-p.Next))
		if err != nil {
			return OfflineCheckpoint{}, err
		}
		p.State = "stopped"
		return p, nil
	})
}
