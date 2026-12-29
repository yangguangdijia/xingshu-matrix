package investigationevidence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const (
	maxRetention = 366 * 24 * time.Hour
	maxPayloads  = 1000
	maxSlots     = 20000
	maxPurge     = 100
)

type Policy struct {
	Retention   time.Duration
	MaxPayloads int32
}

// ConfigureScope registers an immutable policy. Increasing the lifetime of
// existing evidence by replacing a policy is not supported.
func (s *Store) ConfigureScope(ctx context.Context, a wf.Actor, scope string, p Policy) error {
	if !validID.MatchString(scope) || p.Retention < time.Second || p.Retention > maxRetention || p.Retention%time.Second != 0 || p.MaxPayloads < 1 || p.MaxPayloads > maxPayloads {
		return wf.ErrInvalid
	}
	_, err := withTx(ctx, s, a, func(tx pgx.Tx) (struct{}, error) {
		if s.auth.LockEvidence(ctx, tx, a, Configure, scope, wf.EvidenceRef{}) != nil {
			return struct{}{}, wf.ErrUnavailable
		}
		_, err := tx.Exec(ctx, `INSERT INTO investigation_evidence_policies (tenant_id,scope_id,retention_seconds,max_payloads)
			VALUES ($1,$2,$3,$4)`, a.Tenant, scope, int32(p.Retention/time.Second), p.MaxPayloads)
		if store.IsUniqueViolation(err) {
			return struct{}{}, wf.ErrConflict
		}
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, appendAudit(ctx, tx, a, "POST", "configure", scopeKey(a, scope), true)
	})
	return err
}

func scopeKey(a wf.Actor, scope string) [32]byte {
	return sha256.Sum256(aad(a.Tenant, wf.EvidenceRef{Scope: scope}))
}

// PutApproved writes only the typed investigation view. Retention starts at
// observation time, not import time, and is not extended on repeat submission.
func (s *Store) PutApproved(ctx context.Context, a wf.Actor, ref wf.EvidenceRef, v Snapshot) error {
	if !validReference(ref) || !v.valid() {
		return wf.ErrInvalid
	}
	v.ObservedAt = v.ObservedAt.UTC().Truncate(time.Microsecond)
	type result struct{ capacity, expired bool }
	out, err := withTx(ctx, s, a, func(tx pgx.Tx) (result, error) {
		if s.auth.LockEvidence(ctx, tx, a, Deposit, ref.Scope, ref) != nil {
			return result{}, wf.ErrUnavailable
		}
		p, err := lockPolicy(ctx, tx, a, ref.Scope)
		if err != nil {
			return result{}, err
		}
		expires := v.ObservedAt.Add(p.retention)
		if v.ObservedAt.After(p.at) {
			return result{}, wf.ErrInvalid
		}
		key := sha256.Sum256(aad(a.Tenant, ref))
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM investigation_evidence_payloads
			WHERE tenant_id=$1 AND scope_id=$2 AND evidence_key=$3)`, a.Tenant, ref.Scope, key[:]).Scan(&exists); err != nil {
			return result{}, err
		}
		if exists {
			return result{}, wf.ErrConflict
		}
		var slots, payloads int64
		if err = tx.QueryRow(ctx, `SELECT count(*),count(envelope) FROM investigation_evidence_payloads
			WHERE tenant_id=$1 AND scope_id=$2`, a.Tenant, ref.Scope).Scan(&slots, &payloads); err != nil {
			return result{}, err
		}
		if slots >= maxSlots || (expires.After(p.at) && payloads >= int64(p.maxPayloads)) {
			_, err = tx.Exec(ctx, `UPDATE investigation_evidence_policies SET throttled_total=throttled_total+1
				WHERE tenant_id=$1 AND scope_id=$2`, a.Tenant, ref.Scope)
			return result{capacity: true}, err
		}
		if !expires.After(p.at) {
			_, err = tx.Exec(ctx, `INSERT INTO investigation_evidence_payloads (tenant_id,scope_id,evidence_key) VALUES ($1,$2,$3)`, a.Tenant, ref.Scope, key[:])
			if err != nil {
				return result{}, err
			}
			return result{expired: true}, appendAudit(ctx, tx, a, "POST", "deposit", key, false)
		}
		body, err := json.Marshal(v)
		if err != nil {
			return result{}, err
		}
		defer clear(body)
		sealed, err := s.cipher.EncryptBytes(body, aad(a.Tenant, ref))
		if err != nil {
			return result{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO investigation_evidence_payloads (tenant_id,scope_id,evidence_key,envelope,expires_at)
			VALUES ($1,$2,$3,$4,$5)`, a.Tenant, ref.Scope, key[:], sealed, expires)
		if err != nil {
			return result{}, err
		}
		return result{}, appendAudit(ctx, tx, a, "POST", "deposit", key, true)
	})
	if err != nil {
		return err
	}
	if out.capacity {
		return ErrCapacity
	}
	if out.expired {
		return wf.ErrUnavailable
	}
	return nil
}

