package auditsource

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
)

const maxReplayRows = 100

type OfflineSegment struct {
	Export    OfflineRef
	Offset    int32
	Namespace string
	Rows      []auditmetadata.OfflineMetadata
}

type OfflineReceipt struct {
	Offset, Rows int32
	Disposition  string
	ConfirmedAt  time.Time
	ReplayedAt   *time.Time
}

type OfflineResult struct {
	Checkpoint OfflineCheckpoint
	Receipt    OfflineReceipt
	Intake     IntakeCounts
}

type GapDisposition string

const (
	MissingSegment   GapDisposition = "missing"
	DiscardedSegment GapDisposition = "discarded"
)

func isOfflineOperation(op Operation) bool {
	switch op {
	case SwitchOfflineAdapter, RegisterOfflineExport, ImportOfflineSegment, StopOfflineExport, ReportOfflineGap, ReplayOfflineGap, ExpireOfflineExports:
		return true
	default:
		return false
	}
}

// ApplyOffline submits exactly the next contiguous segment once. For an
// ambiguous commit use OfflineSegmentReceipt or OfflineProgress; an advanced
// checkpoint is not permission to resend or silently skip a segment.
func (l *Ledger) ApplyOffline(ctx context.Context, a Actor, seg OfflineSegment) (OfflineResult, error) {
	return l.applyOffline(ctx, a, seg.Export, seg.Offset, len(seg.Rows), "imported", &seg)
}

// ReportOfflineLoss advances across a known missing or deliberately discarded
// interval. Call it only on independently verified loss, never after timeout.
func (l *Ledger) ReportOfflineLoss(ctx context.Context, a Actor, ref OfflineRef, offset int32, count int, reason GapDisposition) (OfflineResult, error) {
	if reason != MissingSegment && reason != DiscardedSegment {
		return OfflineResult{}, ErrInvalid
	}
	if reason == MissingSegment && count > maxReplayRows {
		return OfflineResult{}, ErrInvalid
	}
	return l.applyOffline(ctx, a, ref, offset, count, string(reason), nil)
}

func (l *Ledger) applyOffline(ctx context.Context, a Actor, ref OfflineRef, offset int32, count int, disposition string, segment *OfflineSegment) (OfflineResult, error) {
	if !validRef(ref) || offset < 0 || offset >= maxExportRows || count < 1 || count > MaxBatchRows {
		return OfflineResult{}, ErrInvalid
	}
	op := ReportOfflineGap
	if segment != nil {
		op = ImportOfflineSegment
	}
	return transact(ctx, l, a, ref.Origin, op, func(tx pgx.Tx) (OfflineResult, error) {
		if segment != nil && l.auth.LockSource(ctx, tx, a, ref.Origin, ImportMetadata) != nil {
			return OfflineResult{}, ErrUnavailable
		}
		s, _, err := offlineSource(ctx, tx, ref.Origin, true)
		if err != nil {
			return OfflineResult{}, err
		}
		p, seen, err := loadCheckpoint(ctx, tx, ref)
		if err != nil || !liveExport(seen, s) {
			return OfflineResult{}, ErrUnavailable
		}
		if p.State != "open" || p.Next != offset || int32(count) > p.Rows-p.Next {
			return OfflineResult{}, ErrCheckpoint
		}
		var counts IntakeCounts
		if segment != nil {
			counts, err = importOffline(ctx, tx, s, *segment)
			if err != nil {
				return OfflineResult{}, err
			}
		}
		p.Next += int32(count)
		if p.Next == p.Rows {
			p.State = "complete"
		}
		_, err = tx.Exec(ctx, `INSERT INTO audit_offline_segments
			(tenant_id,source_id,cluster_id,export_id,start_offset,row_count,disposition,confirmed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, append(exportArgs(ref), offset, int32(count), disposition, s.now)...)
		if err != nil {
			return OfflineResult{}, err
		}
		tag, err := tx.Exec(ctx, `UPDATE audit_offline_exports SET next_offset=$5,state=$6
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND export_id=$4 AND next_offset=$7 AND state='open'`,
			append(exportArgs(ref), p.Next, p.State, offset)...)
		if err != nil || tag.RowsAffected() != 1 {
			return OfflineResult{}, ErrUnavailable
		}
		if segment == nil {
			o := ref.Origin
			_, err = tx.Exec(ctx, `UPDATE audit_offline_sources SET
				offline_reported_missing_total=offline_reported_missing_total+CASE WHEN $4::text='missing' THEN $5::bigint ELSE 0 END,
				offline_discarded_total=offline_discarded_total+CASE WHEN $4::text='discarded' THEN $5::bigint ELSE 0 END
				WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster, disposition, int64(count))
			if err != nil {
				return OfflineResult{}, err
			}
		}
		return OfflineResult{Checkpoint: p, Receipt: OfflineReceipt{Offset: offset, Rows: int32(count), Disposition: disposition, ConfirmedAt: s.now}, Intake: counts}, nil
	})
}

