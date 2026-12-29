package investigationevidence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

// Finding is a closed vocabulary for the approved evidence payload. No user
// text, raw audit event, object identity, credentials or source record is kept.
type Finding string

const (
	Observed    Finding = "observed"
	NeedsReview Finding = "needs_review"
)

type Snapshot struct {
	ObservedAt time.Time `json:"observed_at"`
	Finding    Finding   `json:"finding"`
}

func (v Snapshot) valid() bool {
	return !v.ObservedAt.IsZero() && (v.Finding == Observed || v.Finding == NeedsReview)
}

// Resolver checks the caller's exact current investigation view inside the
// same transaction. On denial it returns no reference. It must not abort or
// commit the supplied transaction.
type Resolver func(context.Context, pgx.Tx) (wf.EvidenceRef, bool)

type ReadRequest struct {
	Scope string
	// Attempt is an opaque 32-byte fingerprint of the attempted citation, not
	// an authority or a raw client string. It supports denied-attempt auditing.
	Attempt [32]byte
}

type readResult struct {
	view    Snapshot
	allowed bool
}

// Access does not disclose even the existence of a missing, denied or expired
// reference. Audit must commit before a result, including a denial, is returned.
func (s *Store) Access(ctx context.Context, a wf.Actor, request ReadRequest, resolve Resolver) (Snapshot, error) {
	if !validID.MatchString(request.Scope) || resolve == nil || request.Attempt == [32]byte{} {
		return Snapshot{}, wf.ErrInvalid
	}
	out, err := withTx(ctx, s, a, func(tx pgx.Tx) (readResult, error) {
		ref, ok := resolve(ctx, tx)
		if !ok || !validReference(ref) || ref.Scope != request.Scope {
			return readResult{}, appendAudit(ctx, tx, a, "POST", "read", request.Attempt, false)
		}
		key := sha256.Sum256(aad(a.Tenant, ref))
		if s.auth.LockEvidence(ctx, tx, a, Read, ref.Scope, ref) != nil {
			return readResult{}, appendAudit(ctx, tx, a, "POST", "read", key, false)
		}
		p, err := lockPolicy(ctx, tx, a, ref.Scope)
		if err != nil && !noRows(err) {
			return readResult{}, err
		}
		view := Snapshot{}
		if err == nil {
			var ciphertext string
			err = tx.QueryRow(ctx, `SELECT envelope FROM investigation_evidence_payloads
				WHERE tenant_id=$1 AND scope_id=$2 AND evidence_key=$3 AND expires_at>$4 AND envelope IS NOT NULL`,
				a.Tenant, ref.Scope, key[:], p.at).Scan(&ciphertext)
			if err != nil && !noRows(err) {
				return readResult{}, err
			}
			if err == nil {
				body, err := s.cipher.DecryptBytes(ciphertext, aad(a.Tenant, ref))
				if err == nil {
					valid := json.Unmarshal(body, &view) == nil && view.valid()
					clear(body)
					if !valid {
						view = Snapshot{}
					}
				}
			}
		}
		allowed := view.valid()
		return readResult{view: view, allowed: allowed}, appendAudit(ctx, tx, a, "POST", "read", key, allowed)
	})
	if err != nil {
		return Snapshot{}, err
	}
	if !out.allowed {
		return Snapshot{}, wf.ErrUnavailable
	}
	return out.view, nil
}