// MaintenanceStats are exact-scope operational data, not an investigation
// projection or a public metrics endpoint.
type MaintenanceStats struct {
	AsOf                                                         time.Time
	Payloads, Due, Preserved, Slots, ThrottledTotal, PurgedTotal int64
	Limit                                                        int32
	OldestDueAge                                                 *time.Duration
}

func (s *Store) Stats(ctx context.Context, a wf.Actor, scope string) (MaintenanceStats, error) {
	if !validID.MatchString(scope) {
		return MaintenanceStats{}, wf.ErrInvalid
	}
	return withTx(ctx, s, a, func(tx pgx.Tx) (MaintenanceStats, error) {
		if s.auth.LockEvidence(ctx, tx, a, Inspect, scope, wf.EvidenceRef{}) != nil {
			return MaintenanceStats{}, wf.ErrUnavailable
		}
		p, err := lockPolicy(ctx, tx, a, scope)
		if err != nil {
			return MaintenanceStats{}, err
		}
		m := MaintenanceStats{AsOf: p.at, Limit: p.maxPayloads}
		var oldest *time.Time
		err = tx.QueryRow(ctx, `SELECT count(k.envelope), count(k.evidence_key),
			count(*) FILTER (WHERE COALESCE(k.hold_until,k.expires_at)<=$3),
			count(*) FILTER (WHERE k.expires_at<=$3 AND k.hold_until>$3),
			min(COALESCE(k.hold_until,k.expires_at)) FILTER (WHERE COALESCE(k.hold_until,k.expires_at)<=$3),
			p.throttled_total,p.purged_total FROM investigation_evidence_policies p
			LEFT JOIN investigation_evidence_payloads k USING (tenant_id,scope_id)
			WHERE p.tenant_id=$1 AND p.scope_id=$2 GROUP BY p.throttled_total,p.purged_total`, a.Tenant, scope, p.at).
			Scan(&m.Payloads, &m.Slots, &m.Due, &m.Preserved, &oldest, &m.ThrottledTotal, &m.PurgedTotal)
		if err != nil {
			return MaintenanceStats{}, err
		}
		if oldest != nil {
			d := p.at.Sub(*oldest)
			m.OldestDueAge = &d
		}
		return m, nil
	})
}

// PurgeExpired removes a bounded amount of ciphertext and keeps only a
// non-reusable reference digest. It has no scheduler or background worker.
func (s *Store) PurgeExpired(ctx context.Context, a wf.Actor, scope string, limit int32) (int64, error) {
	if !validID.MatchString(scope) || limit < 1 || limit > maxPurge {
		return 0, wf.ErrInvalid
	}
	return withTx(ctx, s, a, func(tx pgx.Tx) (int64, error) {
		if s.auth.LockEvidence(ctx, tx, a, Maintain, scope, wf.EvidenceRef{}) != nil {
			return 0, wf.ErrUnavailable
		}
		p, err := lockPolicy(ctx, tx, a, scope)
		if err != nil {
			return 0, err
		}
		tag, err := tx.Exec(ctx, `WITH due AS (SELECT evidence_key FROM investigation_evidence_payloads
			WHERE tenant_id=$1 AND scope_id=$2 AND envelope IS NOT NULL AND COALESCE(hold_until,expires_at)<=$3
			ORDER BY COALESCE(hold_until,expires_at),evidence_key LIMIT $4)
			UPDATE investigation_evidence_payloads e SET envelope=NULL, expires_at=NULL, hold_until=NULL, hold_used=FALSE
			FROM due WHERE e.tenant_id=$1 AND e.scope_id=$2 AND e.evidence_key=due.evidence_key`, a.Tenant, scope, p.at, limit)
		if err != nil {
			return 0, err
		}
		count := tag.RowsAffected()
		if count == 0 {
			return 0, nil
		}
		if _, err = tx.Exec(ctx, `UPDATE investigation_evidence_policies SET purged_total=purged_total+$3
			WHERE tenant_id=$1 AND scope_id=$2`, a.Tenant, scope, count); err != nil {
			return 0, err
		}
		return count, appendAudit(ctx, tx, a, "POST", "purge", scopeKey(a, scope), true)
	})
}

func noRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