func importOffline(ctx context.Context, tx pgx.Tx, s sourceState, seg OfflineSegment) (IntakeCounts, error) {
	if seg.Namespace != s.Namespace {
		return IntakeCounts{}, ErrInvalid
	}
	binding := s.binding()
	var counts IntakeCounts
	for _, row := range seg.Rows {
		if err := ctx.Err(); err != nil {
			return IntakeCounts{}, err
		}
		record, status, c, err := auditmetadata.ClassifyOffline(binding, seg.Namespace, row)
		if err != nil {
			return IntakeCounts{}, err
		}
		annotation := auditmetadata.ObservationAnnotation{}
		if s.Fields.ObservationAnnotations {
			annotation = row.Observation
			if !annotation.Valid() {
				return IntakeCounts{}, ErrInvalid
			}
		}
		if err = applyClassified(ctx, tx, s, record, status, c, &counts, annotation); err != nil {
			return IntakeCounts{}, err
		}
	}
	return counts, finishImport(ctx, tx, s, counts)
}

func segmentReceipt(ctx context.Context, tx pgx.Tx, ref OfflineRef, offset int32) (OfflineReceipt, error) {
	r := OfflineReceipt{Offset: offset}
	err := tx.QueryRow(ctx, `SELECT row_count,disposition,confirmed_at,replayed_at FROM audit_offline_segments
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND export_id=$4 AND start_offset=$5`, append(exportArgs(ref), offset)...).
		Scan(&r.Rows, &r.Disposition, &r.ConfirmedAt, &r.ReplayedAt)
	return r, err
}

func (l *Ledger) OfflineSegmentReceipt(ctx context.Context, a Actor, ref OfflineRef, offset int32) (OfflineReceipt, error) {
	if !validRef(ref) || offset < 0 || offset >= maxExportRows {
		return OfflineReceipt{}, ErrInvalid
	}
	r, err := transact(ctx, l, a, ref.Origin, ReadOfflineCheckpoint, func(tx pgx.Tx) (*OfflineReceipt, error) {
		s, _, err := offlineSource(ctx, tx, ref.Origin, false)
		if err != nil {
			return nil, err
		}
		_, seen, err := loadCheckpoint(ctx, tx, ref)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !liveExport(seen, s)) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		r, err := segmentReceipt(ctx, tx, ref, offset)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return &r, err
	})
	if err != nil {
		return OfflineReceipt{}, err
	}
	if r == nil {
		return OfflineReceipt{}, ErrUnavailable
	}
	return *r, nil
}

// ReplayOffline accepts only the entire exact interval of a confirmed missing
// receipt. The trusted caller re-supplies the immutable export rows. No replay
// is allowed for discarded, expired or stopped work, or after one replay.
func (l *Ledger) ReplayOffline(ctx context.Context, a Actor, seg OfflineSegment) (OfflineResult, error) {
	ref := seg.Export
	if !validRef(ref) || seg.Offset < 0 || seg.Offset >= maxExportRows || len(seg.Rows) < 1 || len(seg.Rows) > maxReplayRows {
		return OfflineResult{}, ErrInvalid
	}
	return transact(ctx, l, a, ref.Origin, ReplayOfflineGap, func(tx pgx.Tx) (OfflineResult, error) {
		if l.auth.LockSource(ctx, tx, a, ref.Origin, ImportMetadata) != nil {
			return OfflineResult{}, ErrUnavailable
		}
		s, _, err := offlineSource(ctx, tx, ref.Origin, true)
		if err != nil {
			return OfflineResult{}, err
		}
		p, seen, err := loadCheckpoint(ctx, tx, ref)
		if err != nil || !liveExport(seen, s) {
			return OfflineResult{}, ErrUnavailable
		}
		if p.State == "stopped" {
			return OfflineResult{}, ErrCheckpoint
		}
		r, err := segmentReceipt(ctx, tx, ref, seg.Offset)
		if errors.Is(err, pgx.ErrNoRows) {
			return OfflineResult{}, ErrCheckpoint
		}
		if err != nil {
			return OfflineResult{}, err
		}
		if r.Disposition != string(MissingSegment) || r.ReplayedAt != nil || r.Rows != int32(len(seg.Rows)) {
			return OfflineResult{}, ErrCheckpoint
		}
		counts, err := importOffline(ctx, tx, s, seg)
		if err != nil {
			return OfflineResult{}, err
		}
		tag, err := tx.Exec(ctx, `UPDATE audit_offline_segments SET replayed_at=$6
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 AND export_id=$4 AND start_offset=$5
			AND disposition='missing' AND replayed_at IS NULL`, append(exportArgs(ref), seg.Offset, s.now)...)
		if err != nil || tag.RowsAffected() != 1 {
			return OfflineResult{}, ErrUnavailable
		}
		r.ReplayedAt = &s.now
		return OfflineResult{Checkpoint: p, Receipt: r, Intake: counts}, nil
	})
}
