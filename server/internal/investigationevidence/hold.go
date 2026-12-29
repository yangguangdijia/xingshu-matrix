package investigationevidence

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

const maxHoldHours = 7 * 24

// PreservationAuthority is separate from ordinary evidence permissions. It
// must verify a current, explicit, single-reference approval for this deadline
// and actor, pin it in tx, and never read, renew or disclose evidence itself.
// An ordinary denial must leave tx usable to record the denial.
type PreservationAuthority interface {
	LockPreservation(context.Context, pgx.Tx, wf.Actor, wf.EvidenceRef, time.Time) error
}

// Preserve only defers physical purge for a live reference; it never extends
// ordinary read access or allows renewal, resurrection, or a new export path.
func (s *Store) Preserve(ctx context.Context, a wf.Actor, ref wf.EvidenceRef, until time.Time) error {
	if !validReference(ref) || until.IsZero() {
		return wf.ErrInvalid
	}
	until = until.UTC().Truncate(time.Microsecond)
	ok, err := withTx(ctx, s, a, func(tx pgx.Tx) (bool, error) {
		key := sha256.Sum256(aad(a.Tenant, ref))
		if s.preservation == nil || s.preservation.LockPreservation(ctx, tx, a, ref, until) != nil {
			return false, appendAudit(ctx, tx, a, "POST", "preserve", key, false)
		}
		p, err := lockPolicy(ctx, tx, a, ref.Scope)
		if noRows(err) {
			return false, appendAudit(ctx, tx, a, "POST", "preserve", key, false)
		}
		if err != nil {
			return false, err
		}
		tag, err := tx.Exec(ctx, `UPDATE investigation_evidence_payloads SET hold_used=TRUE,hold_until=$4
			WHERE tenant_id=$1 AND scope_id=$2 AND evidence_key=$3 AND expires_at>$5
			AND NOT hold_used AND $4>expires_at AND $4<=expires_at+($6::integer * interval '1 hour')`, a.Tenant, ref.Scope, key[:], until, p.at, maxHoldHours)
		if err != nil {
			return false, err
		}
		allowed := tag.RowsAffected() == 1
		return allowed, appendAudit(ctx, tx, a, "POST", "preserve", key, allowed)
	})
	if err != nil {
		return err
	}
	if !ok {
		return wf.ErrUnavailable
	}
	return nil
}

// ReleaseHold drops an active hold without restoring access after the normal
// deadline. The one-time hold marker remains, so a release cannot enable renewal.
func (s *Store) ReleaseHold(ctx context.Context, a wf.Actor, ref wf.EvidenceRef) error {
	if !validReference(ref) {
		return wf.ErrInvalid
	}
	ok, err := withTx(ctx, s, a, func(tx pgx.Tx) (bool, error) {
		key := sha256.Sum256(aad(a.Tenant, ref))
		if s.auth.LockEvidence(ctx, tx, a, Release, ref.Scope, ref) != nil {
			return false, appendAudit(ctx, tx, a, "POST", "release_hold", key, false)
		}
		p, err := lockPolicy(ctx, tx, a, ref.Scope)
		if noRows(err) {
			return false, appendAudit(ctx, tx, a, "POST", "release_hold", key, false)
		}
		if err != nil {
			return false, err
		}
		tag, err := tx.Exec(ctx, `UPDATE investigation_evidence_payloads SET hold_until=NULL
			WHERE tenant_id=$1 AND scope_id=$2 AND evidence_key=$3 AND hold_until>$4`, a.Tenant, ref.Scope, key[:], p.at)
		if err != nil {
			return false, err
		}
		allowed := tag.RowsAffected() == 1
		return allowed, appendAudit(ctx, tx, a, "POST", "release_hold", key, allowed)
	})
	if err != nil {
		return err
	}
	if !ok {
		return wf.ErrUnavailable
	}
	return nil
}
